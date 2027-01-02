# scripts

Operator/dev tooling. This file holds the long-form contracts for
`scripts/test`, `scripts/dev` and the gate harnesses; `AGENTS.md`
§ "Build, test, lint" carries the rules an agent needs up front and points
here for the mechanism, residuals and issue history.

## Makefile verification targets

The convenience targets delegate to the maintained repository commands:

| Make target | Command / contract |
| --- | --- |
| `test-go` | `scripts/test test`: every module, race detection, repository timeout, container leases and aggregated failures |
| `lint-go` | `scripts/test lint`: pinned host-toolchain preflight and per-checkout lint cache |
| `coverage` | `scripts/test coverage`: every module, aggregate threshold and generated-`/db/` exclusion owned by the wrapper |
| `test-frontend` | Frozen install with lifecycle scripts disabled, then `pnpm test` |
| `lint-frontend` | The same install policy, then `pnpm lint` and `pnpm typecheck` |

`make coverage` always uses the repository's aggregate coverage policy. The
Makefile keeps no separate threshold or backend-only coverage calculation.
`make test` and `make lint` compose their Go and frontend targets; full final
verification remains `scripts/verify-change`.

## `scripts/test verify`: the lint and schema-sync legs (#1064 / #1772)

`cmd_verify` takes the verify lock (see "Scoped verify + the per-repository
verify lock" below), then runs, in order: `cmd_lint`, the ARCHITECTURE.md
doc-line budget, `_verify_schema_sync`, `_verify_gate_harnesses`, the site voice
gate, the site IA gate, the ADR record gate, the decision-record tripwire
(`_verify_decision_record_tripwire`, ADR-113 D4 / #4639; see "Decision-record
tripwire" below), the gate-image pin check
(`_verify_gate_image_pins`, E51.17), the pipefail grep guard
(`_verify_pipefail_grep`, #4233; see "Pipefail grep guard" below), the agent-context
gate (`_verify_agent_context`, #4886), the offline skill-fact warning check
(`_verify_skill_facts`, #3943), and finally
the test loop (scoped, or full with the patch-scoped coverage gate folded in). It omits the AGGREGATE
coverage gate to bound runtime (the PATCH-scoped gate rides inside that same
loop). `verify --no-tests` stops before the test loop; see "Gate image" below.
The legs stay inline in `cmd_verify`: `scripts/test-patch-coverage` (a) and
`scripts/test-schema-sync-verify` (a) assert their order by reading that
function's body with `declare -f`.

### Repeated skill facts (#3943)

`scripts/check-skill-facts` compares exact literals in
`.agents/skills/*/SKILL.md` with an explicit table in that script. It uses only
Python's standard library and local source files: no tool execution, package
installation, registry lookup, credentials or network. `--root PATH` selects a
fixture or checkout. Literal-free references to canonical files remain valid.
This is a bounded inventory, not a generic numerical or natural-language scan.

| Fact | Canonical extraction | Skill literal context |
| --- | --- | --- |
| Go toolchain | `GO_VERSION` in `deploy/gate-image/Dockerfile` | `goM.m.p` or `go-version` |
| Go workspace directive | `go` directive in `go.work` | `go.work` followed by `go M.m.p` on the same line |
| golangci-lint | `GOLANGCI_LINT_VERSION` in the gate Dockerfile | exact command, URL or named version/pin |
| Helm | `HELM_VERSION` in the gate Dockerfile | `helm vM.m.p` (case-insensitive) |
| check-jsonschema | `CHECK_JSONSCHEMA_VERSION` in the gate Dockerfile | command/version or `check-jsonschema==M.m.p` |
| pnpm | `packageManager` in `frontend/package.json` | `pnpm@M.m.p` or named version |
| Redocly CLI | `@redocly/cli@M.m.p` in `.github/workflows/ci.yml` | the same package/version form |
| actionlint | `actionlint@vM.m.p` in `.github/workflows/ci.yml` | command/version or install form |
| Patch coverage | `FISHHAWK_PATCH_COVERAGE_THRESHOLD` default in `scripts/test` | patch-coverage percentage or `--diff-threshold` |
| Aggregate coverage | `check-coverage.py --threshold` invocation in `scripts/test` | aggregate-coverage percentage |

Each source must yield one distinct value, even when no skill repeats that
fact. Missing, unreadable, external or ambiguous inputs fail. Skill diagnostics
name the path, line, observed value, expected value and source, and identify the
repair as operator-authored: implement stages cannot edit `.agents/**`.
Concrete examples and fenced commands are checked too; use canonical references
for historical or illustrative versions rather than embedding stale pins.
Minor-family descriptions such as `golangci-lint v2.x` are not exact pins.

Enforcement is explicit: `scripts/test verify` (including the runner gate and
`--no-tests`) calls `--warn-only`, which relaxes **skill drift only**. A missing
checker or malformed canonical input still fails. The always-on required CI
`repository-checks` job also runs the default strict command; stale skill facts
cannot pass `CI Pass`. An implementer seeing a warning files the operator
follow-up, and the operator updates the protected skill in the pin-change PR
before CI passes. Do not retry a run merely to repair a forbidden skill file.
This ordering prevents a blocking local gate from stranding an implement stage.

The catch table, harness registration and enforcement policy are ADR-121 Tier-I
judge inputs, reviewed/adopted through the human-led route. New facts need source
and skill fixtures, leg-input registration and documentation in this table.
`test-skill-facts` exercises every binding, source changes, strict/warning modes,
real verify wiring and a counterfactual with one catch rule removed. Existing
`check-gate-image` keeps executable CI/image pins consistent; this checker adds
skill drift only. Release-ref existence is an online CI/preflight concern and
is not claimed by this offline check. Bootstrap work remains #5442.

### Lint

`scripts/test lint` runs `golangci-lint run --allow-serial-runners ./...` per
registered module. That is CI's lint invocation (`ci.yml`) plus one flag
(#3962): golangci-lint holds a global lock, and without the flag a second
concurrent instance exits at once with `parallel golangci-lint is running`, so
two local runs' verify gates (or an operator shell beside a runner's verify)
failed on each other's lint. With the flag the second instance waits for the
lock and runs serially. `--allow-parallel-runners` is deliberately not used
(two concurrent analyses on one shared cache are what the lock prevents), and
CI's invocation stays flagless because one lint per job never contends. Because `.golangci.yml` enables
the `gofmt`/`goimports` formatters, golangci-lint v2's `run` fails on
unformatted files, so `lint` covers gofmt/goimports drift with no separate gofmt
invocation. `verify` runs `lint` FIRST so a fast format/lint failure leads the
captured output and aborts before the slow test loop. Both **fail closed** if
golangci-lint is absent from PATH — an actionable error naming the v2.x install
pin, never a silent skip. The runner's committed-tree implement verify gate runs
`scripts/test verify`, so gofmt/golangci-lint defects fail in-loop rather than
red-lining the PR in CI after the agent is terminal (#1064).

**Host-toolchain precondition (#4245).** Before any module is linted,
`cmd_lint` runs `_require_lint_host_toolchain`, which calls
`scripts/check-gate-image --root $ROOT --host`. That compares the HOST's tools
with the `deploy/gate-image/Dockerfile` pins, read at run time: the first line
of `golangci-lint version` must report exactly `GOLANGCI_LINT_VERSION` and be
`built with` a Go of `GO_VERSION`'s MAJOR.MINOR (its gofmt/goimports
formatters are the go/printer of the Go that built the binary, not of the `go`
on PATH), and the standalone `gofmt` on PATH, when present, must report a Go
of that MAJOR.MINOR through `go version <gofmt path>` (whose output is parsed,
never its exit status, which is 0 even on a non-Go file). `lint` never runs a
standalone gofmt, but that half refuses anyway, because an agent's own
`gofmt -l` on a Homebrew go1.27 gofmt is what misled run 580c33c6. Check (d)
(#5453) adds the `go` on PATH: when `go env GOTOOLCHAIN` is `local` (or empty)
it must satisfy every go.work / root go.mod / `*/go.mod` `go` directive, read
with `go env GOVERSION`, because a stale gate image or host Go after a pin bump
otherwise makes `go` refuse the module. A `toolchain` directive is parsed and
over-pin-checked but never compared with the host go: under
`GOTOOLCHAIN=local` `go` ignores it and runs the module. `auto`, `path`, a
`+auto` / `+path` suffix and a named toolchain (`goX.Y.Z`, with or without
`+local`) skip it with an `ok host go toolchain switching` / `named` line, so
the probe never switches or downloads a toolchain. The checker exits `3` when
every violation is such a HOST/IMAGE tool mismatch against coherent pins, and
`1` when any is a TREE defect the diff can cause (a missing ARG, a `GO_VERSION`
without MAJOR.MINOR, an unparseable or over-pin directive). On exit `3`, `lint`
exits `VERIFY_EXIT_TEMPFAIL` (75: the change was NOT judged, so the runner reads
merge-candidate `not_executed` / `verify_infra_tempfail` and implement category
C, never a fix-up) with a line starting
`scripts/test: host_toolchain_mismatch:` (a stable token) that calls it an
environment problem, not a defect in the tree. Inside the gate container
(`FISHHAWK_GATE_CONTAINER=1`) it adds a `scripts/test: gate_image_stale:` line
naming the image from `FISHHAWK_GATE_IMAGE_REF` (set by the runner; distinct
from `FISHHAWK_GATE_IMAGE`, the runner's own configuration variable) and the
rebuild command (`docker buildx build --load --build-context
frontend=./frontend -t fishhawk-gate:local deploy/gate-image`, then
`scripts/check-gate-image --image fishhawk-gate:local`). On the host it names the
remedies:
`scripts/test lint --in-gate-image` / `verify --in-gate-image`, or the pinned
tools first on PATH (`export PATH="$(go env GOROOT)/bin:$PATH"` when
`go version` reports the pinned Go; `go env -w GOTOOLCHAIN` switches `go`,
never a standalone gofmt). `verify` refuses the same way, because `cmd_verify`
calls `cmd_lint` unconditionally. Any other non-zero checker status prints
`scripts/test: gate-image pins unreadable:` and exits 1 (the tree's fault). A
missing or non-executable
`scripts/check-gate-image` refuses too, with exit 1 (fail closed: this is a control, unlike
the static pin report below). Inside the gate image the check passes, because
the image carries the pinned tools. It is pinned by
`scripts/test-check-gate-image`'s `h*` arms and by
`runner/cmd/fishhawk-runner/linthosttoolchain_test.go`, which drives the real
`scripts/test lint` with fake tools on PATH (and `scripts/test verify
--no-tests`, so the lint leg's `75` is pinned through `cmd_verify` too). A direct host `gofmt -l` outside
`scripts/test` is NOT guarded by this.

**Per-checkout lint cache ([#5151](https://github.com/kuhlman-labs/fishhawk/issues/5151)).**
After the host check, `cmd_lint` runs `_export_lint_cache`, which resolves
`GOLANGCI_LINT_CACHE` in this order:

1. A NON-EMPTY value is left untouched. The runner's `withIsolatedLintCache`
   gates, the gate image's `/lintcache` and an operator's explicit choice all
   win. An EMPTY value counts as unset, as golangci-lint itself treats it
   (the pinned v2.15.0 `golangci-lint cache status` reports the default dir).
2. `GITHUB_ACTIONS=true` leaves it unset. A hosted job has one checkout, and
   `ci.yml`'s "Cache golangci-lint analysis cache" step restores the default
   `~/.cache/golangci-lint`. This branch trusts the environment: a
   self-hosted runner linting several checkouts in one job would not be
   isolated. An explicit `GOLANGCI_LINT_CACHE` export in `ci.yml` would remove
   the branch; that is a human-led follow-up, since `ci.yml` was out of this
   change's scope.
3. Otherwise `<git-dir>/fishhawk-lint-cache/<root-key>/host`, created and
   exported. `<git-dir>` is `git rev-parse --absolute-git-dir`, the
   PER-WORKTREE dir (`.git` for a primary checkout, `<common>/worktrees/<id>`
   for a linked one). `<root-key>` is the `cksum` (CRC-length) of `pwd -P` of
   `$ROOT`, so a moved (`git worktree move`, `mv`) or copied (`cp -R`) checkout
   misses the old location's entries. The git-dir form is taken only when the
   physical `git rev-parse --show-toplevel` equals the physical `$ROOT`.
4. Any other `$ROOT` (no git, a bare repo, or a plain dir nested inside another
   work tree) falls back to
   `${XDG_CACHE_HOME:-$HOME/.cache}/fishhawk-lint-cache/<root-key>/host`. With
   neither `XDG_CACHE_HOME` nor `HOME` set there is no private fallback, so it
   refuses rather than use a shared `/tmp`.

A dir that cannot be resolved or created REFUSES with exit 1 and names
`GOLANGCI_LINT_CACHE` as the remedy (fail closed: falling back to the shared
default would reopen the leak). Nothing prints on the happy path.

The mechanism: golangci-lint keys its issue cache by package CONTENT
(path-independent) but stores each finding's ABSOLUTE position. With the
shared default `os.UserCacheDir()/golangci-lint`, a checkout whose package is
byte-identical to another's hits that entry and inherits its paths. The result
processors (the generated-file and nolint filters) then read the file at the
foreign path. A removed peer logs `Can't process results by
generated_file_filter processor: ... failed to get doc (strict) ... no such
file or directory`, an edited one no longer carries the `//nolint`, and either
way the suppressed finding comes back as `../<other-tree>/x.go`. The evidence is empirical, against the pinned
golangci-lint v2.15.0: `scripts/test-lint-cache`'s R1/R2 arms go RED with the
`_export_lint_cache` call deleted. It reproduces with and without
`GOFLAGS=-trimpath`, so `-trimpath` is not the trigger. `GOCACHE`, `GOFLAGS`
and `GOMODCACHE` are never touched: the Go build cache stays shared. #1796's
fix (`withIsolatedLintCache`) covered only the runner-spawned gate
subprocesses, and its tests assert the env those see, so an agent's own shell
`scripts/verify-change` was never covered.

The `host` and `gate-image` flavors (the latter is `--in-gate-image`'s
`/lintcache`, § "Gate image" below) stay separate as an isolation property: a
gate-container analysis never feeds a host lint, or the reverse. The first
lint in a fresh checkout runs golangci-lint's analysis cold; compilation stays
warm through the shared `GOCACHE`.

Lifecycle and cleanup: the git-dir form is invisible to `git status`, and
`git worktree remove` (or `git worktree prune` for a vanished worktree)
deletes it with the worktree's admin dir. A primary checkout's dir, and every
non-git fallback under `${XDG_CACHE_HOME:-$HOME/.cache}/fishhawk-lint-cache/`,
persist until removed. `golangci-lint cache clean` from a plain shell does
NOT reach them (it cleans the default dir), so `rm -rf` the dir instead.

`scripts/test-lint-cache` (in `_verify_gate_harnesses`) pins every branch.
Its hermetic arms source `scripts/test` lib-only and drive `cmd_lint` with a
fake golangci-lint that models the content-keyed cache; its R arms run the
real `scripts/test lint` against the real pinned golangci-lint in two
diverging worktrees with `GOFLAGS=-trimpath`, and skip with a printed reason
when the pinned toolchain is absent. `FISHHAWK_LINT_CACHE_HERMETIC_ONLY=1`
skips the R arms for local iteration only; `_verify_gate_harnesses` unsets it.

### Phase timing lines (#5818)

`scripts/test verify` and `scripts/test lint` print one stderr line as each
phase ends, so a gate's wall time can be split into lint, harnesses,
per-module tests and patch coverage:

```
scripts/test: phase lint ./backend 41s
scripts/test: phase harness scripts/test-patch-coverage 12s
scripts/test: phase test ./backend 380s
scripts/test: phase test ./cli 12s
scripts/test: phase test-loop 384s
scripts/test: phase patch-coverage 3s
scripts/test: phase total 512s
```

- **Names.** `lint <module>` per lint module; `harness scripts/<h>` per gate
  harness that runs (a skipped harness prints none); `test <module>` per
  module of whichever test loop runs (plain, scoped or patch-coverage; a
  module the scoped loop skips prints none); `test-loop` once per full loop
  (`cmd_test` or the patch-coverage loop, lanes on or off), its wall time;
  `patch-coverage` for `_verify_patch_coverage`; and `total` once per
  `scripts/test verify` invocation. With the module lanes on (#5819, § "Module
  lanes (#5819)") the narrow modules' `test <module>` lines come from the
  lane's per-module timings and print after the wide module's line. They
  OVERLAP it in wall time, so the `test <module>` lines no longer sum to the
  loop: `test-loop` is the loop's wall time. `scripts/test lint` prints no total. N is whole elapsed seconds
  from bash's `$SECONDS`: the helpers use only builtins, because the legs also
  run under an empty PATH.
- **Armed only by the dispatch.** Lines appear only on a `scripts/test verify`
  or `scripts/test lint` invocation, never under lib-only sourcing.
  `_phase_arm` (called only by the bottom dispatch) sets `PHASE_ARMED=1`;
  `_phase_begin`, `_phase_end` and `_phase_at_exit` are no-ops without it. The
  harnesses that source `scripts/test` and call `cmd_lint`, `cmd_test*` or
  `cmd_verify` directly (`test-lint-cache`, `test-patch-coverage`,
  `ci-test-leg`) therefore print nothing new. `--in-gate-image` arms nothing on
  the host; the inner `scripts/test` in the container prints its own lines.
- **Informational, not a contract.** The lines are stderr only and nothing
  parses them: the runner's failure parser matches `--- FAIL:` / `FAIL` lines,
  and the absorb attest is selected by its nonce. They never change stdout
  (`>>>` headers, go test output) or the exit status.
- **Failures.** A test loop prints each module's line, and the full loops their
  `test-loop` line, before the `N of M modules failed` summary. A failing lint module or harness still
  aborts under `set -e`; the shared EXIT trap's LAST step, `_phase_at_exit`
  (after the lock release and the container reap), prints the aborted phase
  and then the total. On a red verify, the `phase total` line therefore
  follows the summary.
- **Reading the total.** The total starts at the dispatch, so it includes the
  verify-lock wait and the trap's cleanup, like the runner's `exec_ms`.
  `test-loop` spans the loop's `test <module>` lines, so count one or the
  other. Total minus the listed phases is the lock wait, the doc-line budget, schema sync,
  the site, ADR, tripwire, pin, pipefail, agent-context and skill-fact legs,
  the patch-coverage snapshot emit, and the cleanup. A harness that runs a
  real `scripts/test lint` or `verify` as a child can surface that child's
  lines between its `>>> scripts/<h>` header and its own `phase harness`
  line. The outer invocation's total is the last `phase total` line.
- **bash 3.2 exit status.** `/bin/bash` 3.2 exits 0 on a `set -u` (nounset)
  abort whenever an EXIT trap is armed, and the trap sees `$?` = 0. `verify`
  already armed one at the verify lock, and `lint` now arms one. The trap
  records the exiting status first (`PHASE_EXIT_RC`). An armed invocation
  that exits 0 before the dispatch calls `_phase_finish` exits 1 with a
  one-line reason. `scripts/test` has no explicit `exit 0`; an armed path that
  adds one must call `_phase_finish` first.

Pinned by `scripts/test-verify-scope` p1–p12 (§ "Scoped verify + the
per-repository verify lock", Testing), plus L6/L7 for `test-loop` and the
narrow modules' lines.

### Leg registration: the base-delta global surface (ADR-096 D3 / [#4292](https://github.com/kuhlman-labs/fishhawk/issues/4292))

`backend/internal/basedelta/verifylegs_test.go` parses this script's `cmd_verify` and `_verify_gate_harnesses` bodies and `scripts/sync-schemas`' destinations. Every code line there must be a registered leg call or an exact allow-listed plumbing line, each `_verify_*` leg's `$ROOT/scripts/<x>` calls must match its row, and every input a leg reads as data must be covered by the verdict-wide (G) or doc-check class of this repository's `verdict_transfer` declaration (ADR-124 / #4657) — `backend/internal/basedelta/testdata/fishhawk-verdict-transfer.yaml` until the operator's `.fishhawk/workflows.yaml` block lands, which the harness then reads; an inert class never covers an input. Adding a leg, a harness, an inline script call, a plumbing line or a sync mirror therefore fails verify until the table (and, for a new input, the declaration) is updated; the live declaration is operator-only, so a run flags that change rather than making it. The phase timing calls (#5818) are plumbing: `_phase_begin patch-coverage` and `_phase_end` in `cmd_verify`, and `_phase_begin "harness scripts/$h"` and `_phase_end` in `_verify_gate_harnesses`. Contract: `backend/internal/basedelta/README.md` § "Adding a verify leg".

### Schema-sync drift check (`_verify_schema_sync`)

`scripts/test verify` re-runs `scripts/sync-schemas` between lint and the test
loop and fails on drift, mirroring CI's 'Schema sync (docs/spec ↔ embedded
copies)' gate: an implement pass that edits a canonical `docs/spec/` file (or a
mirrored default/preset) without running `scripts/sync-schemas` now fails
IN-LOOP with the same actionable message CI prints, instead of passing verify
and then red-lining the required `CI Pass` check after the agent is terminal
(#1064/#1772).

It snapshots `git status --porcelain` before and after the sync and fails only
on drift the sync itself introduces (a deliberate refinement over CI's unscoped
`git diff --exit-code`, so running verify on a dirty local tree only fails on
real drift, not unrelated pending edits); on the runner's clean committed tree
the two are equivalent. It degrades to a no-op when git is absent or `$ROOT` is
not a git work tree — and the not-a-work-tree guard tests the printed `git
rev-parse --is-inside-work-tree` VALUE, not just its exit status, because a bare
repo prints `false` yet exits 0 (an exit-status-only guard would fall through to
`git status --porcelain`, which errors in a bare repo). The standalone
`scripts/test-schema-sync-verify` pins this check (its
drift/clean/non-git-dir/bare-repo/git-absent branches + the `cmd_verify`
ordering), as `scripts/test-container-lease` pins the lease contract.

## Patch-scoped coverage gate (ADR-059 / [#1887](https://github.com/kuhlman-labs/fishhawk/issues/1887))

`scripts/check-coverage.py --diff-base <ref>` plus the `cmd_verify` wiring
in `scripts/test`. The aggregate ≥ 80% gate runs only in CI, only after
the implement agent is terminal, and a new 0%-covered function barely
moves it — so `scripts/test verify` gates the DIFF instead, in-loop
(#1064).

CLI surface: `--diff-base <ref>` turns diff mode on; `--diff-threshold` sets the
new-line coverage floor (default **85%**, `FISHHAWK_PATCH_COVERAGE_THRESHOLD` in
the shell wiring); `--diff-min-statements` (default 5) is the floor below which
the gate does not judge, so a one-line change is not gated on a two-statement
ratio. The same `--exclude '/db/'` sqlc carve-out the aggregate gate uses
applies. Diff mode is inert without `--diff-base`, so CI's aggregate invocation
is unchanged by it and `.github/workflows/**` was not touched.

### What the Python side does

- `resolve_merge_base(root, base)` → `git merge-base <base> HEAD`.
- `changed_lines(root, merge_base)` → `git diff --unified=0 --no-color
  --diff-filter=ACMR <merge_base> -- '*.go'`, parsed from the `+++ b/…`
  file headers and `@@ -a,b +c,d @@` hunk headers into
  `{repo_relative_path: set(added_lines)}`. An omitted `d` means one
  line; `d == 0` is a pure-deletion hunk and contributes nothing;
  `+++ /dev/null` (deleted file) is skipped.
- `merge_profiles(paths, excludes)` collapses blocks that recur across
  profiles BEFORE counting (see "Merging overlapping profiles" below).
- `diff_coverage(...)` intersects those lines with each MERGED profile block
  `<file>:<start>.<c>,<end>.<c> <n> <count>`. A line counts only when it
  falls inside at least one block, so added comments, blanks, imports and
  bare braces carry no statement and are IGNORED rather than counted
  uncovered; `_test.go` files are never instrumented and drop out. Blocks
  overlap at nested-statement boundaries, so a covered block wins over an
  uncovered block spanning the same line — the optimistic union can
  slightly over-report but can never manufacture a false failure, the
  conservative choice for an in-loop gate.
- A profile's file field is an import path, not a filesystem path, so it
  is mapped to a repo-relative path by stripping `--module-prefix`
  (default `github.com/kuhlman-labs/fishhawk/`), falling back to a
  suffix match against the changed-file keys.
- On failure it prints `path:line` for the first 25 uncovered new lines
  (then `… and K more`) and exits 1.

### Merging overlapping profiles ([#3881](https://github.com/kuhlman-labs/fishhawk/issues/3881))

Both gates run every profile through `merge_profiles(paths, excludes)`
first. It keys each block on the FULL span — `(file_path, start_line,
start_col, end_line, end_col)`, NOT `file:startline,endline` — because Go
emits distinct blocks that share start/end LINES and differ only in
columns (a one-line `if x { y() }`), so a line-only key would silently
fuse two genuinely different blocks and under-count the denominator.
Counts combine by **MAX** for `mode: set` (a 0/1 covered flag) and by
**SUM** for `mode: count` / `mode: atomic` (an execution count), mirroring
`go tool covdata merge`. It fails closed (exit 1) on two conditions: the
profiles do not all declare the same `mode:` (a set flag and an execution
count are not combinable — the message names both modes), or one span key
carries two different `num_stmts` values (the profiles came from different
source trees — the message names the file and span).

This is what unblocks **sharding a package across CI jobs**: without the
merge, two shard profiles of one package summed each recurring block's
`num_stmts` into the denominator twice (80.2% reported where the truth is
91.7%). The defect is in the AGGREGATE path. Diff mode was ALREADY
duplicate-tolerant — it unions per-file line SETS, so a recurring line
could not double-count — so routing `diff_coverage` through the merge is a
consistency / no-regression change there, not a bug fix.

### Committed-tree assumption — resolved by diffing the WORK TREE

Coverage profiles reflect the tree `go test` compiled. Diffing HEAD
would therefore skew line attribution on a dirty tree. Both layers
instead diff the merge base against the **work tree** (`git diff
<merge_base>`, no second revision), so attribution and coverage are
always taken from the same snapshot: an uncommitted edit to a tracked
file is gated rather than mis-attributed. Using the merge base (not the
base tip) keeps commits that landed on the base branch after this branch
forked out of the patch denominator, exactly as `base...HEAD` would.
The real guarantee is therefore: *no skew between the diff and the
profile*, not *no failure is ever spurious* — a genuinely uncovered new
line fails, which is the point.

`git diff` sees only TRACKED files, so the work-tree diff alone would
miss a brand-new `.go` file that was never `git add`ed — the compiler
sees it, the diff does not, and if it were the only Go change the gate
would be bypassed entirely. Both layers therefore ALSO enumerate
untracked Go files (`git ls-files --others --exclude-standard`): the
shell buckets their packages, and `untracked_lines()` folds every line
of each such file into the denominator (all of it is new). Ignored files
are excluded, and `_test.go` files are skipped as everywhere else. The
untracked enumeration is additive — if it fails, the shell degrades to
the tracked-only list rather than dropping the gate. This is moot on the
runner's committed tree, where every file is committed; it closes the
local dirty-tree hole.

### Pre-test change-set snapshot — TOCTOU ([#2124](https://github.com/kuhlman-labs/fishhawk/issues/2124))

The work-tree diff above is a read of MUTABLE state, and the test loop
it gates runs repository-controlled code. If changed-path discovery is
recomputed AFTER the tests execute, a test can erase its own lines from
the denominator: reverting a changed tracked `.go` file to merge-base
contents (or deleting an untracked `.go` file) makes the recompute see
no diff and the gate resolves to a passing SKIP — the exact bypass this
epic exists to close.

So the change set is captured ONCE, BEFORE any test runs, and consumed
at gate time instead of being recomputed:

- `check-coverage.py --emit-changed-snapshot PATH --diff-base <ref>` runs
  only `resolve_merge_base` + `changed_lines` and serializes
  `{"schema":1,"base","merge_base","changed":{path:[lines]}}` to PATH,
  binary-safe (ASCII-escaped so a surrogateescape-decoded non-UTF-8 path
  key round-trips). A git degrade writes a **skip-snapshot**
  (`{"schema":1,"skip":<reason>}`) and exits 0; an undecodable changed
  path FAILS CLOSED (exit 1) here — the `PathDecodeError` guard is thus
  moved AHEAD of the tests, not left after them.
- `check-coverage.py --changed-snapshot PATH --expected-snapshot-digest
  HEX` loads the snapshot instead of re-running git. A skip-snapshot
  skips (exit 0); a change map is used verbatim.

`cmd_test_with_patch_coverage` emits the snapshot into the PID-keyed
`PATCHCOV_DIR` and `_verify_patch_coverage` consumes it. The recompute
path survives only as backward-compatible behavior when no
`--changed-snapshot` is supplied.

#### Tamper-evidence, not prevention — the digest anchor

A snapshot written to a filesystem path the test loop can reach does not
by itself close the TOCTOU: the tests run as the SAME OS user and can
enumerate and overwrite the `0700` `PATCHCOV_DIR` (they even receive its
path via `-coverprofile=<PATCHCOV_DIR>/…`), so a test could replace the
snapshot with a skip-snapshot or a changed-line map that drops its file.
Filesystem permissions do not protect the snapshot from same-user
tampering.

The integrity anchor is therefore held OUT of any test-reachable place —
in the parent `scripts/test` shell's own memory. The ordering is
load-bearing and is exactly: **emit → hash-into-parent-memory → run
tests → verify-digest → consume**. After emitting, the parent shell
computes `sha256` of the pristine snapshot into `PATCHCOV_SNAPSHOT_DIGEST`
(`_sha256_file`, via `sha256sum`/`shasum`), a variable NEVER written to a
test-reachable path and NEVER exported into a test subprocess. At consume
time that digest is passed to `check-coverage.py`, which re-hashes the
on-disk snapshot and consumes it only on an exact match. Any mismatch —
i.e. any rewrite of the file after capture — **fails closed** with a
named reason, never a skip. A test can still WRITE the file; what it
cannot do is forge the digest in the parent's memory or make the mismatch
resolve to a skip.

This makes tampering tamper-EVIDENT (detected, fail-closed), **not
impossible**. FULL prevention requires process/filesystem isolation of
the untrusted test loop — the untrusted-command containment decision
tracked in **[ADR-063](https://github.com/kuhlman-labs/fishhawk/issues/2127)**.
Until that lands, the patch-coverage gate is a quality aid, not an
adversary-proof control.

Fail-closed discipline is uniform (binding condition 4): a missing,
unreadable, malformed, or digest-mismatched snapshot, an absent expected
digest, and an undecodable path at emit all exit 1 — never a skip. A gate
that silently skips is indistinguishable from a passing gate, the exact
failure this epic removes.

### Binary-safe path handling

Repository contents are untrusted input, so a filename must never be
able to hide executable Go code from the gate. Unless NUL-delimited
output is requested, git presents a path containing a double quote, a
backslash, a control character (including a NEWLINE) or a non-ASCII byte
in C-style quoted form — and a newline inside a name splits one path
into two under newline-delimited parsing. Both are silent-omission
bypasses. So:

- **Every git path enumeration uses `-z` and is split on NUL**, in both
  layers: the changed-file list, the untracked-file list, and (Python)
  `tracked_changed_paths()`.
- **The unified diff is not the authority for WHICH files changed.**
  `tracked_changed_paths()` (NUL-delimited) is; the `--unified=0` diff
  only supplies line numbers. Each `+++` header is decoded out of git's
  C-quoted form by `decode_git_path()` (leading/trailing quote,
  single-character escapes, octal byte escapes, `surrogateescape` for
  non-UTF-8 bytes) and must resolve back into that authoritative set.
  Header recognition is state-machine bounded to the span between a
  `diff --git` line and that file's first hunk, so an added source line
  beginning with `++ ` — which renders as `+++ …` — cannot be mistaken
  for a header.
- **A path that still cannot be identified FAILS CLOSED.** Python raises
  `PathDecodeError` (deliberately not a `GitSkip`), and the gate exits 1
  with a printed reason naming the path. It is never dropped from the
  denominator, because a path the gate cannot identify must never read
  as "nothing to cover".
- **The shell layer cannot carry NUL through command substitution**, so
  it remaps the `-z` stream injectively with `tr '\n\000' '\001\n'`:
  record-separator NUL becomes newline, and a newline (which at that
  point can only be *inside* a filename) becomes `\001`. A record still
  containing `\001` is a path this layer cannot name, so it prints a
  one-line reason and falls back to `_patch_cov_all_modules` —
  instrumenting EVERY module rather than dropping the file. The same
  fail-closed widen covers a path containing a TAB or a COMMA, the two
  delimiters this layer's OWN output encoding uses (`<module>\t<pkg>`
  pairs, parsed by `awk -F'\t'`; comma-joined `-coverpkg` patterns,
  which `go test` splits on). Either character would emit a truncated or
  split pattern, leaving that package tested but UN-instrumented — its
  lines then fall inside no profile block and the Python denominator
  rule drops the file behind a misleading "no coverable new Go
  statements" skip, which is the same silent de-instrumentation the
  newline case is. That costs
  more, but keeps the file inside the reach of the Python layer's
  binary-safe denominator. This is the one shell-side branch that is
  fail-CLOSED in effect while still fail-open in form: it never aborts
  verify, it only widens instrumentation.

### Base-ref resolution ladder (`_patch_cov_base`)

`FISHHAWK_DIFF_BASE` if set (and it must resolve — an unresolvable
override is NOT silently replaced by a fallback), else the first of
`origin/main`, `main` that `git rev-parse --verify --quiet` resolves.
Non-git root, bare repo, absent git binary, or nothing resolving all
return non-zero.

### One test loop, not two (`cmd_test_with_patch_coverage`)

Verify runs the same per-module `go test -race -p <p> -timeout
"$TEST_TIMEOUT" ./...` invocations it always did (the runner and backend modules
in three parts, § "The runner package in two halves" and the section after it).
`<p>` is `"$TEST_P"` for every module in the sequential loop and for the wide
module with the module lanes on (backend's parts share it, #5802); the narrow
lane runs at `-p 1` (§ "Module lanes (#5819)" below). A
module owning changed packages additionally gets `-covermode=atomic
-coverprofile=… -coverpkg=<its changed packages>`.

`TEST_TIMEOUT` (`"${FISHHAWK_TEST_TIMEOUT:-20m}"`) is an explicit
per-package deadline passed to every `go test -race` loop line
(`cmd_test`, the scoped verify loop, `cmd_coverage`, and both branches
of `cmd_test_with_patch_coverage`) — Go's own default is a silent 10m
panic, and the runner package alone sits near that under load (#3475).
`FISHHAWK_TEST_TIMEOUT` is a DEV-ONLY override: the runner's gate env
is a default-deny allow-list, so the verify gate always runs with the
20m default. `scripts/test single` passes its arguments through unchanged — a
caller passes its own `-timeout`.
Restricting `-coverpkg` (rather than accepting Go's default per-package
attribution) is load-bearing: the module's FULL test set then credits
the changed packages, so a function exercised only by a SIBLING
package's test is not reported as uncovered — while instrumentation
cost is paid only for changed code and no second test run happens.

Profiles are written to a scratch dir created by `mktemp -d
"${TMPDIR:-/tmp}/fishhawk-patchcov-$$.XXXXXX"` — PID-keyed for
provenance exactly as the container-lease files are, and OUTSIDE the
repo. `mktemp -d` creates ATOMICALLY at mode 0700 and fails rather than
reusing an existing path; it is deliberately NOT `rm -rf` then `mkdir`,
which would both destroy a pre-created path and open a remove→create
window in which the scratch dir (or a symlink standing in for it) could
be substituted locally to steer where profiles are written. Two
concurrent `scripts/test verify` invocations therefore never share,
corrupt, or delete each other's profile, no existing path is ever
clobbered, and no artifact is left in the working tree.

Within ONE invocation, each profile filename is keyed by a per-loop
ORDINAL (`<n>-<slug>.out`), not by the module path alone. A slug built
by `tr '/' '_'` is not injective — the distinct valid module paths `a/b`
and `a_b` both map to `a_b` — so a path-only name lets the second
module's `go test` overwrite the first's profile, after which every
changed line in the overwritten module falls inside no remaining profile
block and its uncovered new code passes the gate unseen. The slug is
kept only as a human-readable suffix, where a collision is harmless. The dir is swept
by the single EXIT handler (`EXIT_TRAP`), which also reaps the shared
Postgres container only when this invocation actually recorded a lease.

The module list is enumerated ONCE per loop via `_module_list` and fed
to the loop as a here-string. Piping `modules` straight into `while
read` meant a failing `modules` yielded zero iterations and still exited
0 — a verify that reported success having run no tests at all. The
coverage loop degrades to the plain loop on that condition, and the
plain loop (`cmd_test`) FAILS CLOSED: an unavailable or empty module
list exits 1 with a printed reason. That is not the patch gate
red-lining verify (it never does); it is the test loop being unable to
run at all, which must never read as green.

#### Module lanes (#5819)

`cmd_test` and the full verify's loop (`cmd_test_with_patch_coverage`) share
one driver, `_module_loop`, which runs the go.work modules in two lanes:

- **Wide lane.** The module named `backend` (else the first module in go.work
  order) runs in the foreground at `-p "$TEST_P"`, live, as before (tee'd to
  its nonce log in nonce mode). From `TEST_P` 3 on, backend's `internal/server`
  halves are replayed at its end (#5802).
- **Narrow lane.** One background subshell runs every other module, one at a
  time in go.work order, at `-p 1`. Its output goes to files in a
  `mktemp -d "${TMPDIR:-/tmp}/fishhawk-lane-$$.XXXXXX"` dir (in nonce mode, to
  the module's nonce log) and is replayed after the wide module, in go.work
  order, each module under its `>>> <module>` header. Outside nonce mode its
  stdout and stderr replay separately.

**Where the lanes run.** Standalone `scripts/test` (a direct developer run)
runs them by default: only an exact `FISHHAWK_TEST_OVERLAP=0` turns them off.
A verify gate runs the SEQUENTIAL loop by default: the runner pins
`FISHHAWK_TEST_OVERLAP=0` into every gate unless the operator opts in with `1`
in `.env` plus a stack reload (§ "The operator switch" below). That default is
an operator decision (the C11 first officer with the fleet coordinator): the
first overlapped gate hit a wall-clock flake and measured the peak below, so
every gate on a host turning overlapped at once needs a watched burn-in first.

Each module keeps its exact `go test` argv; only `-p` differs. When the lanes
are off, the sequential loop's argv is byte-identical to the old loop's. The
runner and backend modules are the exceptions in both loops (§ "The runner package
in two halves (#6573)" and § "The server package in two halves (#5802)" below).
`cmd_test_scoped` and `cmd_coverage` stay sequential. One stderr note names
the split:

```
scripts/test: module lanes: ./backend at -p 4; concurrently at -p 1: ./cli ./credstore ./directory ./pricing ./redaction ./runner ./verifier
```

**The runner package in two halves (#6573).** As one process,
`runner/cmd/fishhawk-runner` came close to the 20m package timeout on a loaded
host, and once passed it. In both full loops `_loop_argv` therefore runs the
runner module through `scripts/go-test-split`, with the `RUNNER_SPLIT` regex
that `scripts/ci-test-leg` uses for the same package:

- Part 1 is the package with `-run '^TestRun'`, part 2 the package with `-skip`
  of the same regex, part 3 every other package of the module from `go list
  ./...`. So each test, example and fuzz seed runs in exactly one part, and a new
  package needs no edit. The docker sentinel of the package's `TestMain` reads
  only `-test.run`, so it stays armed in part 2, where the docker tests are.
- When macOS reports memory pressure level 1 (normal) at the start, part 1 runs
  beside parts 2 and 3. At a higher level, or where `sysctl
  kern.memorystatus_vm_pressure_level` does not exist (Linux, so every gate
  container), the parts run one after another. `FISHHAWK_TEST_OVERLAP` does not
  change this: it decides about modules.
- Part 1 prints live; the other output is replayed after it. The log has one
  `ok` or `FAIL` line per half, so two for this package, and one `scripts/test:
  split <part>: exit <status>, <n>s` line per part on stderr. The gate's failure
  parser counts a package once. A part that fails without a `FAIL` package line
  (killed, or an error of go itself) prints `scripts/test: split <part>: failed
  without a package result`. The absorb attest then classes the module `other`,
  and it does the same unless all three parts left their exit line with status 0
  or 1, so a flake in another part cannot hide a lost one. Status 74 means that a
  part's output could not be written.
- A SIGKILL of the whole group loses the buffered output of parts 2 and 3 and
  leaves the `fishhawk-go-split.*` temp dir.
- Every flag applies per part, `-timeout` included: the limit per process stays
  20m, but the package as a whole can now take longer than that. Any failed or
  timed-out part fails the module.
- With patch coverage each part writes its own profile. They are joined into the
  module's one profile, whose repeated blocks `check-coverage.py` merges
  ([#3881](#merging-overlapping-profiles-3881)). A part without a profile fails
  the module and leaves none.
- `cmd_test_scoped` and `cmd_coverage` still run each package as one process, the
  server package included.

`scripts/test-verify-scope` S1–S12 cover it: the calls through `verify`, then the
script with the real `go` on a small module.

**The server package in two halves (#5802).** As one process,
`backend/internal/server` took 950 s on a quiet host and 1,022 s beside two gates
on 2026-12-31, of a limit of 1,200 s. Both full loops run the backend module
through `scripts/go-test-split --halves-in-turn`. The halves are `-run` and `-skip`
of `SERVER_HALF`, which is made of the letters of the CI legs a and b
([CI test legs](#ci-test-legs-3882)). It differs from the runner split:

- The two halves run one after the other at `-p 1`, beside every other backend
  package at `-p TEST_P - 1`. So the module never has more than `TEST_P` test
  binaries, as with one `go test ./...`. The peak below does not change. A
  killed `go test` can leave its test binary behind, so the part that would follow
  it in turn is not started, at any `TEST_P`.
- The memory pressure does not matter, because the scheme adds no test binary (at
  most a second `go` command). It is the same at every pressure level, and in a
  gate container.
- Below `TEST_P` 3 all three parts run one after another at `-p TEST_P`. With
  one slot left the other packages alone would take longer than that. By the
  package medians below, the lower bound at `TEST_P` 2 rises from 20.6 to about
  25.5 min (computed, not measured); at `TEST_P` 4 it stays about 10.5 min.
- Side by side, the other packages print live. The halves are replayed when all
  three parts have ended, so a SIGKILL of the script loses their output so far. If the buffered
  output is gone at the end, the run fails and is not classed as a flake.

The exit lines, the joined profile, the per-part timeout and the failure classes are
those of the runner split. If `backend/internal/server` does not exist, the module
runs as one `go test ./...`. Rows S13–S18 cover it.

**Why two lanes, not one `go test` (Option A, rejected).** One invocation
across every module's patterns takes one `-coverpkg` and one `-coverprofile`.
That collapses #2124's per-module restriction and ordinal profiles. Per-module
failure attribution, the `test <module>` phase lines and #4229's
`failed_modules` classes would all have to be re-derived from one mixed log.
Two lanes keep each module's own invocation.

**The peak is TEST_P + 1 test binaries (operator decision).** The wide lane at
`-p TEST_P` and the narrow lane at `-p 1` (one more on macOS while the runner's
halves run side by side, #6573). The C11 operator (the first
officer, on the Captain's delegation) and the fleet coordinator decided this
bound as a MEASURED ASSUMPTION, conditioned on the operator switch below and
on the memory measurement #5819 records. `gateiso` sizes about 1 GiB and 3
cores per concurrent binary (the 2026-10-08 canary), but the first overlapped
gate on the development host measured a whole-container `cgroup-memory-peak`
of about 10.3 GiB (10788512 KiB) at TEST_P + 1, page cache possibly included:
about double that estimate. Size an opted-in gate to the measurement, not the
estimate. A CPU bound C sets TEST_P = min(4, max(1, floor(C/2))), so the
narrow lane's binary is +50% over the per-binary CPU sizing at C = 4 or 5
(TEST_P 2), +33% at C = 6 or 7 and +25% at C >= 8: expect CFS throttling and
possible timing flakes. #5819's remaining-scope measurement compares the
runner's default as the BEFORE run (`0`, the
`module lanes off (FISHHAWK_TEST_OVERLAP=0)` line) with an opted-in `1` as the
AFTER run (the `module lanes:` line); a run lacking its expected line
invalidates that comparison.

- **Gain range.** A gain needs TEST_P >= 2, so on a CPU-bounded gate
  `FISHHAWK_GATE_CPUS` >= 4. Below that the loop is sequential by design
  (`module lanes off (FISHHAWK_TEST_P=1)`). Under a cap the gain comes from
  the time in which backend leaves `-p` slots idle, not from extra CPU.
- **Narrow-lane critical path.** The narrow lane runs cli, credstore,
  directory, pricing, redaction, runner and verifier serially at `-p 1`:
  about runner's 481 s sum of package medians plus under 60 s for the other
  six, about 9 min. Its builds serialize too, because `-p` also bounds build
  commands (`go help build`); cheap with a warm cache, unmeasured with a cold
  one. Backend's 2,471 s of package medians, 590 s of them server's, gives lower
  bounds of about 10.5 min at `-p 4` and 25.5 min at `-p 2` (#5802). Under a cap
  the narrow lane finishes well before backend. Uncapped the margin is thin,
  and a cold-build narrow lane can become the critical path. The loop still
  beats the sequential one while the narrow lane at `-p 1` finishes before
  backend plus the sequential narrow time (~5-6 min at `-p 4`). The
  `test <module>` and `test-loop` phase lines measure it.
- **Postgres.** On the host paths backend's packages share the one
  `fishhawk-test-postgres` container (§ "The shared container"), but
  `directory/internal/store` starts its OWN unnamed Postgres container
  (`directory/internal/store/testdb_test.go`). With the lanes on, that
  container runs beside backend's test binaries and the shared container:
  count it in a host's memory budget. Inside a gate container both use the
  runner's Postgres service instead (`FISHHAWK_TEST_PG_URL`), a separate
  container with its own bound.

**Fallbacks to the sequential loop.** Each prints exactly one stderr line:

| Condition | Line |
|---|---|
| `FISHHAWK_TEST_OVERLAP` is exactly `0` | `scripts/test: module lanes off (FISHHAWK_TEST_OVERLAP=0): sequential loop` |
| TEST_P below 2 (or not a number) | `scripts/test: module lanes off (FISHHAWK_TEST_P=<n>): sequential loop` |
| more than `LANE_MASK_CAPACITY` (7) narrow modules | `scripts/test: module lanes off (<k> narrow modules exceed the 7-bit verdict mask): sequential loop` |
| the lane dir cannot be created | `scripts/test: could not create the module-lane dir — sequential loop` |

A single module prints no line. Today there are exactly 7 narrow modules.
`scripts/test-patch-coverage` (L-j2) reads the live `go.work` and fails, naming
the remedy, when the count exceeds the mask, so an eighth module cannot
silently turn the lanes off for every gate.

**The operator switch.** `FISHHAWK_TEST_OVERLAP` is operator-facing and
runner-pinned:

- `scripts/test` turns the lanes off only for an exact `0`. Every other value,
  empty included, leaves them on: it stays permissive because the runner
  validates the operator's value.
- The runner reads the operator's value once at startup, through
  `configureGateIsolation`'s injected `getenv`, with `gateiso.ParseTestOverlap`:
  surrounding space is trimmed, unset or empty means the runner's default
  (`gateiso.DefaultTestOverlap`, `0`: the sequential loop, unlike standalone
  `scripts/test`), and only `0` or `1` is accepted. Any other
  value fails startup (exit 2, `runner_failed reason=config`, naming the
  variable). The runner pins the validated value into every gate on every path:
  container, clone and clone-sandbox (`runBoundedGateArgvDisposed`, after the
  caller's extras) and the working-tree gate (`runVerifyGate`). So neither an
  ambient value nor a caller extra decides it. No allow-list is widened: an
  ambient `FISHHAWK_TEST_*` key is still dropped on every path.
- The host dispatcher carries it in `_HD_ENV_PASSTHROUGH` when non-empty
  (§ "Host dispatcher", HD-e3c), and the runners it spawns inherit it.
- **To opt in,** set `FISHHAWK_TEST_OVERLAP=1` in `.env` and reload the stack
  (`scripts/dev reload`); to opt out again, remove the line or set `0` and
  reload. The dispatcher's environment is fixed when it starts, so the value
  takes effect at the next reload; each stage's runner reads it at its own
  startup. A local developer sets it in the shell (`0` turns a direct run's
  lanes off).
- `--in-gate-image` forwards `-e FISHHAWK_TEST_OVERLAP=<0|1>` for parity only:
  the inner `verify --no-tests` runs no test loop.
- **Bootstrap window.** Until the change that adds the runner pin is merged
  and the stack reloaded, a running runner pins nothing, its env filter drops
  any ambient value, and `scripts/test`'s own default (on) decides: gates run
  overlapped with no off switch, and narrow-lane failures are `unclassified`.
  The operator's fallback for that window: a `signal: killed` or contention
  red is treated as infra (rerun, no fix-up); if it recurs, the operator holds
  and decides. After the reload the runner pins its default `0`, so gates run
  sequentially until the operator opts in.

**Process shape.**

```
scripts/test (parent bash; EXIT trap)
├── wide:   ( cd backend && [/usr/bin/time → bash →] go-test-split ) → go test, one half at a time, -p 1
│                                                                  → go test, the rest, -p TEST_P - 1
└── narrow lane subshell (LANE_PID; trap - EXIT)
    └── one module at a time: ( cd <abs module> && [/usr/bin/time → bash →] go test -p 1 ) → binaries
```

This is the shape from `TEST_P` 3 on; below it, backend's parts run in turn at
`-p TEST_P` (#5802). The lane writes each module's pid to `<lane dir>/current.pid` and waits on it
in a tested context. The measurer (below) is the only interposed program, and
go's direct parent is still bash, which records go's own status.

**Stop sequence (`_stop_module_lane`).** The EXIT trap's first step. It acts
only on a live lane (the normal path has already waited it), and every step is
guarded, so it never fails the run:

1. `kill -STOP` the lane, so it can neither start its next module nor fork.
2. Enumerate its children while it is stopped: `pgrep -P <lane>`, plus their
   descendants to depth 8. The descendant collection is best effort: those
   processes are not stopped. `LANE_PGREP` is set only when a source-time
   probe proves pgrep WORKS (it must return a known stopped child's pid); a
   pgrep that is absent, fails or returns nothing selects the `current.pid`
   arm. That arm signals the recorded pid only when it is numeric and > 1. It
   is declared best effort: it misses a child forked after the last write,
   and with a measurer it reaches only the time process.
3. `kill -TERM` each collected pid, poll in 0.1 s steps for up to
   `LANE_STOP_GRACE` (3 s), then `kill -KILL` the survivors. A pid counts as
   exited when it is gone OR a zombie (`ps -o stat=` reports Z, or
   `/proc/<pid>/stat` on Linux): a child that dies while its parent lane is
   stopped stays a zombie, and `kill -0` still succeeds on it.
4. `kill -KILL` the lane (a stopped process acts on no other signal) and
   `wait` it.

TERM and KILL, not INT: without job control, async commands ignore SIGINT
and SIGQUIT. **Residual:** processes a child forks after step 2 (go's compile
and test binaries) are bounded by `-timeout` and the container reap. The
runner's own cancellation is a process-group SIGKILL, which runs no trap:
buffered narrow output is then lost, but the group kill reaps the lane, the
measurer and the go processes (`scripts/test` uses no `set -m`, so the lane
stays in the group).

**EXIT-trap order.**
`PHASE_EXIT_RC=$?; _stop_module_lane; _lane_abort_replay; _release_verify_lock; _patchcov_cleanup; _covlog_cleanup; _lane_cleanup; <LEASE_ARMED-gated _reap_shared_container>; _phase_at_exit`.
The lane is stopped before the lock release and the container reap. A loop
aborted while the lane's output is still buffered replays it before the
cleanups delete the files: `scripts/test: loop aborted — replaying the
concurrent lane's buffered output`, then each narrow module's header and
output and `scripts/test: <module> exit status: <rc|none> (aborted)`.
`_lane_mktemp` arms the trap itself, as `_covlog_mktemp` and
`_patchcov_mktemp` do, so a lease-less `scripts/test test` (no docker, or a
stuck lease lock) still stops the lane, replays and cleans up. The lane
subshell clears the trap, so it never runs the parent's.

**Verdict channels.** A narrow module passes only when every channel agrees:

- its `<k>.rc` file reads a numeric 0. Missing, empty or non-numeric prints
  `scripts/test: <module> left no exit status (concurrent lane died) — counted as failed`;
- its bit (k-1) is clear in the lane's exit status, a 7-bit mask the lane
  keeps in its own memory. An `.rc` of 0 with the bit set prints
  `scripts/test: <module> exit-status file reads 0 but the lane recorded a failure — counted as failed`.
  A lane status >= 128 means the lane was killed: every narrow module fails,
  with `scripts/test: concurrent lane ended with status <s> — counting its modules failed`;
- with a measurer, both the measurer's exit and bash's inner status file are
  0. A measurer that exits 0 without running its child leaves no inner status,
  and the module fails.

The wide module's status is its foreground exit (through the same two
measurer channels). The `N of M modules failed:` summary is unchanged.

**Flake absorption is OFF for the narrow modules (operator decision).** In
overlapped mode (standalone `scripts/test`'s default; a verify gate's only when
the operator opts in with `FISHHAWK_TEST_OVERLAP=1`), every failed narrow
module gets an EMPTY log
entry, so `_emit_absorb_attest` classifies it `unclassified`, and the runner's
`decideFlakeAbsorb` refuses any class other than `tests`. Absorption (#4229)
therefore never applies to the seven narrow modules, runner included: a
genuinely flaky narrow-module failure stays red. This is an operator-accepted
exception to #4229, decided by the C11 operator with the fleet coordinator,
so that replayed text, which concurrently running test code can rewrite,
never drives an absorb. A follow-up restores it with integrity-protected
output. The wide module keeps its live tee'd log and its classes, and the
sequential loop (`FISHHAWK_TEST_OVERLAP=0`, the runner's default for verify
gates) keeps the full classifier for every module.

**Residuals.** The lanes share the checkout, `TMPDIR` and `GOCACHE`:

- **Wide to narrow.** Backend's test code, running concurrently, can rewrite a
  narrow module's buffered `.out` / `.err` or nonce log before the replay
  (misleads diagnostics only); its `PATCHCOV_DIR` coverage profile before the
  patch gate reads it (can move the patch-coverage verdict for that module's
  changed lines); the inner status file between its write and read (cannot
  turn red green: the measurer's own exit must also be 0); and `current.pid`
  (no privilege test code lacks).
- **Narrow to wide (the reverse direction).** Narrow-lane test code now runs
  while backend is still compiling and testing, so hostile narrow-module code
  can tamper with backend's sources, build-cache entries or coverage profile
  before backend reads them.

The sequential loop already let a later module rewrite an earlier one's log
and profile; the lanes widen that window and add the reverse direction. Full
containment of the test loop is
[ADR-063](https://github.com/kuhlman-labs/fishhawk/issues/2127).

**Measurement lines** (stderr only, informational):

- `scripts/test: lane-rss wide <KiB>` and `scripts/test: lane-rss narrow <KiB>`
  (the max over the narrow modules), in overlapped mode only, and only where
  `/usr/bin/time` exists: GNU `-f %M` (KiB) or BSD/macOS `-l` (bytes, divided
  by 1024). The mode is detected once at source time by RUNNING it, never by a
  PATH lookup; `FISHHAWK_TEST_LANE_TIME=off` disables it. A max RSS is the
  LARGEST single descendant, not a sum (getrusage(2)), so `lane-rss wide`
  understates `-p TEST_P` concurrent binaries. The gate image installs no
  time binary.
- `scripts/test: cgroup-memory-peak <KiB>`, with `FISHHAWK_GATE_CONTAINER=1`
  only, in either mode: the first readable numeric value of cgroup v2
  `memory.peak` or v1 `memory.max_usage_in_bytes`, the whole gate container's
  peak, lint legs included. That is what #5808's per-container caps size. The
  Postgres service is a separate container and is not in it, and neither line
  counts `directory`'s own Postgres container on a host path.

**Tests.** `scripts/test-patch-coverage` (L-b)–(L-k) and (h6-lanes): the
overlap rendezvous, the `-p` and switch arms, per-position failures on both
loops, the `_lane_collect` units, TAMPER, FORGE, the mask capacity and its
live `go.work` guard, the lane-dir degrade and the static trap and stop
order. `scripts/test-verify-scope` a2 and L5–L7 through `verify`.
`scripts/test-container-lease` r1–r7, r-t1, r-t2, p1, p2, z1 and c1: the
reap order, the stop lifecycle, abort replay, measurement and the no-docker
trap. `scripts/test-in-gate-image` i6 (the `-e` forward), `scripts/test-dev`
HD-e3c (the passthrough) and `scripts/test-verify-change` `verify_red`. The
runner side is `runner/internal/gateiso` (`TestParseTestOverlap`,
`TestWithTestOverlapEnv`, `TestContainerEnv_FishhawkTestKeysDenied`) and
`runner/cmd/fishhawk-runner` (the pin and containment tests, and the
cross-boundary `TestTestOverlap_OperatorEnvReachesScriptsTest`). The
harnesses that run a test loop (test-patch-coverage, test-verify-scope,
test-container-lease) unset or pin `FISHHAWK_TEST_OVERLAP`, `FISHHAWK_TEST_P`
and `FISHHAWK_TEST_LANE_TIME`; test-in-gate-image pins the first two and
test-verify-change scrubs all three.

### Flake-absorption attest ([#4229](https://github.com/kuhlman-labs/fishhawk/issues/4229))

The runner's outside-only flake absorption (`runner/cmd/fishhawk-runner/README.md`)
needs two facts about a FAILED full-form verify that only `scripts/test`
can vouch for: did the change's lines pass patch coverage, and did every
failed module fail in TESTS. `scripts/test` reports them on one line,
gated by a per-invocation nonce.

**Nonce.** The runner sets a fresh 128-bit `FISHHAWK_VERIFY_ABSORB_NONCE`
(32 lowercase hex) on each full-form verify. At the very top of
`scripts/test`, before any child process runs, the value is captured
into the shell-local `VERIFY_ABSORB_NONCE` and the exported variable is
`unset`, so no child (lint, the gate harnesses, a `go test` binary)
inherits it and test output cannot forge the line. An ambient exported
`VERIFY_ABSORB_NONCE` is unset first, because assigning to an exported
name keeps the export. A value of the wrong shape is discarded with a
one-line note, and no attest is printed. This runs on the
`FISHHAWK_TEST_LIB_ONLY` source path too.

**Nonce mode.** Only with a valid nonce, `cmd_test_with_patch_coverage`
also captures each module's `go test` output (stderr folded) to a
per-ordinal log under a `_covlog_mktemp` dir: a sequential or wide-lane
module through `tee` (`pipefail` keeps go test's status), a narrow-lane
module by direct redirection. It also records each instrumented module's EXPECTED profile path.
A failed mktemp degrades every failed module's class to `unclassified`
and never stops the loop. Without a nonce the loop is unchanged.

**The line.** On a FAILED loop only, `_emit_absorb_attest` prints exactly
one line on stderr, BEFORE the failed-module summary, then the summary
and `exit 1` run as before:

```
fishhawk-verify-absorb-attest <nonce> patch_coverage=<pass|fail|unavailable> failed_modules=<mod>:<class>,... changed_dirs=<dir>,...
```

The shared golden `testdata/wire/verify_absorb_attest.txt` is the
cross-boundary contract. `scripts/test-patch-coverage` (h3) reproduces
it byte-for-byte from a real `go test` run, and the runner's parser
reads the same file.

| Field | Values | Rule |
|---|---|---|
| `patch_coverage` | `unavailable` | no module was instrumented, or any expected profile is missing, empty or lacks go's `mode:` header (check-coverage.py's denominator rule would otherwise silently DROP that module's lines and report a pass), or check-coverage.py printed any `SKIP:` line other than the `--diff-min-statements` floor (it exits 0 on a skip, so its stderr is captured to a FILE and scanned) |
| | `fail` | `_verify_patch_coverage` exited non-zero: below the threshold, or a fail-closed integrity branch (snapshot digest mismatch, profiles deleted) |
| | `pass` | `_verify_patch_coverage` exited 0 with no non-floor `SKIP:` |
| `failed_modules` | `<mod>:build` | the module's log carries go's `[build failed]` or `[setup failed]` marker |
| | `<mod>:other` | no `FAIL<TAB>` package line at all: a module-level error (go.mod, toolchain) where no package ran; or a part of `scripts/go-test-split` that failed without one, or left no exit line with status 0 or 1 (#6573) |
| | `<mod>:tests` | otherwise |
| | `<mod>:unclassified` | no log (the nonce-mode log dir could not be created), or a failed NARROW-lane module with the module lanes on (#5819): its log is never classified, so flake absorption is OFF for the narrow modules (§ "Module lanes (#5819)") |
| | `undecodable` | any failed module name the encoding cannot carry |
| `changed_dirs` | `<dir>,...` | the repo-relative dirs of the packages with changed non-test `.go` files, from `_patch_cov_changed_modules`: the list comes from the DIFF alone; the runner also counts a package in the plan scope as inside. An edit of a non-Go input only, such as an embedded template, does not list the package that reads it, and neither does a change that only deletes `.go` files |
| | `undecodable` | the whole-module `./...` fallback (an undecodable changed path), a pattern that is not `.` or `./<dir>`, a dir the encoding cannot carry, or an empty set |

Module and dir names are normalised (no leading `./`, no trailing `/`).
A name carrying whitespace, a control character, `,`, `:` or `=` cannot
be carried. The runner must treat every `unavailable`, `undecodable`
and non-`tests` class as a refusal; a literal dir or module named
`undecodable` is therefore refused too, which is the fail-closed
direction.

`patch_coverage` comes from the failed run's own profiles and adds no
test run. On go1.25.6 `go test -coverprofile` still writes the merged
profile when a package in the module FAILED, including the failed
binary's own blocks, so the verdict can OVER-count rather than
under-count. The full ADR-090 merge-candidate verify is the backstop.
No attest is printed by the plain `cmd_test` path (no changed non-test
Go package, or a coverage-loop degrade), by the scoped form, or by a
passing loop. The runner reads its absence as unavailable.

### Patch-coverage attest ([#5825](https://github.com/kuhlman-labs/fishhawk/issues/5825))

ADR-157 D2(b) needs to know, for a head the runner verified, whether the
patch-coverage gate ran and passed or found no applicable lines. With a
valid `FISHHAWK_VERIFY_ABSORB_NONCE` (the same nonce, capture-and-unset
and shape check as § "Flake-absorption attest"; no new env var), every
`scripts/test verify` prints exactly ONE line on stderr, except an abort
that finds a live narrow lane, which prints none (below):

```
fishhawk-verify-patchcov-attest <nonce> outcome=<passed|not_applicable|skipped|failed> reason=<token>
```

The shared golden `testdata/wire/verify_patchcov_attest.txt` is the
cross-boundary contract: `scripts/test-patch-coverage` (p1) reproduces it
byte-for-byte from a real `go test` run through `cmd_verify`, and the
runner's parser reads the same file.

| outcome | reason | When |
|---|---|---|
| `passed` | `gate_passed` | the instrumented gate exited 0 with no `SKIP:` line |
| `not_applicable` | `no_changed_go_packages` | no changed non-test Go package (plain loop) |
| | `no_coverable_statements` | check-coverage.py `SKIP: no coverable new Go statements in the diff` |
| | `no_changed_go_files` | check-coverage.py `SKIP: no changed Go files vs <base>` |
| `skipped` | `below_min_statements` | the `--diff-min-statements` floor (`SKIP: only N new statements`): never measured against the threshold, so not a pass |
| | `gate_skipped` | any other `SKIP:` line (a skip-snapshot), or the gate's stderr could not be captured |
| | `env_skip`, `no_diff_base`, `bucketing_failed` | the `cmd_verify` degrade arms |
| | `module_enum_failed`, `scratch_dir_failed` | the coverage-loop degrades; verify still exits 0 and the gate's no-profiles skip runs unchanged |
| | `scoped`, `no_tests` | `--packages` and `--no-tests` |
| | `tests_failed` | the instrumented loop failed |
| | `not_reached` | an abort (lint, a doc or harness leg) before any arm recorded an outcome |
| `failed` | `gate_failed` | `_verify_patch_coverage` exited non-zero; verify exits with that status, as before |
| | `snapshot_failed` | the pre-test snapshot capture or digest anchor failed closed |

**No nonce before untrusted code.** Each arm only RECORDS its outcome
(`_patchcov_record`). The line is printed by the first of three places,
each after every `go test` child of the run has exited:
`_patchcov_gate` (after the instrumented gate), `_report_failed_modules`
(the shared failed-loop epilogue: after the absorb attest, before the
summary, so § "Phase timing lines (#5818)" ordering holds) or the EXIT
trap (after `_stop_module_lane`, before `_phase_at_exit`). The EXIT trap
cannot prove that: `_stop_module_lane` is best effort (descendants to
depth 8, or `current.pid` alone without `pgrep`, and a child forked after
its enumeration can outlive it). So when it had to stop a LIVE narrow
lane it sets `LANE_STOPPED_LIVE=1` and the trap prints NO patchcov line.
That abort exits non-zero: a merge-candidate pass then records `skipped`
(`attest_unparseable`), and the implement gates record nothing, because a
failing verify opens no PR. A test that
reads the output stream back therefore cannot learn the nonce and forge
a line; (p10) pins this with a `go` child that tries, in both the
sequential and the overlapped (#5819) loop, and (p10b) with an abort
while a narrow-lane child is still alive (it blocks until the stop path's
TERM reaches it and records that TERM, so no wall-clock window decides the
case). The once-guard makes the
EXIT-trap backstop a no-op after an earlier print.

`_patchcov_gate` captures the gate's stderr to a `.log` file under
`PATCHCOV_DIR` (never `.out`, which the profile glob consumes), replays it,
and classifies it. Any SKIP it does not name is `skipped`, which wins over
the named ones. With `PATCHCOV_DIR` empty it runs the gate as before and
keeps the degrade's reason. A lock refusal prints no line: the attest is
armed only after the lock. Without a valid nonce, nothing is printed. The
runner treats a missing, malformed, duplicate or foreign-nonce line as
`skipped`.

### Fail-open contract

Every shell-side git/go/jq call runs in a TESTED context (`if !`,
`if [ … ]`), so none of them can abort verify under `set -e`. Each
degrade prints ONE line naming the reason and falls through to the plain
`cmd_test` loop:

| Branch | Layer |
|---|---|
| `FISHHAWK_SKIP_PATCH_COVERAGE=1` | shell |
| git absent / non-git or bare root / unresolvable base ref | shell (`_patch_cov_base`) |
| no merge base, or `go`/`jq` unavailable | shell (`_patch_cov_changed_modules`) |
| no changed Go packages | shell |
| module list unavailable inside the coverage loop | shell (then the plain loop's own fail-closed check applies) |
| profile scratch dir uncreatable / no profiles emitted | shell |
| git absent, non-git or bare root, invalid `--diff-base` override, unresolvable base ref, no merge base | Python (`GitSkip`) |
| no changed Go files, no coverable new statements, sub-floor diff | Python |
| undecodable changed path (newline `\001` record, or a tab/comma in the path) — widens to every module, does NOT skip | shell (`_patch_cov_all_modules`) |

Only the Python gate's below-threshold verdict and its `PathDecodeError`
fail-closed verdict are allowed to fail verify. In COMBINED mode (`--threshold` AND `--diff-base`) a git failure
skips only the patch gate — the aggregate gate still runs and decides
the exit code.

The pre-test snapshot (#2124) adds FAIL-CLOSED branches — a non-skip exit
1 (or a `return 1` from the shell that `set -e` turns into an aborted
verify), because these represent an untrustworthy change set, not a
missing one:

| Branch | Layer |
|---|---|
| undecodable changed path AT EMIT (`PathDecodeError`, moved pre-test) | Python (`run_emit_snapshot`) |
| snapshot emit failed / no sha256 tool to anchor the digest | shell (`cmd_test_with_patch_coverage` → `return 1`) |
| snapshot missing / unreadable, or digest mismatch, BEFORE the no-profiles skip | shell (`_verify_patch_coverage` → `return 1`) |
| snapshot missing / unreadable / malformed at consume | Python (`SnapshotError`) |
| malformed-but-parseable structure: non-string/ambiguous `skip`, or a line that is not a positive integer | Python (`SnapshotError`) |
| expected digest absent, or on-disk snapshot digest mismatch | Python (`SnapshotError`) |
| digest-verified snapshot with a NON-EMPTY changed map but ZERO coverage profiles | Python (`run_diff_gate`) |

The **no-profiles case is not a hole**, on either the snapshot or the
profiles. `_verify_patch_coverage` re-checks the on-disk snapshot against
the parent-memory anchor BEFORE it can skip on "no coverage profiles", so a
test that deletes/tampers the snapshot AND removes the profiles still fails
closed in the shell (Python is never reached on that path). And when the
snapshot digest DOES match but every `*.out` profile is gone, the shell
hands the zero-profile verdict to `check-coverage.py` (with no profiles)
rather than skipping: a snapshot carrying a non-empty changed map means the
loop instrumented the changed modules, so vanished profiles are an integrity
anomaly that FAILS CLOSED — the profile-deletion path a pristine snapshot
would otherwise let masquerade as "no coverable new statements". A git
degrade at emit still writes a trusted **skip-snapshot**, and a skip-snapshot
or empty change set with zero profiles still skips (exit 0) — a degrade, not
a tamper. This closes profile deletion without protecting the profile files
themselves (which the untrusted loop can still reach at
`-coverprofile=<dir>/…`); full containment of the test loop is
[ADR-063](https://github.com/kuhlman-labs/fishhawk/issues/2127).

### Env overrides

`FISHHAWK_DIFF_BASE`, `FISHHAWK_PATCH_COVERAGE_THRESHOLD` (default 85),
`FISHHAWK_SKIP_PATCH_COVERAGE`. All three are DEV-ONLY: the runner's
gate subprocess env is a default-deny allow-list
(`runner/cmd/fishhawk-runner/gateenv.go` admits only PATH/HOME/locale
essentials plus the `GO*`/`CGO_*`/`LC_*` prefixes), so no `FISHHAWK_*`
var reaches `scripts/test verify` in-loop and an agent cannot switch the
gate off. The runner's pins are operator values, not an agent's:
`FISHHAWK_TEST_OVERLAP` (#5819) only selects the loop's shape (§ "Module
lanes (#5819)"). The runner's own injected `FISHHAWK_VERIFY_ABSORB_NONCE`
(#4229) cannot switch it off either: it only adds the attest line to a
loop that has already failed (§ "Flake-absorption attest").

### Testing

`scripts/test-check-coverage` (Python CLI, against throwaway git repos +
hand-written profiles) and `scripts/test-patch-coverage` (shell wiring,
sourcing `scripts/test` lib-only with an overridden `ROOT`). They are
standalone in the `scripts/test-*` style AND `scripts/test verify` runs
them via `_verify_gate_harnesses` (right after the schema-sync check),
alongside `scripts/test-dev` since #2455 — the three together take the
loop to ~26s, from ~11s for the two coverage harnesses.
`scripts/test-container-lease` (the #1792 lease + #3122 generation-keyed
orphan sweep contract, no Docker — it uses a fake `docker` on PATH) is
also wired into `_verify_gate_harnesses` and adds well under a second.
"Must be green"
is machine-enforced rather than asserted in prose, because a
Python/shell-only diff otherwise takes the no-changed-Go-packages SKIP
path and exercises neither the gate nor its harnesses. A
missing/non-executable harness prints a reason and is skipped;
`test-dev` is ALSO skipped when zsh is absent from PATH (it is
`#!/usr/bin/env zsh`, so the exec would otherwise fail 127), and so is
`test-deploy-update`, whose script loads `.env` through zsh; a failing
harness fails verify. `test-patch-coverage` must stub
`_verify_gate_harnesses` wherever it calls the real `cmd_verify`, or it
re-executes itself without bound.

`_verify_gate_harnesses` runs every harness with `FISHHAWK_VERIFY_LOCK_PATH`
and `FISHHAWK_VERIFY_LOCK_OWNER` unset (#3451): a harness is a CHILD of the
verify invocation that is already holding the lock at that path, so an
inherited override would make a harness's OWN nested `cmd_verify` (the
`test-patch-coverage` (f) block) resolve the PARENT's lock instead of its own —
see "The verify lock" below. The unset uses the shell BUILTIN `unset` in a
subshell, never the external `env -u`, because case (a5) drives this loop
under an EMPTY PATH and `env -u` would fail exec with 127 there. Pinned by
`test-patch-coverage` (a7); the (f) block additionally exports its own
harness-owned `FISHHAWK_VERIFY_LOCK_PATH` (OWNER left unset) so its nested
verifies never contend even when the harness itself is run by hand under an
inherited runner env.

Binary-safe path handling is pinned on both sides with REAL files whose
names carry a double quote, a backslash, a space and a non-ASCII
character (`test-check-coverage` (p), `test-patch-coverage` (c7)) —
each must be discovered and gated/bucketed. A literal-newline filename
is created for real where the platform allows it ((p2), (c8)), and
(c10) covers the same class one level up — a changed file under a
DIRECTORY whose name carries a tab or a comma must take the same
fail-closed widen, never a corrupt pattern. (g2) pins profile-name
injectivity: modules `a/b` and `a_b` must get distinct profile paths.
The
parsing layer is covered directly regardless by (p3)'s C-quoted decode
and synthetic NUL-delimited fixtures, so the case is never simply
skipped. (p4) asserts the fail-closed end state: an unidentifiable path
exits 1 naming the path rather than passing as "nothing to cover".

`test-patch-coverage` case (j) is the real-toolchain end-to-end for the
load-bearing `-coverpkg` claim: a function with no test in its own
package, exercised only by a SIBLING package's test, must report 100%
patch coverage and `PATCH PASS`. Without the restricted `-coverpkg` the
sibling test never instruments `foo`, so `foo` (having no test of its own)
contributes no coverage block and the patch's changed lines fall inside no
block: `total_new` is 0 and the gate prints a `SKIP` at exit 0 — not the
asserted `PATCH PASS` + 100% — so the case discriminates rather than merely
running. It self-skips with a printed reason when no
`go` toolchain is present. CI's
aggregate invocation is unchanged — diff mode is inert without
`--diff-base` — and `.github/workflows/**` is untouched (human-led).

`test-check-coverage` cases **m1–m6** pin the profile merge (#3881),
placed after the (e) aggregate-regression pin: (m1) the acceptance case —
two overlapping shard profiles aggregate to the same 100% as one full
profile, and is the merge's counterfactual vehicle (deleting the merge
reports 50%, a 50-point gap); (m2) two disjoint profiles aggregate to the
unchanged figure (the merge is an identity map); (m3) imports
`merge_profiles` directly to pin MAX-for-`set` / SUM-for-`atomic`, which no
gate's printed verdict observes; (m4) a mixed set/atomic pair fails closed
naming both modes; (m5) a same-span num_stmts mismatch fails closed naming
the file and span; (m6) the diff gate over the same overlapping shard pair
as m1 reports the same patch percentage as one full profile, guarding the
`diff_coverage` rewire on a real git temp repo.

The pre-test snapshot (#2124) is pinned on both sides. `test-check-coverage`
(s1–s11): emit serializes the change set with a non-ASCII path key that
round-trips — and (s1b) with a truly-undecodable non-UTF-8 (0xFF) byte
that surrogateescape-decodes and round-trips byte-identically (a real
non-UTF-8 file where the platform allows one, e.g. Linux; where it does not,
e.g. macOS APFS, `emit_changed_snapshot` is driven directly in-process with
the same surrogateescape-decoded key — the (p2)→(p3) synthetic-fixture
fallback — so the binary-byte edge is machine-enforced on every platform,
not self-skipped on darwin); consume produces the correct
verdict; **consume is invariant
to a post-emit work-tree mutation while the recompute path SKIPs, shown
side by side** (s3, the TOCTOU proof); one case each for skip-snapshot
→ skip, missing → exit 1, corrupt → exit 1, digest mismatch → exit 1,
absent digest → exit 1, undecodable-path-at-emit → exit 1, and the
zero-profile guard surviving the `nargs +→*` change (s9, WITHOUT a snapshot);
(s10) a table of
malformed-but-parseable snapshots — a non-string `skip`, a payload carrying
BOTH `skip` and `changed`, and line values `int()` would silently coerce
(bool, numeric string, float, zero, negative, nested list) — each asserted
to exit 1 and never a SKIP; and (s11) zero profiles WHILE consuming a
snapshot — a non-empty changed map fails closed (exit 1), a skip-snapshot
still skips (exit 0). `test-patch-coverage`
(t1–t12) drives the ADVERSARIAL cases end to end through the real
`cmd_test_with_patch_coverage` + `_verify_patch_coverage` with a `go` stub
that mutates state mid-loop exactly as an untrusted test could (it receives
`-coverprofile=<dir>/…` and so can reach the snapshot beside it): a
tracked-file revert (t1) and an untracked-file delete (t2) — the issue's
done-means — plus **snapshot tampering** to a skip-snapshot (t3) and to a
changed-map that drops the file (t4), each asserted to FAIL CLOSED and
never a passing SKIP; a no-mutation control that PASSES (t5); the
emit-before-loop ordering + consume-flag wiring (t6); that the digest
anchor is never exported into the test environment (t7); the **combined
no-profiles path** (t8 deletes both snapshot and profile, t9 tampers the
snapshot and removes the profile) proving the no-profiles skip cannot bypass
snapshot integrity; the **snapshot-pristine profile-deletion path** (t12
deletes only the profile, leaving the snapshot's non-empty changed map
intact) proving zero profiles fails closed as an integrity anomaly rather
than skipping; and the two shell fail-closed branches themselves — a
failed emit (t10) and a failed digest anchor (t11) — each aborting the
coverage loop non-zero. The (e2)/(e3) unit cases pin the same no-profiles
integrity re-check directly on `_verify_patch_coverage`, and (e) that a
skip-snapshot with zero profiles still skips.

## Per-module coverage aggregation ([#3403](https://github.com/kuhlman-labs/fishhawk/issues/3403))

`cmd_coverage` (the body of `scripts/test coverage`; CI ran it until #3882
split the suite into [`scripts/ci-test-leg`](#ci-test-legs-3882) legs) runs **every** `go.work`
module and reports on all of them. It used to run its per-module
`(cd "$m" && go test … -coverprofile=coverage.out …)` subshell as an
UNTESTED command under the script's `set -e`, so the first non-zero module
ended the whole command: a red `backend` hid modules 2-8 (`cli`,
`credstore`, `directory`, `pricing`, `redaction`, `runner`, `verifier`) on
every CI build for as long as the deleted `minio/minio` image kept
`backend/internal/tracestore` red (#3386), and made #3401 look like it had
broken the runner module when it had merely unmasked it.

**Every test loop aggregates since [#4036](https://github.com/kuhlman-labs/fishhawk/issues/4036).**
#3403 first kept `cmd_test` and the verify loops on their first-failure
abort as the "fast inner gate". That split cost the runner's verify-fix
loop dearly: the fix agent saw only the FIRST failing module per
iteration, so a branch red in two modules needed two ~20-minute
iterations to learn what one verify could have told it. Now `cmd_test`
(`scripts/test`), the full verify's patch-coverage loop
(`cmd_test_with_patch_coverage`), and the scoped verify loop
(`cmd_test_scoped`) all run every module in a TESTED context and end with
the same stderr summary as `cmd_coverage` (`scripts/test: N of M modules
failed:` plus one `  - <module>` line per failure, printed by the shared
`_report_failed_modules`), then `exit 1`. M counts the modules the loop
RAN, so a scoped loop's skipped modules are not counted. A passing run
costs exactly what it did; a failing one now also runs the remaining
modules. Only `coverage` CLASSIFIES each failure as BUILD vs TEST, plus
the verify loop in nonce mode (§ "Flake-absorption attest", #4229; with the
module lanes on, a failed narrow module renders `unclassified`). In
the full verify a failed patch-coverage loop exits BEFORE
`_verify_patch_coverage` gates anything: the verdict is already red and
the summary is the last verdict line printed. Under `scripts/test verify`
only the informational `scripts/test: phase total <N>s` line follows it
(§ "Phase timing lines (#5818)"). In nonce mode the absorb attest line
(which reads the surviving profiles) and then the patch-coverage attest
(§ "Patch-coverage attest (#5825)") are printed just before it. The
fail-closed paths are unchanged (`NO_MODULES_MSG` on an unavailable or
empty module list, the scoped loop's ran-nothing refusal, the #2124
snapshot emit/digest ordering ahead of the loop), as is every
`-timeout "$TEST_TIMEOUT"` argument and every `-p "$TEST_P"` except the
narrow lane's `-p 1` (§ "Module lanes (#5819)") and the backend module's parts
(#5802). With the lanes on, the
narrow modules finish in the background and are collected after the wide
module, but M, the summary and its go.work order are unchanged. Pinned by
`scripts/test-patch-coverage` (m1)-(m5) (the real `cmd_test` and
`cmd_test_with_patch_coverage` under a `set -euo pipefail` subshell, both
loop branches, plus all-green controls) and `scripts/test-verify-scope`
a13-a15 (the real copied `scripts/test verify` end to end through the
patch-coverage, plain and scoped loops, via the fixture's
`FIXTURE_GO_FAIL` stub knob).

The contract, in loop order:

- **The module list fails CLOSED.** `cmd_coverage` now enumerates once via
  `_module_list` and exits 1 with `NO_MODULES_MSG` when the list is
  unavailable or empty, exactly as `cmd_test` does. The old
  `while … done < <(modules)` feed iterated ZERO times on a failing
  `go`/`jq` or an empty `go.work` and reported success having tested
  nothing.
- **Stale profiles are deleted before each run.** `rm -f "$m/coverage.out"`
  precedes the module's `go test`. Without it, a module whose test binary
  dies before writing a fresh profile contributes a PREVIOUS invocation's
  `coverage.out` to the aggregate denominator — the silent-shrink hazard,
  inverted.
- **Each module runs in a TESTED context**, so a failure is recorded in a
  `failed` array and the loop continues.
- **Failures are classified BUILD vs TEST** by grepping the module's
  captured output for `[build failed]` / `[setup failed]` — `go test`'s own
  summary-line markers, not a heuristic. A module where one package fails
  to build and another fails its tests is labelled `(build failed)`: the
  marker is present, and that is the conservative direction, since the
  build failure is the one a reader must fix first.
- **The capture is a `tee` to an ORDINAL-keyed scratch log.** The log dir
  is `mktemp -d "${TMPDIR:-/tmp}/fishhawk-covlog-$$.XXXXXX"` (atomic, 0700,
  outside the repo, swept by the shared `EXIT_TRAP` via `_covlog_cleanup`),
  and the filename is keyed by the per-loop ordinal rather than a
  `tr '/' '_'` slug of the module path — that slug is not injective
  (`a/b` and `a_b` both yield `a_b`) and a collision would classify the
  second module from the first module's log. `2>&1` is folded in
  deliberately: `go` writes compile errors to stderr and they must be
  captured to be classified. `set -o pipefail` is already in force, so the
  pipeline's status is `go test`'s, not `tee`'s.
- **A failed `_covlog_mktemp` degrades the LABEL only, and does NOT tee.**
  With no scratch dir the module runs as a bare tested subshell with no
  pipe at all (never a `tee` into a path under an empty `COVLOG_DIR`,
  which under `pipefail` would mark a PASSING module failed), and any
  failure is labelled `(failed, unclassified)`. Re-introducing the abort to
  preserve a label would restore the exact defect this issue reports.
- **Surviving profiles are collected per module** (`[ -f "$m/coverage.out" ]`),
  so a module that DID run still contributes its profile when a sibling
  failed and the aggregate denominator stays honest.
- **The aggregate gate runs behind a count guard.**
  `[ "${#profiles[@]}" -gt 0 ]` is load-bearing twice: `"${arr[@]}"` on an
  EMPTY array is an unbound-variable error under `set -u` in macOS bash 3.2,
  and `check-coverage.py` rejects zero profiles in aggregate mode with an
  argparse usage error (`at least one coverage profile is required`) whose
  exit 2 would bury the real story. With zero profiles the gate is skipped
  with a printed reason and the per-module summary decides the exit code.
- **The gate's status is captured with `|| cov_rc=$?`**, not left to
  `set -e`, so the per-module summary is still printed when the coverage
  threshold ALSO fails.
- **The verdict** is a stderr summary — `scripts/test: 2 of 8 modules
  failed:` followed by one `  - ./backend (tests failed)` line per entry —
  then `exit 1`. It comes AFTER the coverage gate's own output so it is the
  last thing a reader sees (`scripts/test coverage` arms no phase timing
  lines, § "Phase timing lines (#5818)", so nothing follows it), and it names
  every failed module rather than only the first. With no failures `cmd_coverage` returns the gate's status.

Pinned by `scripts/test-patch-coverage`'s (k) block, which drives the REAL
`cmd_coverage` inside a `set -euo pipefail` subshell (the pre-fix abort only
reproduces under errexit, and that harness runs `set +e`) against a stub
`modules`, an env-driven stub `go`, and a stub `check-coverage.py` that
records its argv and exits with `$COVGATE_RC`: k1 aggregation plus the
stale-profile negative argv assertion, k2 build-vs-test classification, k2d
the no-tee mktemp degrade, k3 the all-green control, k4 the zero-profile
guard, k5 both module-list fail-closed inputs, k6/k7 a failing aggregate
gate with and without a module failure, and k8 the static shape.

The loop's shape (`cmd_coverage`; CI's legs run each part the same way,
#3882):

```sh
profiles=(); failed=()
while IFS= read -r m; do
  rm -f "$m/coverage.out"
  if ! (cd "$m" && go test -race -coverprofile=coverage.out -covermode=atomic ./...) 2>&1 | tee "$log"; then
    if grep -q -e '\[build failed\]' -e '\[setup failed\]' "$log"; then failed+=("$m (build failed)"); else failed+=("$m (tests failed)"); fi
  fi
  if [ -f "$m/coverage.out" ]; then profiles+=("$m/coverage.out"); fi
done <<< "$(go work edit -json | jq -r '.Use[].DiskPath')"
if [ "${#profiles[@]}" -gt 0 ]; then
  python3 scripts/check-coverage.py --threshold 80 --exclude '/db/' "${profiles[@]}" || cov_rc=$?
fi
# then: print one summary line per entry of "${failed[@]}" and exit 1 if any
```

## Required GitHub Actions validation (#4885)

`ci.yml` owns the required `CI Pass` rollup. Its always-on
`repository-checks` job runs `scripts/test verify --no-tests`, strict `scripts/check-skill-facts`, the recorded
review-prompt evidence check, actionlint, and `test-ci-workflows.py`.
All hosted workflows pin Ubuntu 24.04 (`ubuntu-24.04-arm` for native ARM).
The `ubuntu-latest` migration to 26.04 (actions/runner-images#14748) must not
change the OS implicitly; a runner upgrade is a separate validated change.
The repository job ensures zsh (`zsh=5.9-6ubuntu2` when not preinstalled, with
apt retries and an `archive.ubuntu.com` mirror fallback if
`azure.archive.ubuntu.com` fails to resolve, #5177) for `test-dev`. The
`backend-rest` Go leg uses the same install for the MCP shim's real .env
evaluator tests and logs each shim test result with `go test -v`.
`ci.yml` and the four release workflows download the pinned golangci-lint
installer to a file, with up to five retries in about two minutes, and then run
it. Never pipe a download into a shell or `tar`: a step without `shell: bash`
has no `pipefail`, so a failed download would pass the step (#6506).
`test-ci-workflows.py` refuses the usual forms in every workflow and action
`run` step under `.github/`; it does not read script files that a step calls.
The prompt check uses the PR base SHA or the push's BEFORE SHA, with full
history; comparing a main push to `origin/main` would compare the commit to
itself and incorrectly skip evidence validation. No model key is needed.

**ADR-157 head checkout and leaf jobs ([#5826](https://github.com/kuhlman-labs/fishhawk/issues/5826)).**
Four leaf jobs may be credited by a forge-check declaration: `Repository validation`, `Go (test <leg>)`,
`Go (coverage gate)` and `TypeScript (lint + build + test)`. Each one checks out
`github.event.pull_request.head.sha` instead of `refs/pull/N/merge`. On push the
expression is empty, so the checkout falls back to `github.sha`.

- **Other jobs.** The remaining jobs (`detect`, `openapi`, `docker-build`, `site`,
  `helm`, `infra`, `gate-image` and the `CI Pass` rollup) are outside the verify
  command and keep the merge-ref checkout.
- **Every PR.** The head checkout applies to every PR, not only Fishhawk runs (the Captain, 2026-11-30):
  - A Fishhawk merge loses nothing, because ADR-090 D1 refuses a behind head.
  - The main ruleset does not require an up-to-date branch, so the merge ref was
    only ever main as of the PR's last push.
  - CI on the push to main is the backstop.
- **Contract test.** `test-ci-workflows.py` pins:
  - the four names, their `CI Pass` membership and their head refs;
  - the default ref on every other job;
  - that `ci.yml` is the only `pull_request` workflow, that no workflow uses
    `pull_request_target`, and that no workflow grants `checks:` or `statuses:`
    write. That last check is the ADR-157 D3 credential attestation.

  Renaming a leaf job, or adding a PR workflow, fails the contract test with the steps to follow.
- **Diffs.** The base-diffing checks (`check-review-prompt-eval` and the patch gate)
  diff from the merge base, so a behind head gates only its own lines.

`go-coverage` applies the aggregate gate and, on pull requests, the patch gate
(§ "CI test legs"). Path-filtered Go tests include module assets (embedded JSON, migrations and
fixtures), canonical schemas/API/ADR inputs, scripts, and workflow changes.
Site builds, Helm render, Terraform fmt/validate and gate-image builds feed
`CI Pass` through job dependencies; reusable workflows have no independent PR
triggers. Static image pin checks run for every change; image rebuilds run
only for image/validation/publisher inputs. `test-ci-workflows.py` pins the
cross-workflow dependencies, representative routing inputs, release authority,
queue limits and deployment protection checks. It requires PyYAML 6.0.3 in a
disposable venv. actionlint 1.7.12 does not recognize GitHub's `concurrency.queue`
yet: CI suppresses only that exact diagnostic and the contract test validates
`queue` values and their cancellation pairing. All concrete jobs have timeouts.

Main image publishers are reusable workflows called after successful `CI Pass`
on the same push. Each publisher serializes mutable-tag promotion and checks
that its image inputs still match main (a later docs-only commit is harmless). Backend images get the full commit in both binary
metadata and their `sha-<full>` tag (the short alias remains compatible); `:main` is promoted after signing. Gate
images are built and validated once per architecture on native runners, passed
as immutable workflow artifacts, then pushed and assembled without rebuilding.
An obsolete run may retain its commit tag, but cannot overwrite `:main` after
newer image inputs have arrived. Rerun all jobs of a main CI run to regenerate expired
one-day image artifacts before retrying publication. A failed publication is a
failed CI workflow run even though the validation-only `CI Pass` is green.

Release lint/tests and binary compilation run with contents-read permission.
Signing and GitHub Release publication run in separate jobs, using artifact
handoff and strict missing-asset checks. Backend image build/push remains in
the publisher to preserve BuildKit provenance/SBOM attestations; no test code
runs with publication credentials. SBOM generation cannot auto-upload assets
before checksum signing and the final immutable-release publication.

Fishhawk fan-out uses `queue: max`: up to 100 pending siblings are retained,
with one running at a time. The backend fan-out cap must remain below that
queue capacity; GitHub cancels arrivals above capacity. PR updates cancel older
checks for that PR. Main pushes use independent run groups so GitHub cannot
replace a pending code push with a docs-only push and lose its image trigger.
Image publishers also use `queue: max`: CI completion order need not match
commit order, so an older run must not replace a newer pending publisher.
The freshness check rejects obsolete inputs when each publisher runs.

## CI test legs ([#3882](https://github.com/kuhlman-labs/fishhawk/issues/3882))

`scripts/ci-test-leg` is the partition behind CI's `go-test` matrix. CI used
to run `scripts/test coverage` (every module, serially, on one 4-vCPU runner,
~15-20 min); it now runs ten legs in parallel and a `go-coverage` job merges
their profiles and applies the same `--threshold 80 --exclude '/db/'` gate.

| Leg | Tests |
|---|---|
| `backend-mcp` | `backend/internal/mcpserver` |
| `backend-server-a` | `backend/internal/server`, `-run '^Test[AN-R]'` |
| `backend-server-b` | `backend/internal/server`, `-run '^Test[BCT-V]'` |
| `backend-server-c` | `backend/internal/server`, `-run '^Test[D-M]'` |
| `backend-server-d` | `backend/internal/server`, `-skip` of all these letters: every other test |
| `backend-storage` | `backend/internal/{postgres,integration/mcp}` |
| `backend-rest` | every other `backend` package |
| `runner-main-a` | `runner/cmd/fishhawk-runner`, `-run '^TestRun'` |
| `runner-main-b` | `runner/cmd/fishhawk-runner`, `-skip '^TestRun'` |
| `rest` | every other `runner` package + every other `go.work` module |

**Complete by construction.** `backend-rest` and `rest` are COMPUTED from
`go list` / `go.work` minus the fixed parts, so a new package or a new module
lands in a leg with no edit. `-run X` / `-skip X` of one regex are exact
complements, so the two halves of `fishhawk-runner` never drop or
double-run a top-level test, example or fuzz seed (package setup and any
`TestMain` run in both). `server` has four parts: three `-run ^Test[letters]`
without a common letter, and one `-skip` of exactly those letters, which takes
every other name, also one added later. The blocks that parts share are merged by `check-coverage.py`
([#3881](#merging-overlapping-profiles-3881)), so the denominator counts each
statement once. `^TestRun` was picked from measured per-test times (~52/48).
`server` was split because the single leg reached Go's 20m package timeout
([#5802](https://github.com/kuhlman-labs/fishhawk/issues/5802)), and went from two
legs to four when the slower half took up to 1,087 s
([#6731](https://github.com/kuhlman-labs/fishhawk/issues/6731)). Per-test times
measured on 2026-12-31 give each of the four 24 to 26 % of the package.

**A split changes which test runs last.** Tests that leave process-global state
behind can pass in the whole package and fail in one part. Restore it in
`t.Cleanup`, as `restoreProviderAfter` does for the `workmgmt` provider registry.

**Proven, not assumed.** `--check-partition` fails closed when a package is
tested by no leg, a leg names a package that does not exist, a package is
claimed twice by anything other than a `-run X`/`-skip X` pair of one regex or
a complete split by letters (#6731), a part of such a split is missing (#5802),
or a leg has arguments other than `-v`, `-run X` and `-skip X` without a `/`; `go-coverage`
runs it before the gate, and also fails when a leg in `--list` delivered no
profiles (a leg added to the script but not to the YAML matrix). Each failure
branch was reddened by mutation when the script landed, and
`test-ci-workflows.py` keeps the split mutations as a standing test.

**Same environment as `scripts/test`.** The script sources `scripts/test`
lib-only (`FISHHAWK_TEST_LIB_ONLY=1`), so every leg gets the `GIT_CONFIG_*`
pins, `TESTCONTAINERS_RYUK_DISABLED`, the `fishhawk-test-postgres` lease and
reap, `-race`, `-p "$TEST_P"` and `-timeout "$TEST_TIMEOUT"`. Like
`cmd_coverage` (#3403), a failing part does not stop its leg: every part runs
and the leg exits 1 naming each failed part. A part whose package list came
back empty is refused rather than run (`go test` with no packages would test
only the module root).

**Patch coverage in CI ([#5827](https://github.com/kuhlman-labs/fishhawk/issues/5827)).**
On pull requests `go-coverage` also runs `--patch-coverage` over the merged
profiles. The base is `github.event.pull_request.base.sha`, passed through env.
The mode calls `scripts/test`'s own bucketing, snapshot, digest and
`_verify_patch_coverage`, so the 85% threshold, five-statement floor and `/db/`
exclusion cannot drift from local verify. Two differences are deliberate:

- It fails closed where local verify skips: an empty, unresolvable or unrelated
  base, an unbucketable change set, a skip-marker snapshot, or Go changes with no
  profiles. Only "no changed non-test Go file" skips, as locally. The checkout
  uses `fetch-depth: 0` so the base and the merge base are present.
- Credit is per package. The legs profile without `-coverpkg`, which would
  replace per-package instrumentation and change the aggregate gate. So only a
  package's own tests cover its lines, where local verify also credits sibling
  packages (`test-patch-coverage` case (j) versus (u5)). CI is stricter, never
  looser. Replayed over the 20 PRs merged in the 26 hours before 2026-11-30
  23:00 UTC, it would have failed none; 16 had gated lines, the lowest at 86.1%.

```sh
scripts/ci-test-leg --list                 # the matrix
scripts/ci-test-leg --plan backend-rest    # the go test parts of one leg
scripts/ci-test-leg --check-partition      # the proof
scripts/ci-test-leg rest /tmp/profiles     # run one leg locally
scripts/ci-test-leg --patch-coverage origin/main /tmp/profiles/*.out  # CI's patch gate
```

Rebalancing is a small change to `HEAVY_BACKEND` here, or in `scripts/test` to
`RUNNER_SPLIT` or the letters in `SERVER_A`, `SERVER_B` and `SERVER_C`. The letters
also occur in the mutation cases of `test-ci-workflows.py` and in the table above.
Update them together, plus the YAML matrix only when a leg is added or removed.

## Gate image: `verify --no-tests` and `--in-gate-image` (E51.17 / [#3966](https://github.com/kuhlman-labs/fishhawk/issues/3966))

The image, its pins, the drift chain and the operator workflow are documented
in `deploy/gate-image/README.md`; this section covers the `scripts/test` side.

- **`_verify_gate_image_pins`** runs `scripts/check-gate-image --root $ROOT`
  (STATIC mode: files only, no Docker, no network) right after
  `_verify_decision_record_tripwire`. It skips with a printed reason when the script is
  missing or not executable, which keeps the fixture ROOT of
  `test-patch-coverage` from running it against a fixture
  (`test-verify-scope`'s fixture ships a recording stub instead, because the
  lint leg's host check below refuses without one). A violation exits 1 and fails verify, so bumping the CI
  golangci-lint pin (or the go directives) without the Dockerfile ARG fails
  in-loop, and so does a `HELM_VERSION` below v4 (test-helm-render r9's
  `helm install --dry-run` needs a cluster on Helm v3; the image has none).
- **`verify --no-tests`** runs the lock and every leg above, then returns
  before the test loop and the patch-coverage gate, printing a reason naming
  #2137. With an explicit `--packages` it is REJECTED (it scopes a test loop
  that does not run); the `FISHHAWK_VERIFY_PACKAGES` env fallback is ignored
  with a printed note.
- **`lint --in-gate-image` / `verify --in-gate-image`** (the latter implies
  `--no-tests`, and is rejected with `--packages`) run the subcommand inside
  the image. Order, each step failing closed: argument validation; docker
  absent → exit 1 (never a skip); for verify, the HOST verify lock, whose
  refusal exits 73 exactly as `verify`'s does (a
  container cannot share it, since `kill -0` liveness does not cross PID
  namespaces, so the container gets a private
  `FISHHAWK_VERIFY_LOCK_PATH=/tmp/fishhawk-verify.lock`); resolve
  `$FISHHAWK_TEST_GATE_IMAGE` (default
  `ghcr.io/kuhlman-labs/fishhawk-gate:main`) to an image ID, pulling once if
  absent; `scripts/check-gate-image --image <ID>`, refusing on any pin
  mismatch so a stale cached image cannot report CI-identical results; read
  the image's `/etc/passwd` and append an entry for the caller's uid when none
  maps it (an unreadable one refuses), because a nameless uid makes `whoami`
  fail and test-helm-render r9h with it; then
  `docker run` on that same ID with that passwd file mounted read-only over
  `/etc/passwd`, the checkout (and an outside git common
  dir) mounted at its own path, `--user uid:gid`, persistent `gocache` and
  `gomodcache` under
  `${FISHHAWK_GATE_CACHE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/fishhawk-gate}`,
  the per-checkout `gate-image` lint cache
  (`<git-dir>/fishhawk-lint-cache/<root-key>/gate-image`, § "Lint" above; an
  uncreatable one refuses) mounted at `/lintcache`,
  command-scope `safe.directory=*`, and no docker socket. The exit status is
  the container's. Network on, mount read-write: CI parity, not isolation.
- **`lint` now parses its arguments**: `--in-gate-image` is the one option and
  anything else exits 1 (it used to be ignored silently).
- **`scripts/check-gate-image --host`** (#4245) is the lint leg's
  host-toolchain precondition (§ "Lint" above): it compares the host's
  golangci-lint version and build Go, and its standalone gofmt's Go, with the
  Dockerfile pins, and (#5453) the `go` on PATH with the go.work / go.mod
  directives under GOTOOLCHAIN=local, never touching docker or the network.
  It exits `3` for host-only mismatches, which `lint` maps to exit 75.

### Testing

`scripts/test-in-gate-image` (in `_verify_gate_harnesses`) executes a copy of
the real `scripts/test` + `scripts/check-gate-image` + Dockerfile in a temp git
fixture, with a fake docker on a PATH built from symlinks to only the needed
binaries (never `/usr/bin`, which holds docker on Linux). The fake answers
`image inspect` / `pull` / the pin probe from env knobs and records the inner
command's argv and whether the harness-owned lock was held at that instant.
Lib-only cases drive `cmd_verify` with every leg stubbed (always including
`_verify_gate_harnesses`, which would otherwise recurse). Cases: argument
rejection before the docker probe (with docker absent too), the docker-absent
refusal, the host lock (held during the run, refused with exit 73 on a live
holder with docker never invoked, released after a failing run), the full argv contract,
the primary vs linked-worktree common-dir mount, exit-status propagation, a
mismatching image never running the inner command, image resolution (pull
fallback, failed pull, non-ID inspect output), a missing check script, an
uncreatable cache dir, the per-checkout gate-image lint cache mount (primary
vs linked worktree) and its two refusals, `--no-tests` skipping the test loop, the pin leg's skip
/ failure / `cmd_verify` wiring, and both new harnesses' wiring. The header
lists the counterfactual run against each control.

## Scoped verify + the per-repository verify lock (E68.39 / [#3315](https://github.com/kuhlman-labs/fishhawk/issues/3315))

Two controls in `scripts/test`, pinned together by `scripts/test-verify-scope`.

### `scripts/test verify --packages <repo/rel/pkg,...>`

The runner's in-loop verify gate re-runs the whole `go test -race ./...` loop on
every fix-up iteration, which is where a 25–40 minute implement stage comes from.
The SCOPED form restricts **only that loop** to the listed packages in the
modules that own them; every other module is skipped entirely, and the skip is
what produces the saving (`>>> ./cli (no scoped packages — skipped)`).

- The value is a comma-separated list of repo-relative package **directories**
  (`backend/internal/run,cli/internal/spec`), not import paths and not `./...`
  patterns. A package equal to a module root maps to that module's `.` package.
- `FISHHAWK_VERIFY_PACKAGES` is the environment fallback the runner injects. The
  CLI flag WINS when both are present.
- `--packages` with an EMPTY value is a caller bug, not a request to run
  unscoped: it exits 1 with the usage line. Silently widening would hide a
  runner-side defect that produced an empty list.

**Unchanged in scoped mode**, deliberately: `cmd_lint`, the ARCHITECTURE.md
doc-line budget, the schema-sync drift check, `_verify_gate_harnesses`, the site
voice gate, the site IA gate, the ADR record gate, the gate-image pin check and
the pipefail grep guard. Those are the agent's fastest lint/format
feedback, and skipping them would trade a real in-loop signal for a second or
two. The cost is that a passing first iteration pays those legs twice (once
scoped, once in the full re-verify) — see the PR notes on #3315 for the measured
numbers and the natural follow-up.

**The patch-coverage gate is SKIPPED in scoped mode, not narrowed.** Its
denominator is the WHOLE branch diff; a run that tested a handful of packages
cannot honestly gate that, and narrowing the denominator to the scoped packages
would produce a coverage verdict the run did not earn. This is a deliberate
deviation from the issue's literal wording. The #2124 pre-test
snapshot/digest machinery is therefore left completely **un-armed** in scoped
mode rather than armed and weakened — no `--emit-changed-snapshot` call is made
at all — and the full committed-tree gate still runs it in full.
For a decomposition child's implement stage, the full committed-tree gate is
the parent's fan-in merge-candidate pass. The child's slice gate runs one
scoped verify over the slice's reverse-import reach, so patch coverage is
enforced only at fan-in (#5498; `runner/README.md` § "Slice gate").

**Fail-safe direction: WIDEN, never narrow.** `_verify_scope_buckets` returns
non-zero after printing a one-line reason, and `cmd_verify` then falls through to
the full unscoped loop, for each of:

| Condition | Printed reason |
|---|---|
| package owned by no `go.work` module | `--packages entry '<p>' is not inside any go.work module` |
| value carrying a tab or newline | `--packages value contains a tab or newline this layer cannot present` |
| empty list element (`a,,b`) | `--packages contains an empty entry` |
| module list unavailable | `could not enumerate go.work modules to scope --packages` |

`cmd_test_scoped` additionally fails **closed** (exit 1, `NO_MODULES_MSG`) on an
unavailable/empty module list, and fails closed again if the bucketed modules
match nothing in the loop's own enumeration — a scoped loop that ran zero
packages must never report success. A failing scoped module does not stop
the next one: the loop ends with the per-module failure summary and exits 1
(#4036, see "Per-module coverage aggregation").

### The verify lock

Two concurrent `scripts/test verify` invocations on one worktree family contend
on golangci-lint's global lock and on the shared testcontainers Postgres, and the
loser fails category-B behind a misleading scope-drift framing (#2645).

- **Key**: `<git-common-dir>/fishhawk-verify.lock`, or `$FISHHAWK_VERIFY_LOCK_PATH`
  when set (below). The common dir is SHARED by the main checkout and every
  linked worktree, so an agent's run worktree and a shell verify in the main
  checkout genuinely contend. A TMPDIR-keyed path would not guarantee that (the
  runner's gate env is a default-deny allow-list, so a differing TMPDIR would
  leave the control inert while appearing to work). Living inside `.git` also
  keeps it invisible to `git status`, so it can never pollute the
  scope-completeness or untracked-file gates.
- **Override** (`FISHHAWK_VERIFY_LOCK_PATH`, ADR-063 / #2134): `_verify_lock_path`
  consults it FIRST. The runner's throwaway verify checkout is a
  `git clone --no-hardlinks` with a common dir of its OWN — not a linked
  worktree — so the derivation above would key the runner's lock to a directory
  no shell verify ever looks at and the #2645 contention would reopen while
  looking locked. The runner resolves the PRIMARY repository's
  `<git-common-dir>/fishhawk-verify.lock` (`verifyLockPathEnv`,
  `runner/cmd/fishhawk-runner/verifyscope.go`) and injects it after
  sanitization, the same post-sanitization ride `FISHHAWK_VERIFY_LOCK_OWNER`
  takes; the name is on BOTH explicit deny-lists (runner `gateEnvDeny`, CLI
  `verifyEnvDeny`) as well as off every allow-list, so an ambient value can
  never re-key a gate child's lock. Set with a usable parent directory → that
  path is the lock, byte-exact. Set with a parent directory that does not exist
  → DEGRADES to no locking with a one-line reason naming the variable (never a
  lock silently keyed elsewhere, never a failure, never a `mkdir`). Unset or
  empty → the common-dir derivation, unchanged. Pinned by
  `scripts/test-verify-scope` b14–b16 (b14 drives the real verify from a clone
  against a holder at the override path, and shows the same run WITHOUT the
  variable never meets it) and, cross-boundary, by the runner's
  `TestRunnerEnvDrivesRealScriptsTestVerify` lock-path arm.
- **Gate-harness carve-out** (#3451): `_verify_gate_harnesses` strips both
  `FISHHAWK_VERIFY_LOCK_PATH` and `FISHHAWK_VERIFY_LOCK_OWNER` (builtin `unset`
  in a subshell around each harness exec) before running any harness, because a
  harness is a CHILD of the verify invocation already holding that lock.
  Without the strip, a harness driving its own nested `cmd_verify`
  (`test-patch-coverage`'s (f) block) inherits the override and classifies the
  PARENT's own lock as `live-runner`, waiting out the budget and then refusing
  — the 600s-per-harness counterfactual observed on every runner-driven verify
  on `main`, run be4f59f4. Pinned by `test-patch-coverage` (a7).
- **Primitive**: an atomic symlink whose TARGET is `<pid>:<kind>` — one
  `symlink(2)` that fails `EEXIST` if the path is taken, so the lock carries both
  its owner and its kind from the instant it exists. Same construction as the
  container lease's `_lease_lock`.
- **Kind**: `runner` when `FISHHAWK_VERIFY_LOCK_OWNER=runner` is in the
  environment, `shell` otherwise. The runner appends that marker to the gate env
  AFTER sanitization, so an ambient value never reaches the gate subprocess.
- Among `scripts/test` subcommands, taken by `verify` ONLY (the runner's Go-side counterfactual holder below is the one other taker). `test` / `coverage` / `lint` / `single` are unaffected,
  so the escape hatch the refusal names stays always available.

Semantics, by the kind of the invocation MEETING a live holder:

| Meeting | Behaviour |
|---|---|
| SHELL meets any live holder | **Refuse immediately.** Exit 73, no sleep, no poll, and an actionable message naming `scripts/test single -run TestX ./your/package/...`. |
| RUNNER meets a live SHELL holder | **Wait**, bounded by **600 seconds** at a **2-second** poll, announcing the wait once. Most holders finish inside that and the runner then acquires with no concurrency at all. |
| RUNNER meets a live SHELL holder, budget EXPIRED | **Displace**, with a loud one-line warning naming the deposed pid and stating that two verifies may now contend. That warning is printed on every COMPLETED displacement — including the one where the freed lock is then won by somebody else and this invocation refuses (the steal's `rc=2`), because the victim is running unprotected either way. The wedged-holder escape hatch, not the normal path. It displaces at most once per invocation, and only against the holder it actually waited on — see "The displacement stays valid through the unlink". |
| RUNNER meets a live RUNNER holder | Wait on the same budget, then **refuse** (exit 73) naming both pids. Two concurrent runner verifies on one worktree family is a bug to surface, not one to paper over by stealing. |

**Every refusal exits 73 (`VERIFY_EXIT_LOCK_REFUSED`, sysexits(3) `EX_CANTCREAT`, #4022), never 1.**
A refusal judged nothing, and an exit 1 reads to the runner as a red tree. `_acquire_verify_lock_at`
returns 73 at every refusal site — the shell-kind immediate refusal, runner-meets-runner after the
budget, the retaken-after-displacement refusal, and both never-settled restart bail-outs —
`_acquire_verify_lock` propagates it, and both `verify` and `verify --in-gate-image` exit with it. A
red tree still exits 1. The refusal TEXT is unchanged. `VERIFY_EXIT_TEMPFAIL=75` is declared beside it
for the same contract; the lint leg's host-toolchain precondition exits 75 on a host or gate-image tool
mismatch against coherent pins (§ "Lint", #5453). The contract, and what the runner
does with each code: `docs/spec/workflow-v2.md` § "Verify exit-code contract".

**What the runner does with a RUNNER-meets-RUNNER refusal (#3948, #4022).** The runner's committed-tree
gates (the verify-fix loop, the single-shot gate and the #960 pre-push strict re-verify) recognise the
refusal by its exit code 73 (#4022; #3948 matched its text), re-run the verify in place a bounded number
of times per gate site (each re-run is itself one bounded 600s wait inside the verify command, so the
runner adds no sleep of its own), and then fail the stage category C with a `verify_lock_contended:`
reason, retryable in place. A contended verify never reaches the fix agent and never spends the
infra-flake absorb. That is a bounded RUNNER behaviour, not a licence for a shell caller to retry — the
rule below is unchanged. Long-form: `runner/cmd/fishhawk-runner/README.md`.

**Do not poll a refusal.** It is a fast failure, not a queue — retrying it in a
loop is what killed run a662ed6f category-A. Narrow to `scripts/test single` on
your package instead.

`FISHHAWK_VERIFY_LOCK_WAIT_SECONDS` / `FISHHAWK_VERIFY_LOCK_POLL_SECONDS` override
the 600/2 defaults, and `FISHHAWK_VERIFY_LOCK_SELF_PID` injects this invocation's
identity. All three are DEV-ONLY in the same sense as the other `FISHHAWK_*`
knobs: the runner's gate env is a default-deny allow-list and `FISHHAWK_` is not
an allowed prefix, so an ambient value never reaches the gate subprocess.
`FISHHAWK_VERIFY_LOCK_PATH` is the one lock variable the runner DOES set — by
its own post-sanitization injection only, never inherited (see "Override").

- **Counterfactual holder** (E85.3 / #4143): the runner itself takes this lock
  in Go, as a `<pid>:runner` holder (`<pid>` = the `fishhawk-runner` process),
  while it executes a plan-declared counterfactual
  (`runner/cmd/fishhawk-runner/counterfactual.go`). It is a protocol-compatible
  SUBSET: the same atomic `symlink(2)` on the same path (`verifyLockPathFor`,
  the one derivation `FISHHAWK_VERIFY_LOCK_PATH` also uses), a bounded wait
  (600 s at a 2 s poll), NO prune and NO steal, and a release that removes the
  link only while it still names this holder. It is held for ONE `go test` run
  (at most 5 minutes), never across a counterfactual or the phase, and after
  each release the runner waits at least 5 seconds before taking it again, so a
  polling `scripts/test` runner invocation can claim it in between. **Shell
  refusal window**: while a counterfactual run holds it, a shell
  `scripts/test verify` meets a live `runner` holder and refuses immediately
  (use `scripts/test single`), and a runner-marked verify waits and, past its
  budget, refuses (runner meets runner). **Crashed-runner residual**: the Go side
  never prunes, so a link left by a runner that died mid-run (a dead `<pid>`)
  costs the next counterfactual the full 600 s wait, recorded as
  `error/verify_lock_unavailable`, until any `scripts/test` invocation prunes the
  dead holder.

### The prune is SERIALISED, not merely narrowed

A dead or garbage holder is pruned — but the prune itself is exclusive, via a
second atomic symlink at `<lockpath>.prune`. Without that, this interleaving is
real, with lock L held by dead pid D:

```
A reads L -> classifies D dead        B reads L -> classifies D dead
A: rm L ; ln -s A -> L   (A proceeds, holding a LIVE lock)
B: rm L  <- removes A's FRESH LIVE lock, acting on its stale classification
   ln -s B -> L          (B proceeds)   -> both believe they hold it
```

Re-reading immediately before the `rm` only narrows that window; it does not
close it. Holding the marker, the pruner RE-READS the lock and removes it only
if it still names a dead (or garbage) holder; if a live holder appeared it leaves
it alone and the caller falls through to the normal live-holder path. A
successful prune confers NOTHING on its own: `_verify_lock_prune_and_acquire`
returns 0 only when it actually acquired, and every other outcome sends the
caller back to re-classify from the top. The marker is released by the same EXIT
trap, only when this invocation created it.

#### Recovering the marker is exclusive too

A pruner killed mid-prune must not wedge every later invocation, so a marker
whose owner is dead is recoverable. Recovering it by the naive read/`kill -0`/`rm`
would be the IDENTICAL defect one level up: two recoverers both observe the dead
owner, A removes the marker and plants its own, and B — acting on the
classification it took BEFORE A ran — deletes A's FRESH LIVE marker, after which
both prune the lock.

`_verify_lock_recover_marker` therefore takes the observed owner as an ARGUMENT
(the staleness is the hazard, so it is modelled rather than papered over by a
fresh read) and makes the removal both exclusive and conditional:

- the right to reap a marker owned by `<victim>` is claimed by an atomic symlink
  at `<lockpath>.prune.reap.<victim>` — CONTENT-ADDRESSED by the victim, so two
  recoverers acting on the same observation cannot both hold it;
- holding the claim, the marker is RE-READ and removed **only** if it still names
  `<victim>`. A fresh marker planted by whoever got there first names a different
  pid and is left strictly alone.

It creates nothing at `<lockpath>.prune`: the caller restarts classification and
competes for the marker with the same atomic `ln -s` everyone else uses, and the
function returns 0 only when it actually removed the marker it was asked about.

**Residual, stated:** a claim is NEVER broken, not even one whose owner is dead —
breaking a claim would reintroduce the same race one level deeper, and each
further level could only narrow the window, never close it. So a recoverer
SIGKILLed inside the microseconds it holds a claim wedges recovery of that ONE
dead marker. The acquisition loop's restart budget turns that into a loud refusal
naming `<lockpath>.prune` and its `.reap.*` siblings to remove by hand. A wedge
an operator can clear with one `rm` is a better trade than a mutual exclusion
that is merely narrow.

### The displacement stays valid through the unlink

The runner's expiry displacement has the same shape of hazard: the decision is
made at classification and acted on afterwards. An unconditional `rm -f "$lock"`
would delete whatever is at the path — and in that window the wedged shell holder
can release and a DIFFERENT invocation, including a RUNNER one, can acquire.
Removing that fresh lock produces exactly the two concurrent runner verifies the
live-runner row above exists to refuse.

`rm` cannot be made conditional, but `mv` can be made EXCLUSIVE. `_verify_lock_steal`
holds the prune marker (excluding a concurrent pruner, which also removes the
lock), renames the lock to a private `<lockpath>.stolen.<pid>` — one atomic
`rename(2)`, so of two invocations racing to displace the same entry exactly one
succeeds — and then READS what it actually took. Anything other than the
`<pid>:shell` target the budget was spent on is a MIS-TAKE: the entry is put back
with a non-clobbering `ln -s` and the displacement is REFUSED, sending the caller
back to re-classify and meet the new holder through the normal branches. It
returns 0 when it displaced and acquired, 2 when it displaced but lost the free
lock to someone else (which arms the never-displace-twice refusal), and 1 when no
displacement happened at all. The caller prints the loud displacement warning for
BOTH 0 and 2 — a `rc=2` displacement is no less complete than a `rc=0` one, so
announcing only the case that ends holding the lock would let a real displacement
pass silently — and adds a second line on 2 naming the lost re-acquisition.

**Residual, stated:** the restore is a non-clobbering `ln -s`. If a THIRD
invocation acquired the freed path between the mis-take and the restore, the
mis-taken holder's entry is gone and it becomes a phantom holder. That needs two
separate acquisitions inside the same microseconds and this invocation still
refuses, but it is a window rather than a guarantee — a clobbering `mv` restore
would delete the third invocation's live lock instead, which is strictly worse.

Holder liveness is ESRCH-only (`_pid_alive`, #4858): only `No such process`
reads dead, and EPERM reads live. See "Liveness contract: ESRCH-only" under the
`scripts/dev` section for why and what it costs.

**Residual, stated:** `_pid_alive <pid>` succeeding does not prove the pid is the
ORIGINAL holder — a reused pid reads as live, including one reused by another
user's process (EPERM). That is the identical residual the container lease
already accepts, and the consequence here is a bounded wait plus a loud
displacement, or a refusal with an escape hatch printed in the message — never
a lost or corrupted run. A refusal on an EPERM holder adds `pid N is alive but
not signalable by you (another user's process, a reused pid, or a confined
shell); if it is stale, remove <lock path>`.

### Degrades to no locking

Three conditions each degrade to running verify WITHOUT the lock, with a printed
one-line reason and never a failure: git absent from PATH, `$ROOT` not a git work
tree, and a BARE repo. The bare-repo case guards on the printed
`--is-inside-work-tree` VALUE rather than its exit status, because a bare repo
prints `false` yet exits 0 — the same trap `_verify_schema_sync` documents.

### Release

An EXIT trap removes the prune marker only when it still names us, and the lock
only when it still names US — so a lock this invocation refused on, or one that
was displaced out from under it, is never removed.

### Testing

`scripts/test-verify-scope` (bash, hermetic: temp-dir git fixtures with stubbed
`go`, `golangci-lint`, `sleep` and `docker` on PATH; no network, no real Docker,
and no Go toolchain except in S3–S12 and S14–S18, which skip without one) is wired into `_verify_gate_harnesses`, so a regression fails
`scripts/test verify` in-loop rather than only when a human runs the harness.

- **a1–a12** cover the scoped form: one `go test` in the owning module and NONE
  in the others (the saving IS the skipped module, so that absence is the
  load-bearing assertion); the unscoped no-regression control; the env fallback
  and CLI-beats-env precedence; the empty-value exit 1; all three widening
  fail-safes asserted on the FULL widened argv, not just the exit code; the
  scoped patch-coverage skip paired with its unscoped control (`a9` proves `a8`
  is a scoped-mode branch and not a broken gate); every non-test leg recorded as
  having run in BOTH modes AND still gating in both (`a11` drives a real
  over-long `ARCHITECTURE.md` line to a non-zero exit); and the scoped loop's
  fail-closed branch when the module list changes under it.
- **b1–b13** cover the lock: the shell refusal, asserted to exit exactly 73 and
  to run no tests, no lint and — the STRUCTURAL proof of promptness, never an elapsed-time bound — zero
  recorded `sleep` calls; the dead-holder prune; the prune RACE driven exactly as
  written above, with B's classification taken BEFORE A's acquire and exactly one
  proceeding; the live and dead prune-marker branches; the MARKER-recovery race
  (`b3d`–`b3g`), where the second recoverer's observation is passed IN as an
  argument so the helper cannot re-read its way to the right answer — which is
  what distinguishes serialisation from sequential re-reading — paired with the
  same-victim back-off, an uncontested positive control so those two pin
  exclusivity rather than a recovery that never fires, and an end-to-end run of
  the whole interleaving asserting exactly one holder remains; runner-waits-then-
  acquires for both holder kinds; runner-displaces-a-shell on expiry; the
  displacement under HOLDER TURNOVER (`b5b`), where the classified shell holder
  has been replaced by a RUNNER one before the unlink and the fresh runner lock
  must survive, with its positive control (`b5c`) and the live-pruner back-off
  (`b5d`); the COMPLETED-but-lost-re-acquisition displacement (`b5e`), which
  pins that the warning is owed on the steal's `rc=2` and, in the same run, the
  steal-at-most-once refusal it arms; the restart bail-out under repeated
  dead/free churn (`b5f`), whose assertion is that the loop TERMINATES in a
  refusal at all, returning 73; runner-REFUSES-a-
  runner on expiry (73), asserted on lock STATE and not only on the message; all three
  no-locking degrades as separate cases; a real `git worktree add` proving a
  linked worktree resolves the SAME lock path (which is what makes the control
  contend at all); the three release branches; and one case per classification
  verdict.
- **b14–b16** cover the `FISHHAWK_VERIFY_LOCK_PATH` override (ADR-063 / #2134):
  `b14` runs the real verify from a `git clone` of the fixture (a genuinely
  separate common dir) against a live shell holder at the override path — the
  shell-kind refusal names the OVERRIDE path and the clone's own common dir gets
  no lock; runner-kind at a zero budget displaces that holder naming the override
  path and releases it on exit; and the SAME runner-kind run WITHOUT the
  variable proceeds unaware of the holder, prints no warning and leaves it
  standing (the reopened-#2645 shape the override closes); plus the byte-exact
  unit resolution. `b15` is the missing-parent DEGRADE (non-zero from
  `_verify_lock_path`, the reason names the variable, `_acquire_verify_lock`
  proceeds unlocked, no lock in the common dir, the parent is never created).
  `b16` pins that UNSET and EMPTY both resolve the common-dir lock unchanged.
- **b17–b18** pin the refusal exit code (#4022) past the function: `b17` asserts
  the `_acquire_verify_lock` wrapper hands 73 back, and `b18` drives the real
  `verify --in-gate-image` (Docker-free: the fixture's `docker` is a no-op stub)
  against a live host holder and asserts exit 73 before any image work. Every
  refusal case (`b1`, `b3g`, `b5e`, `b5f`, `b6`, `b14`) asserts exactly 73,
  and `a13`/`a13b` assert a red tree exits exactly 1, so the two stay
  distinguishable by exit code alone.
- **p1–p12** pin the phase timing lines (#5818) against the real copied
  `scripts/test`, stdout and stderr captured apart: the full verify's order
  (lint per module < harnesses < test per module < patch-coverage < total),
  format, stderr-only output, no duplicate phase, exactly one total, last
  (p1); the plain loop (p2); a red test loop's module lines before the
  summary and the total after it (p3); a lint abort (p4) and a harness abort
  (p5) printed by the EXIT trap with exit 1 kept; the scoped loop over both
  modules and a skipped module's silence (p6, p6b); real elapsed time (p7);
  `--no-tests` (p8); standalone `scripts/test lint` with no total, failing
  and green (p9, p9b); a `set -u` abort on `/bin/bash` still exiting 1 for
  both `verify` and `lint` (p10); a closed stderr never aborting a print
  (p11); and the unarmed helpers printing nothing (p12).
- There is deliberately **no wall-clock UPPER bound anywhere**. The issue's
  "under 10 minutes" outcome is established by measurement recorded in the
  #3315 PR notes, not by a timing bound that would be a flake risk. p7 asserts
  only a lower bound (N >= 1 after the go stub's real 2s sleep), which a slow
  host can only satisfy more easily, so it cannot flake.

`scripts/test-verify-scope --fixture <dir>` builds the standard fixture and exits,
printing a manifest (`root=`, `script=`, `bin=`, `go_log=`, `lease_dir=`,
`modules=`, `packages=`). The runner's Go cross-boundary test uses it so the
shell/Go contract is pinned against ONE fixture definition rather than a
duplicated one.

## Container lease + generation-keyed orphan sweep ([#1792](https://github.com/kuhlman-labs/fishhawk/issues/1792) / [#3122](https://github.com/kuhlman-labs/fishhawk/issues/3122))

`scripts/test` disables the testcontainers ryuk reaper
(`TESTCONTAINERS_RYUK_DISABLED=true`) so the shared `fishhawk-test-postgres`
persists across the package processes that reuse it, and reaps it via an EXIT
trap that is lease-refcounted across concurrent invocations (#1792), except
when the last holder is a `single` (#6597). The migration tests in
`backend/internal/postgres/postgres_test.go` use private clones for clean tips
and named rewinds. Fixtures that need an empty database or dedicated server
still start anonymous Postgres containers on Docker. With ryuk disabled, the
original lease trap reaped only the named container. Leaked containers
accumulated across invocations until a loaded daemon failed a verify gate
category-A against packages the change never touched (the #3122 signature).

The root repair is Go-side (`postgres_test.go`'s `terminateStartFailure` on the
start-error path). Layered on top, `scripts/test` sweeps orphans keyed to the
LEASE GENERATION:

- **The generation boundary is the lease's own.** A generation OPENS when
  `$LEASE_DIR` first comes into existence (`_register_lease` sees it absent) and
  CLOSES on the successful `rmdir "$LEASE_DIR"` the last-holder reap already uses.
- **First holder writes the snapshot, later holders reuse it.** The first holder
  to arm records the testcontainers-labelled container set that PREDATES the
  generation into `$LEASE_DIR.snapshot`; a holder joining an already-open
  generation reuses it UNCHANGED. Per-INVOCATION keying was the bug this fixes: A
  arms and creates cA, B arms later and would snapshot cA as pre-existing, A exits
  ref-held sweeping nothing, B exits last-holder and spares cA — so cA leaks.
  Generation keying makes cA absent from the (empty) snapshot B reuses, so B
  sweeps it.
- **Decline to publish on a FAILED query, not just an absent daemon.**
  `_labelled_container_ids` distinguishes docker ABSENT (clean no-op, exit 0)
  from a docker PRESENT-but-failing query (daemon down / transient error), which
  PROPAGATES the non-zero exit rather than `|| true`-swallowing it. On that
  failure `_write_generation_snapshot` writes NO snapshot — it leaves any prior
  snapshot untouched and, when none exists, leaves the sweep to degrade to a
  no-op. Publishing an EMPTY snapshot on a transient failure would, after the
  daemon recovers, make the last holder treat every labelled container as
  generation-created and remove unrelated testcontainers workloads — the
  destructive expansion this guard exists to prevent.
- **Sibling path, NOT inside `$LEASE_DIR`.** The snapshot is `$LEASE_DIR.snapshot`
  (a sibling, exactly as `$LEASE_DIR.lock` is), because the last-holder proof is
  `rmdir` succeeding, and `rmdir` requires an EMPTY directory — a file inside
  `$LEASE_DIR` would make it fail and silently disable BOTH the shared-container
  reap and the sweep. It is written atomically (temp sibling then `mv`).
- **Last holder sweeps, INSIDE the lock.** A `scripts/test single` only deletes
  the snapshot (#6597, below). Otherwise the last-holder branch removes every
  labelled container ABSENT from the snapshot (created DURING the generation,
  including by an overlapping invocation that exited ref-held) and then deletes
  the snapshot — both held under the lease lock across `rmdir` → sweep → removal,
  so a concurrent invocation cannot arm between the `rmdir` and the removal, open
  a new generation, write a fresh snapshot, and have the outgoing holder delete it
  (the sweep would then be quietly dead for a whole generation).
- **Preflight warning.** When a holder OPENS a generation on a daemon already
  carrying more than `FISHHAWK_TEST_ORPHAN_WARN_AT` (default 4) labelled
  containers, `scripts/test` prints a one-line stderr WARNING naming the count and
  the removal command. Stderr is captured — the runner runs these commands with
  `CombinedOutput`, so the warning reaches the category-A `FailureReason` (#3122
  proposals 3/4) with no runner change.

### Anonymous volumes ([#3710](https://github.com/kuhlman-labs/fishhawk/issues/3710))

`postgres:16.16-alpine` declares `VOLUME /var/lib/postgresql/data`, so every
container `scripts/test` creates gets a fresh ANONYMOUS volume. `docker rm -f`
without `-v` leaves that volume behind, and with ryuk disabled nothing else
reaped it — one leaked volume per invocation, which reached ~1,150 volumes
(~98 GB) on a dogfood host.

- **All three container-removal sites pass `-v`**: the last-holder lease reap of
  `fishhawk-test-postgres`, the generation orphan sweep's per-id removal (the
  SIGKILL-before-`t.Cleanup` path, which is exactly where a leaked Postgres data
  volume came from), and the operator cleanup command the preflight warning
  PRINTS — a hand cleanup must not leak either.
- **`-v` is scoped to the removed container, and cannot reach a NAMED volume.**
  It removes only the anonymous volumes associated with the container being
  removed, so compose-managed state such as `fishhawk_fishhawk-postgres-data` is
  untouchable BY CONSTRUCTION rather than by a filter we maintain.
- **`scripts/test` NEVER executes `docker volume rm` or `docker volume prune`.**
  A generation-keyed dangling-volume SWEEP was considered and DESCOPED: a
  daemon-wide `dangling=true` query cannot establish ownership, so such a sweep
  could only ever delete an unrelated workload's anonymous volumes — and it buys
  nothing once `-v` lands, because every container we remove now takes its own
  anonymous volumes with it and testcontainers-go's `Terminate` already removes
  with `RemoveVolumes: true`. Volumes leave only via the `docker rm -f -v` of
  containers `scripts/test` already removes.
- **Report-only backlog warning.** At the same generation-open call site as the
  container preflight, `_preflight_volume_warn` counts dangling anonymous volumes
  (`_dangling_anonymous_volume_count`, a READ-ONLY
  `docker volume ls -q --filter dangling=true --filter label=com.docker.volume.anonymous`)
  and, when the count is strictly ABOVE `FISHHAWK_TEST_VOLUME_WARN_AT` (default
  100, dev-only like the other `FISHHAWK_TEST_*` knobs), prints a stderr warning
  naming the count and the operator command `docker volume prune -f`. It NEVER
  runs that command. Two SILENT outcomes, neither a bogus count: docker ABSENT
  (clean no-op) and a docker PRESENT-but-failing `volume ls` (the helper declines
  to publish, returning non-zero with no output, exactly as
  `_labelled_container_ids` does) — so a down daemon never produces a
  `0 dangling volumes` line.

**What this guarantees, precisely.** A container created at any point DURING the
lease generation is reaped by the last holder — including one created by an
overlapping invocation that exited ref-held and swept nothing, and one whose test
binary was SIGKILLed before its `t.Cleanup` ran. It does NOT reap a container that
predates the generation (spared by design, reported by the preflight instead), any
container when the last holder is a `scripts/test single` (#6597, below), one
created after the last holder's comparison, or anything when the sweep degrades.

**Residuals, stated not papered over.** (1) The preflight fires ONLY for the
invocation that OPENS a generation; one joining an already-open generation on a
littered daemon warns nothing. (2) Attribution is by the `org.testcontainers=true`
label — the only signal available with ryuk disabled — so a container created by
an UNRELATED testcontainers workload on the same daemon during the generation
would be swept; `FISHHAWK_TEST_NO_ORPHAN_SWEEP` is the documented opt-out for an
operator running such workloads concurrently. (3) The sweep degrades to a NO-OP
(never remove-everything) when the snapshot is missing/unreadable, docker is
absent, or the opt-out is set. `FISHHAWK_TEST_NO_ORPHAN_SWEEP` /
`FISHHAWK_TEST_ORPHAN_WARN_AT` are DEV-ONLY: the runner's gate env is a
default-deny allow-list, so neither reaches the in-loop gate. (4) The volume
backlog warning fires at the SAME generation-open call site, so it inherits
residual (1) verbatim — a holder joining an already-open generation on a littered
daemon warns nothing. (5) The warning's count requires a daemon that stamps the
`com.docker.volume.anonymous` label; on one that does not, the filtered query
returns an empty set and the warning is INERT — never wrong, and never a removal,
since nothing here removes a volume. The `-v` fix on the three removal sites is
unaffected by that degrade. `FISHHAWK_TEST_VOLUME_WARN_AT` is DEV-ONLY on the
same default-deny grounds, so in-loop the threshold is always 100.

Pinned by `scripts/test-container-lease` (sourcing `scripts/test` lib-only with a
fake `docker` on PATH serving an injectable labelled-container set, an injectable
`ps`-fails sentinel, and a per-`rm` lock-state probe): the interleaving case (the
per-invocation-snapshot counterfactual), pre-generation sparing + preflight
report, sibling-path placement + successful rmdir, the no-snapshot degrade, the
opt-out (with the candidate container added AFTER registration so it is absent
from the snapshot — the case would be vacuous otherwise), the decline-to-publish
transition (a failing `ps` at generation-open writes no snapshot and a recovered
daemon is not swept), the sweep-runs-INSIDE-the-lock ordering (the `docker rm`
fires with the lease lock still held — reddens if the sweep moves after
`_lease_unlock`), snapshot lifecycle (retained after ref-held, deleted after
last-holder), and a load-bearing branch-invariance count assertion over the
unchanged #1792 refcount branches. The #3710 volume cases ride the same harness:
a volume-removing reap asserting the SHIPPED argv is exactly `rm -f -v
fishhawk-test-postgres` and `rm -f -v <orphan>` (and NOT the bare `rm -f`
spelling), the pre-generation-sparing case additionally asserting the printed
operator hint carries `-v`, and four warning cases — fires above threshold with
the count and `docker volume prune -f`; silent exactly AT the threshold (pinning
`>` and not `>=`), silent strictly below it, and a non-numeric
`FISHHAWK_TEST_VOLUME_WARN_AT` falling back to the default 100 (proved in both
directions: 3 volumes stay silent, 101 warn); silent on a FAILING `volume ls`,
never a bogus zero count; and a guarded docker-ABSENT case (SKIPPED, never
counted as a pass, if a host docker still resolves on the reduced PATH). A
separate CALL-SITE case drives the real `_register_lease` generation-open path
rather than the helper directly, so deleting the `_preflight_volume_warn` call
reddens it and only it — the direct-invocation cases structurally cannot observe
the wiring. The report-only invariant is machine-enforced: the fake `docker`
routes any `volume rm` / `volume prune` argv to a log and exits 0 (never errors),
and `pass()` itself refuses to record a pass while that log is non-empty, so a
future volume-removal path reddens EVERY case at once. The stub's `volume ls`
branch also validates its filters, failing the query unless BOTH `dangling=true`
and `label=com.docker.volume.anonymous` are present — dropping either filter from
the helper reddens the warning cases. That harness is now run in-loop by
`scripts/test verify` via `_verify_gate_harnesses`, adding well under a second (it
needs no Docker).

### The shared container (`pgtest`, #1174, was #972)

Backend tests share ONE testcontainers Postgres. The residual #972
start-contention flake (~GOMAXPROCS Postgres containers started at once →
"context deadline exceeded after 9 retries") is eliminated at the source by
`backend/internal/pgtest`: a single reused container named
`fishhawk-test-postgres` (testcontainers `WithReuse`+`WithName`, attach-retry on
the first-start name conflict AND on a stale reuse reference — docker `No such
container` — re-creating a daemon-evicted container, #1402) shared across every
package process, with each test handed its OWN ephemeral `CREATE DATABASE ...
TEMPLATE` clone for isolation (cross-process-idempotent template bootstrap,
advisory-locked, tolerating SQLSTATE 42P04). The template is named
`fishhawk_tmpl_<12-hex sha256 of the embedded migration set>` (#3848), so two
trees carrying different migrations (two worktrees, or main against a feature
branch) each bootstrap and clone their OWN template on the one container instead
of the first bootstrapper's set winning (`no migration found for version N` for
the older tree); distinct templates accumulate only until the container is
removed. Consumers call `pgtest.NewPool(t)`
/ `pgtest.NewURL(t)` — do NOT hand-roll a per-package `tcpostgres.Run`. The
Go-side hazards and their classifiers are documented in the `pgtest.go` package
comment.

A per-test pool open failure (`connect per-test pool: ...`) keeps its original
error as the unchanged prefix and appends one bounded, credential-free
`pgtest diagnostics:` suffix (no DSN, user, password, database name, host:port
or query text). `shape=acquire-wait` means a NEW connection was not built inside
`postgres.Connect`'s fixed 5 s ping window; the per-test and base probe outcomes
(`stalled-at-lookup`, `stalled-at-dial`, `stalled-awaiting-server`,
`stalled-in-startup`, `stalled-at-ping`) say which phase stalled, and `server{}`
carries slot, wait-event and checkpoint counts. The contract is in the
`pgtest.go` package comment (#5116).

In `backend/internal/postgres/postgres_test.go`, each test that needs a clean
tip can start with a private `pgtest.NewURL(t)` clone. A named `downThrough`
rewind can also prepare a historical boundary when installation itself is
not under test. That setup depends on every later down migration.
Fresh installs, genuine prefix upgrades and dedicated server probes retain
raw fixtures. On a provisioned server these use fresh databases. On host
Docker they start anonymous containers. Their `t.Cleanup` terminates each
container even on the start-error path, since testcontainers-go can return
a running container alongside a start error and ryuk is disabled (#3122).

Raw migration fixtures bound concurrent Docker startup and mapped-port inspection
with a package-local admission limit (#5428). The slot is released once the
fixture URL is resolved, before migration assertions run. Each raw Docker
fixture retains its container and cleanup. Admission and startup have separate
budgets, so a queued fixture keeps its full startup window. Their base budgets
and the readiness limit live in `postgres_test.go` and use `timescale.D`.
Admission cancellation/deadline is reported as `raw postgres startup admission`,
distinct from a Docker start, connection-string lookup or SQL failure. A slow
successful admission logs its wait and the limit. This bounds one test binary's
startup pressure; it is not a daemon-wide quota or proof that Docker cannot stall.

`raw_start_test.go` drives the shipped starter with a fake Docker constructor and
virtual-time synchronization: it bounds starts through port inspection, retains
distinct fixtures, releases slots before cleanup and on errors/panic/Goexit, and
checks that queueing cannot consume the startup budget. On the provisioned
server, raw fixtures use fresh databases without entering Docker admission.

With the N-container start storm gone, `scripts/test` (default and `coverage`)
restored `go test -p "${FISHHAWK_TEST_P:-4}"` (the 2→4 bump was gated on a -p 4
run proving a single shared container via `docker ps`); lower it on a
constrained daemon with `FISHHAWK_TEST_P=2`; `scripts/test single` is unbounded.
Inside a CPU-bounded gate container (`FISHHAWK_GATE_CPUS`, #5663) the runner
pins `FISHHAWK_TEST_P` and `GOMAXPROCS` from the bound, never above this default
(`gateiso.DefaultTestParallelism` mirrors the 4, so change both together).
With the module lanes on (#5819) the full loops run backend at that `-p`
beside one `-p 1` lane of the other modules, so the peak is TEST_P + 1 test
binaries (TEST_P + 2 while the runner's halves run side by side, #6573), and `directory`'s tests start their own Postgres container on host
paths, beside this one (§ "Module lanes (#5819)"). Every loop also passes an explicit `-timeout "${FISHHAWK_TEST_TIMEOUT:-20m}"`
(see "One test loop, not two" above, #3475).

`scripts/test` exports `TESTCONTAINERS_RYUK_DISABLED=true` so the named
container PERSISTS across the package processes that reuse it (the ryuk reaper
is itself a shared single-point-of-failure container that times out under daemon
load, cascading one flake into a whole-suite red). Because nothing else reaps
it, `scripts/test` removes it via an `EXIT` trap (`docker rm -f -v
fishhawk-test-postgres`, guarded to no-op when Docker is absent) after the
module loop; `pgtest` deliberately does NOT Terminate it. The `-v` and volume
rules are in "Anonymous volumes" above.

A direct `go test` leaves ryuk on, and ryuk removes the containers of its run
about 10 seconds after the run ends. `pgtest` then starts a container of its own
instead of the shared one (#6597). That is one Postgres container per package
that uses `pgtest`. `-p 1` starts them one after the other, but ryuk may keep
them all until the whole `go test` has ended. For more than a few packages use
`scripts/test`.

### Lease refcount and the atomic lock (#1792)

That EXIT trap is lease-refcounted across CONCURRENT `scripts/test` invocations.
The reuse design supports concurrent PROCESSES within one invocation but not
concurrent INVOCATIONS: a first invocation's trap would `docker rm` the shared
container out from under a second invocation whose `go test` loop still held
live connections (the #1587/#1589 spurious verify failure). So each
container-using invocation (`cmd_test`/`cmd_coverage`, and thus `cmd_verify`,
and since #6597 `cmd_single`)
registers a per-invocation lease file (named by its PID) in a shared lease dir
(`${FISHHAWK_TEST_LEASE_DIR:-${TMPDIR:-/tmp}/fishhawk-test-postgres.leases}`)
under an atomic symlink lock, and the trap removes only its OWN lease and
`docker rm`s the container only when no leases remain (an empty-dir `rmdir`
succeeds → last holder). Stale leases from a SIGKILL'd invocation are pruned by
an ESRCH-only PID liveness check (`_pid_alive`, #4858; see "Liveness contract:
ESRCH-only" under `scripts/dev`) so a crashed run never permanently pins the
container. A lease whose pid reads EPERM is kept and named on stderr. A single-invocation `scripts/test verify` is unaffected — the lease
logic reduces to prior behavior when only one lease exists.

`scripts/test single` takes its lease before `go test` and releases it in the
same `EXIT` trap, so it ends with `go test`'s exit status. As the last holder it
closes the generation but removes NO container and sweeps no orphans
(`LEASE_KEEP_CONTAINER`): a `single` from a checkout older than #6597, or a
direct `go test`, takes no lease and could still be using the database. The
container then stays for the next run, until another subcommand ends as the last
holder and removes it; orphans of a generation that a `single` closes count as
pre-existing in the next one. When Docker is present but no lease could be
recorded, `single` warns on stderr and runs unprotected. A SIGTERM to the wrapper
alone releases the lease at once, while its `go test` child may still run.

The lock (`_lease_lock`) is an atomically-created SYMLINK whose target IS the
holder's owner PID (`ln -s "$$"` is one `symlink(2)` syscall that fails `EEXIST`
if the path is taken, with a `readlink`-equals-`$$` re-check rejecting a stray
link landed inside a leftover dir lock), so it carries its owner from the
instant it exists and gets the SAME stale-owner recovery the leases do: the spin
loop reads the owner via `readlink` and breaks a lock whose owner PID is dead
(`_pid_alive` reads ESRCH → `rm`, retry) so a killed holder can't wedge later
invocations. An owner that reads EPERM is never broken: the bounded cap
exhausts, the caller fails safe, and the refusal names the lock file. Because acquisition is atomic there is NO window in which the lock
exists yet is unowned, so a live holder's lock can never be observed as
ownerless and broken out from under it — this eliminates BY CONSTRUCTION both
the earlier `mkdir`-then-stamp lock's ownerless-forever wedge (a holder
SIGKILL'd between `mkdir` and stamping its PID) AND its live-but-delayed
acquisition race (a live holder paused before stamping whose "ownerless" lock a
concurrent breaker could remove and then double-enter the critical section,
#1792 fixup), which a grace-window heuristic could only trade off, never
resolve.

If the retry cap is exhausted with a LIVE owner still stuck, the reap fails SAFE
— it skips `docker rm` and leaves the container for the next invocation's
attach-reuse rather than removing it under an uncertain lease state; and a
REGISTER that can't acquire the lock records NO lease and returns non-zero so
`_arm_container_lease` does NOT arm the reap — an invocation holding no lease
can never `docker rm` the container out from under a peer whose lease it never
got the lock to see.

`scripts/test` is sourceable lib-only via `FISHHAWK_TEST_LIB_ONLY=1` (dispatch
suppressed); the standalone `scripts/test-container-lease` sources it that way
with a fake `docker` stub and injectable lease tokens to lock the refcount
contract (ref-held → no rm, last-holder → one rm, stale-lease pruned,
stale-lock-broken dead-owner, live-delayed-acquire → a live holder's atomic lock
never broken, live-stuck-lock fail-safe, register-timeout → no lease + reap
unarmed; plus the #3122 generation-sweep cases above). Cases s1–s8 run the real
`single` subcommand with a stub `go`: a peer that ends, failure, SIGTERM, a
killed run's stale lease, two at once, the usage refusal, no docker and a stuck lease lock.

## `scripts/dev` lifecycle: `up` / `reload` / `post-merge` / `sweep` / `gocache`

Long-form contract and rebuild/activation tables for `scripts/dev`.
All of this is pinned by `scripts/test-dev`, which
`scripts/test verify` runs via `_verify_gate_harnesses` since #2455 (skipped
in-loop when zsh is absent from PATH), so a `scripts/dev` regression fails
in-loop rather than only when a human runs the harness.

### Liveness contract: ESRCH-only ([#4858](https://github.com/kuhlman-labs/fishhawk/issues/4858))

Every liveness read of a pid the reading shell did NOT spawn — the container
lease and its lock and the verify lock in `scripts/test`, and in `scripts/dev`
`cmd_up` (via `_dev_pid_running`), the `_relay_up` re-entrancy guard, the host
dispatcher's `_host_dispatch_running` and its own-spawn readiness poll, every
stop path (`_tls_down`, `_relay_down`, `_host_dispatch_quiesce`, `cmd_down`,
`_down_port_fallback`, `cmd_k8s_down` via `_k8s_pf_down`,
`_preview_kill_tracked`) and `_preview_lock_owner` — goes through `_pid_alive`. Only ESRCH (`No such
process`) reads dead. EPERM reads LIVE, the fail-safe direction: a
signal-confined implement or fix-up agent shell (#4858) gets EPERM for every pid
outside its sandbox, so a bare `kill -0 <pid> 2>/dev/null` there would read
every live peer as dead. The remaining bare `kill -0` calls are own-child polls
(`_await_healthz`, `_await_tls_healthz`, `_relay_up`'s just-spawned relay,
`_await_preview_healthz`); `scripts/test-dev` ratchets that list.

Consequences:

- A dead pid returns ESRCH and still self-heals: stale leases are pruned, a
  dead-owner lock is broken, and a dead pid file is removed.
- A pid file, lease or lock whose pid was REUSED by another user's process now
  reads live and no longer self-heals. The lease lock's bounded cap fails safe
  with its existing refusal, a verify-lock refusal exits 73, `scripts/dev up`
  refuses to start (exit 1) rather than printing a bare `already running`, and a
  `scripts/dev` stop path prints `error: <label> pid N is still running and could
  not be signalled; pid file kept`, keeps the pid file and returns 1. Each of
  these adds `pid N is alive but not signalable by you (another user's process,
  a reused pid, or a confined shell); if it is stale, remove <file>`. Manual
  recovery: confirm with `ps -p N -o user=,comm=` that the pid is not yours, then
  remove the named file.
- `cmd_down` and `cmd_k8s_down` run under `set -euo pipefail`; every signal they
  send is errexit-safe, so an unsignalable pid reaches the guard, the stray
  pid-file sweep and the port fallback still run (the helm uninstall too, for
  k8s), and the command exits 1 at the end.

**Boundary, stated.** Signal confinement protects PROCESSES, not files. A
confined agent can still write, replace or delete any pid, lease or lock file
its file permissions allow; `_pid_alive` only stops it from misreading a live
process as dead.

**`REPO_ROOT` exposure.** `scripts/dev` resolves `REPO_ROOT="${0:A:h:h}"` from
its OWN path. Run from a lineage worktree
(`<shared checkout>/.git/fishhawk-worktrees/run-<id>`) it acts on that
worktree's gitignored `.fishhawk/*.pid`, which is absent or the agent's own. The
signal-only profile has no file rules, though, and the shared checkout is the
worktree's ancestor, so a confined agent that runs `<shared
checkout>/scripts/dev ...` by absolute path (or after a `cd`) acts on the LIVE
stack's `.fishhawk/dev.pid`, `tls-proxy.pid`, `webhook-relay.pid` and
`host-dispatch.pid`.
`scripts/dev` has no run-agent refusal of its own; only the skills call
`scripts/is-run-agent`. Before confinement such a `down` would have killed the
live stack. Under confinement with a bare `kill -0`, `up` would have deleted
the live `dev.pid` and started a duplicate fishhawkd, and every `down` would
have reported "stopped" and deleted pid files of processes still running. With
`_pid_alive`, the kill is refused, the pid file is kept and the command exits 1.

### Rebuild matrix and activation

| If PR touches | Rebuild |
|---|---|
| `backend/cmd/fishhawkd/` or `backend/internal/{server,prompt,plan,spec,runner,webhook,notifier,github,storage,db,...}` | `fishhawkd` |
| `backend/cmd/fishhawk-mcp/` | `fishhawk-mcp` |
| `backend/internal/mcpserver/` (extracted MCP tool library, E66.7 / #2408) | `fishhawk-mcp`, `fishhawkd` |
| `backend/cmd/fishhawk-mcp-shim/` | `fishhawk-mcp-shim` |
| `runner/cmd/fishhawk-runner/` or `runner/internal/...` | `fishhawk-runner` |
| `cli/cmd/fishhawk/` or `cli/internal/...` | `fishhawk` CLI |
| `backend/internal/plan/` or `backend/internal/spec/` (shared libs) | `fishhawkd`, `fishhawk-mcp`, `fishhawk-runner`, `fishhawk` (NOT the shim — it carries its own trigger glob, so it rebuilds rarely) |

**Only a `README.md` basename is carved out of the matrix (#2403).** A README-only diff rebuilds nothing beyond the `fishhawkd` baseline and fires no MCP banner. Every other doc-shaped file (a `CHANGELOG.md`, a nested `docs/*.md`) and every embedded asset still triggers, deliberately: the predicate `_path_affects_build` is a deny-list that fails toward over-notifying. Long-form: `scripts/README.md` § "Rebuild detection and the `README.md` carve-out".

**Rebuilt-on-disk is not the same as live.** What it takes for a rebuilt binary to actually take effect differs per binary:

| Binary | Activation after a rebuild |
|---|---|
| `fishhawkd` | rebuilt **and restarted** by `scripts/dev up`/`reload` |
| `fishhawk-runner` | picked up automatically — spawned fresh from `bin/` on each `fishhawk_run_stage` |
| `fishhawk-mcp` | **auto-swapped** by the registered [`fishhawk-mcp-shim`](../backend/cmd/fishhawk-mcp-shim/README.md) (ADR-060 / #1922) — the shim SHOULD hot-swap the rebuilt child, and `up`/`reload` print a one-line auto-swap note saying so. **That is an expectation, not an observation** (#2831): `scripts/dev` cannot probe the harness-owned shim, so CONFIRM with a version-returning tool call reflecting the new GitSHA. If it still reports the old SHA the swap did not happen — run `bin/fishhawk-mcp-shim --status` for the recorded reason (`deferred_in_flight` names the request holding it off; `deferred_no_initialize_recorded` means the session cannot be replayed at all), then `/mcp`. A manual `/mcp` reconnect is also the fallback when the shim is **not** registered (the Claude Code harness owns the MCP server process, so `scripts/dev` cannot restart it). The shim does NOT cover the `fishhawk-mcp host-dispatch` process: `scripts/dev` owns it, and the `up` at the end of every `reload` restarts it on the rebuilt binary (see "Host dispatcher" below) |
| `fishhawk-mcp-shim` | rebuilt on disk but a **shim-binary** change needs a manual `/mcp` reconnect — the shim swaps its *child*, not itself, so the harness-owned shim process stays on the old code until you reconnect |

### The local `serve` flags

`up` and `reload` start fishhawkd with `serve --enable-child-completion-sweeper`
(#1238: the fan-in backstop is off by default in fishhawkd). They also pass
`--enable-ops-monitor --ops-monitor-dispatch-hold`, which turn on the
host- and process-health ticker (E85.1 / #4142) and its interim dispatch hold
under critical memory pressure (E85.11 / #4330).

- **Audit-only.** The ops monitor runs with no notify issue, because this
  repository is public and a notification comment names pids and run ids.
  A failing probe is an `ops_probe_failed` row on `GET /v0/audit` (a token
  needs `read:audit`); see
  `docs/OPERATING_MODEL.md` § 3 for the condition-to-action table.
- **Opting out.** `FISHHAWK_DEV_OPS_MONITOR=0` drops both ops-monitor flags.
- **Dry check.** `bin/fishhawkd ops-probe` is the same sweep, run once, and it
  writes nothing.
- **Pins.** `scripts/test-dev` pins both flags, and pins the absence of a
  notify issue.

They also pass `--enable-scheduler --scheduler-repos kuhlman-labs/fishhawk
--scheduler-runner-kind local`, which turn on the workflow scheduler
(E79.1 / #3725). It starts one run per due cron window for each workflow that
declares a `schedule` in `.fishhawk/workflows.yaml`. Today that is
`upkeep_scan`, the weekly upkeep and dependency-advisory scan (E80.2 / #3750),
on Mondays at 09:00 UTC, and `backlog_grooming` on the grooming anchor #3112,
on Tuesdays at 09:00 UTC.

- **Default branch only.** The scheduler reads the spec at the default branch
  through the GitHub App, so a schedule on a feature branch never fires.
- **Parks, never dispatches.** With runner kind `local`, a scheduled run parks
  at `awaiting_host_dispatch` until a host dispatches it. A firing therefore
  holds no host-dispatch slot and spends nothing until someone dispatches it.
  An `upkeep_scan` or `backlog_grooming` run then stops at its approval gate,
  and nothing is filed or mutated until a human approves it.
- **First tick.** The first tick after the scheduler is enabled starts one run
  for the most recent window. Missed windows are never backfilled.
- **Repositories.** `FISHHAWKD_SCHEDULER_REPOS` in `.env` replaces the default
  repository list.
- **Opting out.** `FISHHAWK_DEV_SCHEDULER=0` drops all three scheduler flags.
- **Inspect.** `GET /v0/schedules?repo=kuhlman-labs/fishhawk` reports each
  schedule's window, next due time and last outcome.
- **Pins.** `scripts/test-dev` pins the three flags and pins that they reach
  the `serve` argv.

They also serve the Web UI on fishhawkd's own port, at
`http://localhost:8080/` (#6531). Before the spawn, `_wire_web_ui` builds
`frontend/` and exports `FISHHAWKD_WEB_DIR`.

- **Skips.** Nothing is built when `frontend/` is clean and unchanged since the
  last build.
- **Never fatal.** A failed or missing build prints a warning and the backend
  starts anyway, with the previous build if there is one.
- **Overrides.** `FISHHAWKD_WEB_DIR` in `.env` serves another build.
  `FISHHAWK_DEV_WEB_UI=0` turns the step off.
- **Links.** Set `FISHHAWKD_EXTERNAL_URL=http://localhost:8080` in `.env`, so
  links from GitHub open this UI. An older `.env` may name port 5173.
- **Pins.** `scripts/test-dev` WU1-WU6.

They also pass `--auto-start-runner-kind local` (#4525), so `fishhawk.yml`
fires only on an explicit operator dispatch (Captain decision 2026-10-16).

- **Webhook intake parks.** A labeled issue or a `/fishhawk run` comment
  relayed to the local stack mints a `local` run and fires no
  `workflow_dispatch`. Its first stage parks at `awaiting_host_dispatch`
  until a host dispatches it with `fishhawk_run_stage`, which also binds the
  run's `working_dir`.
- **Campaign driver.** The driver, which the local stack enables (see
  `--enable-campaign-driver` below), auto-starts `local` item runs bound to
  the campaign's `working_dir`. A campaign with no binding
  is refused (`campaign_auto_start_refused`), and its status read reports the
  remedy. A campaign's recorded `runner_kind` wins over the flag.
- **Takes effect at reload.** The flag applies from the next `scripts/dev up`
  or reload; runs already minted keep their kind.
- **Opting out.** `FISHHAWK_DEV_AUTO_START_LOCAL=0` drops the flag, which
  restores fishhawkd's default (`github_actions`, `workflow_dispatch` on
  webhook intake).
- **Pins.** `scripts/test-dev` pins the flag, the opt-out and that the flag
  reaches the `serve` argv.

They also pass `--enable-merge-outcome-observer`, which turns on the
merge-outcome CI observer (E82.2 / #3779, ADR-085). It fixes each merged run's
merge-commit CI conclusion once, at `merged_at` + 6h, as one
`run_merge_ci_observed` audit row (`green`, `red` or `missing`).

- **Reads only.** Each 10-minute tick reads four audit categories from the
  database, then makes at most 20 forge evaluations: one `GetPullRequest` and
  1-5 check-run pages per mature merged run, through the GitHub App. It writes
  nothing to the forge, and the row is an internal fact record, not an
  issue-comment surface.
- **Backfill.** The first enabled tick starts backfilling up to 14 days of
  merged runs, 20 per tick.
- **Needs the GitHub App.** Without an app id fishhawkd logs a warning and
  starts no ticker.
- **Opting out.** `FISHHAWK_DEV_MERGE_OUTCOME_OBSERVER=0` drops the flag.
- **Contract.** `backend/internal/mergeoutcome/README.md`.
- **Pins.** `scripts/test-dev` pins the flag, the opt-out and that it reaches
  the `serve` argv.

They also pass `--enable-campaign-driver` (E88.3 / #4527), which turns on the
campaign driver (E25.5 / #1444). Each tick (60 s by default) advances every
`running` campaign and starts the items whose dependencies have succeeded, up
to the campaign's parallel budget.

- **Local, marked item runs.** Under `--auto-start-runner-kind local` above,
  each started item is a `local` run bound to the campaign's `working_dir`.
  The driver stamps every run it starts with the ADR-104 `auto_dispatch`
  mark. The run's first stage parks at `awaiting_host_dispatch` until the host
  dispatcher spawns it (see "Host dispatcher" below). Without a dispatcher
  (`FISHHAWK_DEV_HOST_DISPATCH_TOKEN` unset, or `FISHHAWK_DEV_HOST_DISPATCH=0`),
  the run stays parked until an operator dispatches it.
- **Gates stay with the operator.** The driver acts at a gate only under the
  run's `operator_agent` delegation and a configured merge client, and the
  dispatcher never acts at one. Contract:
  `backend/internal/campaigndriver/README.md`.
- **Hand-driven campaigns.** The driver starts eligible items of EVERY
  `running` campaign, and since #5266 a campaign created under the dev driver
  opens `running` at `fishhawk_start_campaign`, so its eligible items are
  auto-started on the next tick with no hand-started first item. An operator
  who drives a campaign by hand with `fishhawk_start_campaign_item_run` should
  set `FISHHAWK_DEV_CAMPAIGN_DRIVER=0` BEFORE `fishhawk_start_campaign` (and
  reload), so the driver does not start the items they meant to start
  themselves. A hand start that races the driver anyway cannot double-mint:
  both starters claim the item before minting, and the loser mints nothing
  and gets 409 `item_not_eligible` with `start_in_progress`.
- **Takes effect at reload.** The flag applies from the next `scripts/dev up`
  or reload.
- **Opting out.** `FISHHAWK_DEV_CAMPAIGN_DRIVER=0` drops the flag; fishhawkd's
  own default is off.
- **Pins.** `scripts/test-dev` HD-f1 pins the flag, the opt-out and that the
  flag reaches the `serve` argv.

They also pass `--enable-stall-watch` (#5497), which turns on the page-only
stall watch. It pages when a failed stage, or a dispatchable decomposition
child, has seen no operator or driver act for 30 minutes, and it never
retries, revives or dispatches.

- **Opting out.** `FISHHAWK_DEV_STALL_WATCH=0` drops the flag; fishhawkd's own
  default is off. It takes effect at the next `up` or reload.
- **Contract.** `backend/internal/stallwatch/README.md`.
- **Pins.** `scripts/test-dev` SW-f1 pins the flag, the opt-out and that the
  flag reaches the `serve` argv.

### `post-merge` and `reload`

`scripts/dev post-merge [<issue>] [--expect <commit>] [--start-deps] [--force]`
is the one-step full per-PR post-merge walk: it `git pull --ff-only origin main` (a diverged local main
fails loud rather than landing a merge commit), prunes the merged local branch
via `scripts/cleanup-merged` (reused, not reimplemented — it deletes only
ancestors of `origin/main`, never `main`), trims the host Go build cache when its
sampled size is past the threshold (guarded and non-fatal, #3901 — see "Go
build-cache bound" below), refreshes an existing `frontend/` or `site/` install
whose lockfile the pull changed (bounded and non-fatal, #5224 — see "Dependency
refresh" below), optionally confirms a given issue is
`CLOSED` via `gh issue view` (warn-only, non-fatal), then runs `reload` LAST so
reload's `/healthz` readiness gate (#628 — non-zero exit + log tail on failure)
and MCP-reconnect verdict are inherited and the verdict is the command's final
line. Since E68.7 / #2897 it REFUSES at its top — after only the host
dispatcher quiesce (E88.3 / #4527), before the git walk — while any
`fishhawk-runner` process is live, and since E83.30 / #3974 also while
fishhawkd reports a restart blocker (an undispatched decomposition child, which
its `git pull` would strand, or a review round a restart would lose — one the
next boot would not re-dispatch, #4077), or answers that check with an undecided
HTTP 503 (ADR-140 D7, #5047); `--force` overrides both guards (see "Live-run guard
for reload / post-merge" and "Restart-blocker guard for reload / post-merge" below).

#### An expected commit: `--expect` (#6683)

Without it, `post-merge` takes whatever `origin/main` is when it pulls. With
`--expect <commit>` (all 40 digits) it installs the commit that was checked, or
stops:

1. Before the dispatcher is paused, it checks the checkout and compares. It exits
   1 and names the reason if it is run outside the checkout it builds, if that has
   local changes (untracked files too, ignored ones not), if the fetch fails, if
   `origin/main` is another commit, or if local `main` cannot be fast-forwarded.
   At most the fetch has happened.
2. After the guards it runs `git merge --ff-only <commit>` instead of the pull.
   There is no second fetch, so a merge that lands in between does not get in.
3. The re-executed copy gets the same arguments and checks `HEAD` again before it
   goes on. `cleanup-merged` runs with `--no-fetch`.
4. `reload` checks the branch, `HEAD` and local changes once more right before the
   teardown. A refusal after the quiesce restarts the dispatcher.

git cannot lock the checkout: a change by another session during the build itself
is not seen.

`--expect` is not passed on to `reload`. `post-merge` refuses an argument it does
not know with exit 2, because an ignored typing error in `--expect` would leave
the walk unprotected. Pins: `scripts/test-dev` PM-X1–PM-X12.

#### Re-exec of a pulled `scripts/dev` (#5224)

`git pull` replaces `scripts/dev` with a new file, but the running zsh keeps
executing the text it already loaded. So when the pull changes `scripts/dev`'s
blob (`git rev-parse HEAD:scripts/dev` before and after), `post-merge` execs the
pulled copy with its ORIGINAL arguments (`post-merge <issue> --force
--start-deps` and so on) and the rest of the walk runs the new code. The pure
decision is `_post_merge_reexec_decide`; the exec itself is the `_post_merge_exec`
seam. **Kill switch:** `FISHHAWK_DEV_POST_MERGE_REEXEC=0` keeps the loaded copy and
prints one line. A pulled `scripts/dev` that is not executable prints a warning
and the walk continues in-process, as before. **Residual:** a pulled copy that is
executable but fails to start (the exec fails, or the script aborts at top level
before `cmd_post_merge` adopts the hand-off) restores nothing, and the walk exits
with the host dispatcher still stopped. So when the old process stopped the
dispatcher, it prints one line before the exec naming the remedy, `run
'scripts/dev reload'`.

The hand-off is three exported variables, which `_post_merge_adopt_handoff`
validates at the top of the new process, before the quiesce, and then UNSETS, so
fishhawkd and other children never inherit them:

| Variable | Carries | Honoured when |
|---|---|---|
| `FISHHAWK_DEV_POST_MERGE_REEXEC_PID` | the pid that exec'd | it equals the new process's own `$sysparams[pid]` (exec keeps the pid; `$$` is the top-level pid inside `$( )`). Any other value prints `post-merge: ignoring a re-exec hand-off this process did not receive` and nothing is honoured |
| `FISHHAWK_DEV_POST_MERGE_BASE` | the pre-pull sha | it is a full 40- or 64-hex sha AND `git cat-file -e "<sha>^{commit}"` resolves it; otherwise one warning line, and the walk degrades (the MCP banner falls back to the reflog, the dependency refresh checks its stamps only) |
| `FISHHAWK_DEV_POST_MERGE_HD_RESTORE` | the old process's "stopped the host dispatcher" flag | exactly `1`. The old process already removed the dispatcher's pid file, so the new quiesce is a no-op; this carry is what lets a guard refusal AFTER the exec still restart the dispatcher. The old process never restores before the hand-off |

An honoured marker skips ONLY `git checkout main` and `git pull`, printing
`post-merge: re-executed after the pull; not repeating checkout and pull`. A
repeated `git checkout main` writes a `checkout: moving from main to main` reflog
entry, which makes `HEAD@{1}==HEAD` and blanks the merge-aware diff. Instead,
`cmd_up` reads its banner inputs through `_merge_diff_inputs`, whose base
(`_merge_diff_base`) is the validated carried sha, or the literal `HEAD@{1}` when
none was carried, so a standalone `up` or `reload` diffs exactly as before. The
marker never skips a guard: the quiesce, the live-run scan and the
restart-blocker check all run again in the new process, and a re-executed walk
never execs a second time.

#### Dependency refresh (#5224)

After the Go build-cache step, `_frontend_deps_refresh <base>` refreshes an
EXISTING `frontend/` or `site/` install (a directory without `node_modules` is
skipped). A directory is refreshed when `git -C "$REPO_ROOT" diff --name-only
<base> HEAD -- <dir>/pnpm-lock.yaml` names its lockfile, or when
`<dir>/node_modules/.fishhawk-deps-stamp` exists and the lockfile is newer than
it, which covers a walk retried after an abort past the pull. `<base>` is the
in-process pre-pull sha, or the carried base on a re-exec; an empty base prints
one line and checks the stamps only.

Both directories run `pnpm install --frozen-lockfile --ignore-scripts`:
**post-merge never executes dependency build or lifecycle scripts**. After a
`site/` refresh it prints one remedy line: the allowlisted builds
(`onlyBuiltDependencies`: esbuild, sharp) were skipped, so run
`(cd site && pnpm install --frozen-lockfile)` by hand if a site build needs them.
Each install is bounded by `_FRONTEND_DEPS_INSTALL_TIMEOUT` (300 s, file scope)
through `_run_bounded_capture`, the registration probe's bounded exec, so a hung
network install cannot hold the host dispatcher quiesced. Success writes the
stamp. A missing `pnpm`, a failed install (the last output lines are printed) or
a timeout prints the remedy, writes no stamp and returns 0, so the walk always
reaches reload. Residual: a checkout that `post-merge` has never refreshed has no
stamp, so a retry after an abort past the pull, which has no range, skips the
refresh; run the remedy by hand.

Tests: `scripts/test-dev` rows PM-RX0–PM-RX8 (the decision table and the
sourced-library walk with a stubbed git and exec seam, including a spoofed
marker in two sub-runs and three junk bases), PM-E2E1–PM-E2E3 (a REAL exec into a
fixture clone whose pulled `scripts/dev` wraps a byte copy of production; a fake
`gh` on PATH, no network) and FD1–FD9, FD-T and FD-S (a fake `pnpm` that logs
its cwd and argv, a hung install past a 1 s bound, and a call from a
subdirectory). The section header records each counterfactual run.

`scripts/dev reload` (down-then-up) is the stack-only primitive `post-merge`
composes: plain `scripts/dev up` no-ops when fishhawkd is already running and so
never rebuilds. **`reload` always rebuilds all five binaries (it forces
`--all`)** — after a merge `HEAD == origin/main`, so the `origin/main...HEAD`
diff is empty and the rebuild matrix would match nothing, silently skipping
runner/CLI/mcp/shim. Forcing `--all` closes that gap. `reload` also REFUSES
while a runner is live (E68.7 / #2897) or fishhawkd reports a reload-relevant
restart blocker (E83.30 / #3974; since #4077 an undispatched decomposition child
alone does not refuse a reload, which pulls nothing) or answers that check with
an undecided HTTP 503 (ADR-140 D7, #5047). `reload --when-quiet`
(#4077) waits, bounded, until nothing is live instead of refusing. `reload`
STRIPS its own `--force` / `--when-quiet` from the argv it forwards to
`cmd_up`.

Both commands stop the host dispatcher (E88.3 / #4527) BEFORE their live-run
scan: pause, drain, stopped (ADR-104 Q5). A runner its last tick spawned is
therefore caught by the scan instead of racing the teardown. A guard refusal
restarts the dispatcher the command stopped, and the `up` at the end of every
reload restarts it on the rebuilt `fishhawk-mcp`. See "Host dispatcher" below.

### The environment of fishhawkd, the TLS proxy and the relay (#6682)

These processes outlive the shell that starts them. Started from an agent
session or a CI job, they used to inherit its variables, and so did everything
that fishhawkd starts. They now get an allowlist. `scripts/dev` itself, `go
build` and docker keep the shell's full environment, and the host dispatcher has
its own list (below).

fishhawkd, and `fishhawkd migrate up` before it, get:

| Source | What |
|---|---|
| `.env` | every name it assigns, whatever it is called. `.env` goes before the shell, as before. A line such as `: ${X:=1}` that keeps the shell's `X` does not assign it |
| `scripts/dev` | what it sets for the server: start nonce, web directory, trace store, host capacity and group limits |
| Shell, by name | `_CHILD_ENV_BASICS` (paths, locale, proxies, CA files), `_CHILD_ENV_SERVER` (what the review adapters, `go`, docker and MCP-route runners need), `_CHILD_ENV_POSTGRES` (what a database address leaves open), the dispatcher's `_HD_ENV_PASSTHROUGH` (fishhawkd's MCP route can start runners), the trace-store names, and the names in `FISHHAWKD_REVIEWER_ENV_PASSTHROUGH` |
| Shell, by family | `FISHHAWKD_*`, `OTEL_*`, `FISHHAWK_AGENT_ENV_*`, `FISHHAWK_ACCEPTANCE_ENV_*`, `FISHHAWK_ACCEPTANCE_PROVISIONER_*` |

Two names never reach it, even from `.env`: `FISHHAWK_HUMAN_TOKEN` and
`FISHHAWK_DEV_HOST_DISPATCH_TOKEN`. fishhawkd reads neither. Two consents count
only from the shell that starts `scripts/dev`, never from `.env`:
`FISHHAWK_ACCEPTANCE_CODEX_CHATGPT` (ADR-172, and not beside a CI marker) and
`FISHHAWK_RUNNER_SPEC_PROVISIONERS` (ADR-161 D4).

A runner-side credential in the shell, such as `FISHHAWK_GITLAB_TOKEN`, does not
pass (fishhawkd's own, `FISHHAWKD_*`, do), unless `FISHHAWKD_REVIEWER_ENV_PASSTHROUGH` names it. If an MCP-route
runner needs it, assign it in `.env`. A secret whose variable name comes from
configuration must be there too, because fishhawkd reads it from its own
environment: that of a deploy trigger, and each `secret_env` in
`FISHHAWKD_ALERT_SOURCES_FILE`.

The TLS proxy and the relay get `_CHILD_ENV_BASICS` only: no token or key from
`.env`, but the proxy variables, so also a password inside a proxy URL. A line in
`.env` cannot add a name for them. If a version manager's `smee` or `caddy` needs
more, point `FISHHAWK_DEV_SMEE_BIN` or `FISHHAWK_DEV_TLS_PROXY_BIN` at a wrapper.

**When something is missing.** `up` prints the names it left out, never a value.
A `reload` prints them before it stops the old server. Each start also adds a
line with the time and the names to `logs/fishhawkd-env.log`, so look there first
when a run or a reviewer suddenly lacks a variable. Names that look like settings
(`FISHHAWK_*`, `AWS_*`) get a warning as well. The remedy is a line in `.env`,
except for the two consents. Nothing is refused.

To see which names `.env` assigns, `_child_env_snapshot` loads it once more in a
subshell and lets only names out. So `.env` must stay free of side effects, and a condition in it must not ask
another program for a variable of the shell (`printenv CI`), or depend on
something that changes between two loads, such as the branch or a variable that
`.env` itself sets further down.

Pins: `scripts/test-dev` CE1–CE11. They start the real `up` and `reload` with stub
children and read the environment those received.

### Host dispatcher (E88.3 / [#4527](https://github.com/kuhlman-labs/fishhawk/issues/4527), ADR-104)

`fishhawk-mcp host-dispatch` (E88.2 / #4526) is the long-lived, dispatch-only
loop that spawns the parked stages of `auto_dispatch`-marked local runs on this
host. It never acts at a gate. The loop's contract (eligibility, caps, pause
file, state dir, env custody) is `backend/internal/mcpserver/README.md`
§ "Host dispatcher". Its identity (the `host-dispatcher/<host>` subject, the
four-scope profile, the server's route allowlist) is
`backend/internal/hostdispatcher/README.md`. On the local stack `scripts/dev`
owns the process: `up` starts it, and `down`, `reload` and `post-merge` stop it
before anything else. The helpers are the `_host_dispatch_*` block of
`scripts/dev`.

#### One-time setup: the dedicated token

The dispatcher runs ONLY under its own `host-dispatcher/<host>` token, never the
operator token or the credential store (ADR-104 Q4). Mint it with the `.env`
database settings loaded, then put it in `.env`:

```sh
(set -a; source .env; bin/fishhawkd token issue --subject host-dispatcher/<host>)
# .env:
FISHHAWK_DEV_HOST_DISPATCH_TOKEN=<the printed token>
```

`<host>` is 1-64 characters of `[A-Za-z0-9._-]`. Without `--scopes` the token
gets exactly the dispatcher profile (`read:runs`, `read:audit`, `write:runs`,
`write:stages`; no `write:approvals`).

The subject must be `host-dispatcher/<resolved host label>`: the label the
dispatcher's markers send, resolved as `FISHHAWK_HOST_LABEL`, else the
persisted per-machine host id, else the hostname
(`backend/internal/mcpserver/README.md`). The server stores the heartbeat under
the token's label and matches its host declaration (`host_capacity`,
`host_implement_limit` and `host_group_limits`, below) to the marker's label
exactly (ADR-094 Amendment A5), so a token minted under another label never
governs this host's groups: this host's capacity and group limits fall back to
fishhawkd's defaults, and no `FISHHAWK_HOST_IMPLEMENT_LIMIT` ceiling or
`FISHHAWK_HOST_GROUP_LIMITS` declaration applies to it (fishhawkd's implement
default, when set, still caps `local-implement:<host>`). The heartbeat
response echoes the token's label, and `fishhawk-mcp host-dispatch` logs one
warning when it differs from the resolved label, naming both and the remedy:
re-mint with `--subject host-dispatcher/<resolved label>`, or align
`FISHHAWK_HOST_LABEL`. With a declaration configured, the first heartbeat is
published before the first candidate pass (the startup prerequisite below), so
the warning is logged at start-up, before any marker. It is a warning, not a
refusal. Re-mint an existing token whose subject is not the resolved label
before relying on the declaration.

#### Starting it (`up`)

`cmd_up` calls `if ! _host_dispatch_up` after the fishhawkd readiness and
identity checks, the TLS front end and the webhook relay, and before the MCP
banner, which stays last. In order:

| Condition | Result |
|---|---|
| `FISHHAWK_DEV_HOST_DISPATCH=0` | `host dispatcher disabled (FISHHAWK_DEV_HOST_DISPATCH=0)`, nothing started |
| a live dispatcher already in the pid file | `host dispatcher already running (pid N)`, no second spawn (a second one would be refused `state_dir_locked` anyway) |
| `FISHHAWK_DEV_HOST_DISPATCH_TOKEN` unset | one line naming the variable and the `token issue` command; the operator token is NEVER substituted |
| `bin/fishhawk-mcp` not executable | one line saying to run `scripts/dev reload` |
| an invalid `FISHHAWK_HOST_DISPATCH_*` sizing value (below) | one line naming the variable, the flag and the remedy; nothing is started and the state dir is untouched. On a reload the dispatcher already stopped stays stopped until the value is fixed and a reload runs again |
| `FISHHAWK_HOST_DISPATCH_MAX_IN_FLIGHT` unset and no `.fishhawk/cache/host-dispatch-share-default-notice` | one `notice:` line saying the share default changed from 2 to unset (ADR-104 A3) and that an operator who wants headroom for interactive sessions sets the share explicitly; the marker is then created, so the next `up` prints none. Start-up continues |
| the process exits during the readiness window (for example an invalid `FISHHAWK_HOST_CAPACITY`, `FISHHAWK_HOST_IMPLEMENT_LIMIT` or `FISHHAWK_HOST_GROUP_LIMITS`) | one line plus the last 15 lines of `logs/host-dispatch.log`; the pid file is removed |
| alive, `status.json` names the spawned pid | `host dispatcher started (pid N) — logs: …; status: bin/fishhawk-mcp host-dispatch --status --state-dir …` (`with <flags>` follows the pid when sizing flags were passed) |
| alive, no matching `status.json` after 10 s (50 polls of 0.2 s) | a warning naming the `--status` command; the pid file is kept |

Every failure is **degrade-not-abort**, like the webhook relay: `up` prints
`host dispatcher not started (see reason above); continuing — scripts/dev up is
unaffected` and carries on. `FISHHAWK_DEV_HOST_DISPATCH=0` opts out of STARTING
it only. `down`, `reload` and `post-merge` still stop a dispatcher that is
running.

What it runs:

- **Command.** `bin/fishhawk-mcp host-dispatch --allowed-roots <roots>
  --state-dir <checkout>/.fishhawk/cache/host-dispatch`. `<roots>` is
  `FISHHAWK_MCP_ALLOWED_ROOTS` when set, else the checkout root (the
  `working_dir` local runs bind). `--interval` keeps its 30s default, which
  is also its upper bound: `QueueTTL / 2` (`mcpserver.HostDispatchMaxInterval`,
  ADR-104 A3 item 3). The three sizing flags are passed only when their
  variable is set (#5530):

  | Variable | Flag | Unset |
  |---|---|---|
  | `FISHHAWK_HOST_DISPATCH_MAX_IN_FLIGHT` | `--max-in-flight` | no dispatcher share: the host's governing capacity bounds it (ADR-104 A3 item 1; the default was `2`) |
  | `FISHHAWK_HOST_DISPATCH_PER_TICK_CAP` | `--per-tick-cap` | `4`, counting new candidates only (ADR-104 A3 item 3) |
  | `FISHHAWK_HOST_DISPATCH_DAILY_CAP` | `--daily-cap` | no daily cap (ADR-104 A1) |

  Set them in the shell or `.env`. `.env` is sourced after the shell, so its
  value wins. An empty value means unset. A set value must be a whole number
  from 1 to 999999 with no sign, whitespace or leading zero. The upper bound is
  a deliberate limit. Leading zeros are refused because Go's flag parser reads
  base prefixes (`010` would mean 8). `0` is refused too: unset
  `FISHHAWK_HOST_DISPATCH_MAX_IN_FLIGHT` for no share and
  `FISHHAWK_HOST_DISPATCH_DAILY_CAP` for no daily cap. A change takes effect at
  the next reload; a running dispatcher keeps its argv. `scripts/dev` consumes
  these variables and does not pass them into the dispatcher's environment.

  **The share.** `FISHHAWK_HOST_DISPATCH_MAX_IN_FLIGHT` is an optional
  dispatcher share (ADR-104 A3 item 1). Unset, the default, every stage the
  dispatcher spawns holds one `host:<host>:capacity` slot, so the host's
  governing capacity (below) bounds it. Set, it bounds the stages in the
  dispatcher's own ledger, dispatched or running, and is checked before the
  marker POST: at its share the dispatcher POSTs no marker
  (`cap_reached:max_in_flight`), so it creates no queue row and reserves no
  slot. Set it below the capacity to keep headroom for interactive sessions; a
  share at or above it adds no tighter bound (retained ledger entries can
  still make it bind). The default was `2` before ADR-104 A3, so while the
  share is unset, the first `up` prints a one-time notice of the change and
  creates `.fishhawk/cache/host-dispatch-share-default-notice`
  (`_host_dispatch_share_notice`). A dev-clean that removes `.fishhawk/cache`
  shows it once more; an explicit share never prints it.

  **The per-tick cap.** `--per-tick-cap` bounds only NEW candidates in one
  tick, those this dispatcher process has not recorded as queued. A re-POST
  that refreshes a stage it already holds queued (`concurrency_slot_queued`)
  does not spend the cap, so a refresh keeps the stage's FIFO position whatever
  the cap's value, and an admitted refresh spawns without spending it. Pause,
  the share and the daily cap still apply to refreshes. After a restart every
  candidate is new for one tick. The ORDER is five tiers (#5683): queued
  refreshes; a live merge-queue head's verify pass that is not currently
  refused (charged, but first among charged candidates); other unrefused
  passes; plain new candidates; deprioritised runs, including every pass
  refused on its own evaluation, a live head's too. The tiers change the order
  only: what the cap counts is unchanged. Contract:
  `backend/internal/mcpserver/README.md` "Tick and caps".

  `FISHHAWK_HOST_CAPACITY` (1 to 64, default 3) is the host's capacity. The
  server, not the request, governs that limit (ADR-094 Amendment A5): a
  valid `host_capacity` in the dispatcher's fresh heartbeat for this label and
  account, else fishhawkd's `FISHHAWKD_DEFAULT_HOST_CAPACITY` /
  `--default-host-capacity`, else 3. A marker's own `capacity` is validated and
  ignored. The dispatcher's heartbeat declares `FISHHAWK_HOST_CAPACITY` as
  `host_capacity` (ADR-104 A3 item 2), so on the local stack that declaration
  governs while the heartbeat is fresh, and the fishhawkd default, fed from the
  same value, governs otherwise. `cmd_up` exports
  `FISHHAWKD_DEFAULT_HOST_CAPACITY` into the fishhawkd spawn's environment
  (`_fishhawkd_default_host_capacity`): an
  explicit `FISHHAWKD_DEFAULT_HOST_CAPACITY` when set, else
  `FISHHAWK_HOST_CAPACITY` when set, else nothing. One `.env` value thus sizes
  both the dispatcher and the server's fallback. It is an environment
  variable, never a flag, so a reverted fishhawkd binary still boots. An
  invalid value refuses fishhawkd start-up, naming the knob. scripts/test-dev
  pins the three arms (HC1-HC3) and the no-flag rule (HC4).

  `FISHHAWK_HOST_GROUP_LIMITS` (optional; a comma-separated `<name>=<n>` list,
  `n` 1 to 64, at most 16 entries) sizes the host's OTHER host-scoped groups
  (ADR-094 Amendment A6): `verify` sizes `local-verify:<host>` (merge-candidate
  verify passes and specialist jobs), `preview-target` sizes
  `host:<host>:preview-target`, and any other name `<n>` sizes
  `host:<host>:<n>`. `capacity` and `implement` are reserved: the two
  variables above size them. The server governs each group from a valid entry
  in the fresh heartbeat declaration, else fishhawkd's
  `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS` / `--default-host-group-limit`, else
  the built-in 1. `cmd_up` exports `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS` into
  the fishhawkd spawn's environment (`_fishhawkd_default_host_group_limits`):
  an explicit `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS` when set, else
  `FISHHAWK_HOST_GROUP_LIMITS` when set, else nothing; as an environment
  variable, never a flag, so a reverted fishhawkd still boots. An invalid list
  (a duplicate, reserved or invalid name, a value outside 1 to 64, or more
  than 16 entries) refuses fishhawkd start-up, naming the entry.
  scripts/test-dev pins the three arms (HG1-HG3) and the no-flag rule (HG4).

  The same variable is in the dispatcher's environment passthrough
  (scripts/test-dev HD-e3c), and the heartbeat declares it as
  `host_group_limits` (ADR-104 Amendment A4), omitted when unset. The
  dispatcher parses it with fishhawkd's entry rules and exits at start on an
  invalid list, before it creates or locks its state dir. The two differ on a
  blank value: a set-but-empty or whitespace-only
  `FISHHAWK_HOST_GROUP_LIMITS` REFUSES the dispatcher's start-up, while
  fishhawkd reads an empty or whitespace-only value as unset. On the local
  stack an empty `.env` value is not carried, so the dispatcher reads it as
  unset; a whitespace-only one such as `" "` IS carried, so the dispatcher
  exits while fishhawkd boots. A fishhawkd that predates ADR-094 Amendment A6
  refuses `host_group_limits`, so update fishhawkd first.
  `verify=2` is the operator's statement that two verify gates fit on the host
  at once (ADR-094 A6 item 5): prefer it with `FISHHAWK_GATE_IMAGE` set, so
  each gate runs in its own container; on the clone paths a repository's own
  verify serialisation (this repository's verify lock, § "The verify lock")
  still applies inside the gate. `preview-target` above 1 needs that many
  independent preview targets.

  `FISHHAWK_HOST_IMPLEMENT_LIMIT` (1 to 64, optional) is the host's ceiling on
  its `local-implement:<host>` group. The heartbeat declares it as
  `host_implement_limit` (ADR-104 A3 item 2), and the server caps the group at
  min(spec value, declared), never raising it
  (`backend/internal/concurrency/README.md`). Unset, the field is omitted and
  declares nothing: fishhawkd's `FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT` /
  `--default-host-implement-limit` is the host value when it is set (ADR-154
  D2), else the workflow's spec value governs; each field governs
  independently. `scripts/dev` does not feed that fishhawkd default from this
  variable. It has the `FISHHAWK_HOST_CAPACITY` parse rules: an invalid
  value (outside 1 to 64, or not a whole number) makes the dispatcher exit at
  start, and an empty `.env` value is not carried, so it reads as unset. The
  runner does not read it.

  Only the dispatcher declares these settings. On operator stdio,
  `fishhawk_doctor` compares `FISHHAWK_HOST_IMPLEMENT_LIMIT` and
  `FISHHAWK_HOST_GROUP_LIMITS` from this MCP process only. The shim does
  not read either from a checkout `.env`. The dispatcher may still declare
  them when doctor reports `not_set` or `invalid` locally. A run-bound
  token or the `/mcp` route skips both local reads and runtime sizing.

  **Startup prerequisite (ADR-104 A3 item 2, A4).** With any of
  `FISHHAWK_HOST_CAPACITY`, `FISHHAWK_HOST_IMPLEMENT_LIMIT` or
  `FISHHAWK_HOST_GROUP_LIMITS` set, the
  dispatcher's first tick publishes its heartbeat synchronously before its
  first candidate pass, waiting up to the 5 s heartbeat timeout, and it POSTs
  no marker until one acknowledgement has retained its declaration: an HTTP
  200 with a decodable body, a non-empty server-echoed `host_label`, and no
  `dropped_declaration` for a configured field. Until then each tick lists no
  runs, POSTs no marker and spawns nothing, still writes `status.json`, and
  retries the heartbeat; `--status` shows the tick failure
  `declaration_unacknowledged`, and the log says `markers held until the host
  declaration is acknowledged` once per episode. A `dropped_declaration` in a
  response is logged once per distinct value. A fishhawkd older than ADR-094
  A5 refuses the new fields with a 400, so the dispatcher spawns nothing until
  fishhawkd is updated; on the local stack a reload rebuilds both. After the
  first retained acknowledgement a later heartbeat failure does not close the
  gate again, and ADR-094 A5's freshness and fallback rules apply. With
  none of the three variables set there is no prerequisite. The identity proof's 10 s
  window covers the synchronous heartbeat; a hung fishhawkd makes `up` print
  the `--status` warning row instead of failing.

  A session's stdio `fishhawk-mcp` must send the same label, and should send
  the same capacity so its markers carry no `capacity_warning`. Under
  `fishhawk-mcp-shim`, it does with no hand-set registration value: the shim
  sources `FISHHAWK_HOST_CAPACITY` and `FISHHAWK_HOST_LABEL` from this
  checkout's `.env` at each child spawn when its own env lacks them (#5592;
  `backend/cmd/fishhawk-mcp-shim/README.md` § "Host settings from the checkout
  .env"). An edit reaches the dispatcher and fishhawkd at the next `up` or
  reload and the session at its next child spawn.
- **Codex host login (ADR-172).** Only a trusted local launch environment
  can enable `FISHHAWK_ACCEPTANCE_CODEX_CHATGPT=1`. The dispatcher
  snapshots it before loading `.env`, drops it if CI markers are present
  and forwards only the exact opt-in. Use an operator-controlled revision
  independent of the candidate. Review the [exposure and rollout
  checks](../runner/internal/egressproxy/README.md#codex-host-login)
  before enabling. Changes take effect at the next guarded dispatcher start.
- **Scrubbed environment (approval condition G3).** It is spawned with an
  explicit allowlist and nothing else: `_host_dispatch_exec_scrubbed`, in a
  subshell, un-exports every exported variable, exports the allowlist and
  execs the binary. The variables are never an argv (an `env -i NAME=value`
  prefix would show the bearer to `ps` until `env` execs). The allowlist
  carries `PATH`, `HOME`, `TMPDIR`, `FISHHAWK_API_TOKEN` (set from
  `FISHHAWK_DEV_HOST_DISPATCH_TOKEN`, so an operator `FISHHAWK_API_TOKEN` in
  `.env` never reaches it, and its presence also stops `fishhawk-mcp`'s
  `loadConfig` before the credential-store rung) and `FISHHAWK_BACKEND_URL`
  (`http://localhost:<port>`). When set, it also carries the names in
  `_HD_ENV_PASSTHROUGH`:
  - process basics: `USER`, `LOGNAME`, `SHELL`, `LANG`, `XDG_STATE_HOME`;
  - the docker endpoint, `DOCKER_HOST` and `DOCKER_CONTEXT`. The gate's
    isolation check (`runner/internal/gateiso`) resolves the endpoint from
    them and refuses a non-local one, so dropping them would point the gate
    at the wrong daemon;
  - the runner's security-policy knobs: `FISHHAWK_ACCEPTANCE_CREDENTIAL_ISOLATION`,
    `FISHHAWK_ACCEPTANCE_NET_SANDBOX`, `FISHHAWK_IMPLEMENT_SIGNAL_SANDBOX` and
    `FISHHAWK_FORGE_WRITES`, so an operator's `require`, `off` or `deny` holds
    on this spawn path as on the MCP-verb one;
  - env-carried model credentials and their config locators:
    `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`,
    `CLAUDE_CONFIG_DIR`, `CODEX_HOME`. The acceptance synthetic HOME needs an
    env-carried model credential (`runner/README.md`), so without these the
    credential isolation would degrade on this path only;
  - `FISHHAWK_HOST_CAPACITY` and `FISHHAWK_HOST_IMPLEMENT_LIMIT`: the
    dispatcher's heartbeat declares them as `host_capacity` and
    `host_implement_limit` (ADR-104 A3 item 2), and that declaration sizes the
    host while it is fresh; whenever no fresh capacity declaration exists,
    fishhawkd's `FISHHAWKD_DEFAULT_HOST_CAPACITY`, fed from the same `.env`
    value, governs. The dispatcher's markers still send the capacity as
    `capacity` (ADR-094 D4, #4241), but the server validates and ignores that
    value (ADR-094 A5). There is no such derivation for the implement limit:
    fishhawkd's `FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT` (ADR-154 D2) reaches
    it only when set in `.env` itself. No runner reads either. An invalid value makes the
    dispatcher exit at start (the exit-at-start row above). An empty value is
    not carried, like every allowlisted name;
  - `FISHHAWK_HOST_GROUP_LIMITS`: the heartbeat declares it as
    `host_group_limits` (ADR-104 A4), and each listed group is sized from that
    entry while it is fresh, else from fishhawkd's
    `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS`, else 1. No runner reads it. An
    invalid list, a whitespace-only value included, makes the dispatcher exit
    at start; an empty value is not carried (HD-e3c);
  - the other documented runner variables: `FISHHAWK_HOST_LABEL`,
    `FISHHAWK_RUNNER_BIN`, `FISHHAWK_AGENT_BIN`, `FISHHAWK_CODEX_BIN`,
    `FISHHAWK_DEPLOYMENT_PROFILE`, the `FISHHAWK_ACCEPTANCE_PREVIEW_*` and
    `FISHHAWK_ACCEPTANCE_REPLAY_*` settings and the `FISHHAWK_GATE_*` variables,
    including the container gate bounds `FISHHAWK_GATE_MEMORY` and
    `FISHHAWK_GATE_CPUS` (#5663, appended to the array; HD-e3b);
  - `FISHHAWK_TEST_OVERLAP` (#5819, appended to the array; HD-e3c), the
    module-lane switch: a non-secret `0`/`1` the runner validates at startup
    and pins into every gate (§ "Module lanes (#5819)"). Like every name here
    it takes effect at the next stack reload, and an empty value is not
    carried (the runner then uses its default, `0`: the sequential loop);
  - every `FISHHAWK_ACCEPTANCE_PROVISIONER_*` variable that is set (ADR-086
    decision 4, #5804): any provisioner name with a `_CMD`, `_TEARDOWN_CMD`,
    `_TIMEOUT_SECS` or `_READY_TIMEOUT_SECS` suffix, carried verbatim through
    the same family glob as the two families below. #4659 removed the built-in
    `auto_preview` default, so a declared `target: {provisioner: dev_preview}`
    resolves only where the runner's environment registers it. When the
    operator leaves a pair unset, `_host_dispatch_env` also defaults it, into
    the dispatcher's words only (never an exported or global parameter, so no
    other `scripts/dev` child sees it): the `dev_preview` pair
    (`FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD=scripts/dev preview`,
    `..._TEARDOWN_CMD=scripts/dev preview-down`) and the legacy
    `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` / `_TEARDOWN_CMD` pair to the same two
    commands. The rules: an operator value from the shell or `.env` wins per
    variable (an empty value is unset, so it takes the default), and a teardown
    default accompanies ONLY a defaulted provision command, so an operator
    `_CMD` suppresses its pair's teardown default (the runner's "a provision
    command never receives a default teardown": it then logs
    `acceptance_preview_teardown_missing`), while an operator `_TEARDOWN_CMD`
    beside an unset `_CMD` keeps the defaulted `_CMD`. The legacy default
    exists so runs admitted before the `target` declaration (their pinned spec
    has none) keep provisioning through `legacy_env` while they drain; a
    declaration takes precedence for every new run. To neutralise it, declare
    `target: {provisioner: none}` or a named provisioner on the acceptance
    stage, or set the legacy pair explicitly in `.env`. Retire the default (the
    two legacy names in `_HD_PROVISIONER_DEFAULTS`) once every run admitted
    before the declaration has drained. Until then an undeclared acceptance
    stage in another repository under `FISHHAWK_MCP_ALLOWED_ROOTS` runs
    `scripts/dev preview` there, instead of refusing `preview_unconfigured`.
    Neither family reaches the untrusted preview binary: `_preview_branch_env`
    is an `env -i` exec (§15m(p)). These defaults reach only the host
    dispatcher's environment: the interactive MCP session resolves a declared
    provisioner from the `fishhawk-mcp` process environment, which
    `scripts/dev` does not build. Under `fishhawk-mcp-shim` that environment
    gets every `FISHHAWK_ACCEPTANCE_PROVISIONER_*` line `.env` sets, with no
    default (#5885), so set the `dev_preview` pair in `.env` for the
    interactive path (`backend/cmd/fishhawk-mcp-shim/README.md` § "Acceptance
    provisioner registrations (#5885)");
  - every `FISHHAWK_AGENT_ENV_*` and `FISHHAWK_ACCEPTANCE_ENV_*` variable, the
    runner's own operator passthrough families.

  `SSH_AUTH_SOCK` is NOT carried: it is a credential locator the runner already
  refuses for untrusted execution, and no runner path needs it. Nothing else
  from `.env` reaches it: not `FISHHAWKD_DATABASE_URL`, the webhook or OAuth
  secrets, the App key file or the AWS trace-store keys. The runners it spawns
  inherit this environment minus every `FISHHAWK_API_TOKEN`, so a runner
  variable missing from the allowlist does not reach them either. Add it to
  `_HD_ENV_PASSTHROUGH` with a test row.
- **Files.** The pid file is `.fishhawk/host-dispatch.pid`, gitignored by
  `.fishhawk/*.pid`. It is not space-prefixed, so `_clean_stray_pid_files`
  leaves it alone. The log is `logs/host-dispatch.log`. The state dir is
  `.fishhawk/cache/host-dispatch`, a gitignored RUNTIME directory (0700:
  ledger, `status.json`, `pause`, `lock`) that only the dispatcher and its
  `--status` / `--pause` / `--resume` commands read. It is never a diff target.
- **Always resumed.** Before the spawn, `up` removes `<state>/pause` and
  `<state>/status.json`. Removing the pause file clears an operator's manual
  pause. Removing `status.json` means only the new process can satisfy the
  identity proof below.

#### Identity: no signal without it

The fishhawkd start nonce round-trips through `/healthz`; the dispatcher has no
listener. Its per-spawn proof is therefore `status.json` naming the spawned pid
(the first tick runs at start and writes it), plus an exact argv check before
any signal. The FO ratified this pair as the nonce substitute (approval
condition G6).

`_host_dispatch_running` reads the pid file. An absent file means not running. An
ESRCH-dead pid prints `host dispatcher already stopped (removed the stale pid
file …)`. A live pid is checked with `ps -ww -o args= -p <pid>` and
`_host_dispatch_argv_matches`: the FIRST token's basename, any extension
stripped, must EQUAL `fishhawk-mcp`, and the SECOND token must EQUAL
`host-dispatch`. That is the exact-token rule of `_parse_live_runs`, never
substring containment. A shebang script fails it on purpose (`ps` shows the
interpreter first), and the rule is not loosened for one.

- **Argv mismatch (a reused pid).** `pid N in … is not a host dispatcher (pid
  reused?) — removing the stale pid file`, and the process is NEVER signalled.
- **`ps` fails.** One degraded warning, and the pid is treated as the dispatcher
  with its identity UNCONFIRMED. Leaving a live spawner across a teardown is the
  worse failure, so it still gets SIGTERM. It never gets SIGKILL unless
  `status.json` names it (approval condition G5, below).

#### Stopping it: the ADR-104 Q5 quiesce

`_host_dispatch_quiesce <force 0|1> <down|reload|post-merge>`. When no
dispatcher is running it is silent and returns 0, so `down` after a reload's
quiesce is a no-op. Otherwise:

1. **Pause.** Create `<state>/pause` (umask 077) unless an entry of that name
   exists; any entry, even a symlink, already counts. `scripts/dev` creates it
   directly rather than through `--pause`, so a missing or not-yet-rebuilt
   binary cannot block it. The in-flight tick re-checks the pause file before
   every marker POST, so it POSTs no further marker.
2. **Drain.** `kill -TERM`. The dispatcher finishes its in-flight tick (the tick
   runs on a context detached from the cancel) and exits. `scripts/dev` polls
   every 0.5 s for the exit, bounded by `FISHHAWK_DEV_HOST_DISPATCH_DRAIN_TIMEOUT`
   (seconds, default 120; a non-positive or non-numeric value falls back to
   120). Set it in `.env` or the shell. The value used is the one the shell
   would hold after the `.env` load, so a `.env` setting wins. `reload` and
   `post-merge` quiesce before their own `.env` load, so the knob is read
   through a subshell that sources `.env`. It NEVER sends SIGKILL inside that window: a kill mid-tick can leave a
   POSTed marker with no runner behind it (#1912). A refused SIGTERM (EPERM) is
   the #4858 `_stop_refused` error: the pid file is kept, and the quiesce
   returns 1.
3. **Stopped.** `host dispatcher drained and stopped (pid N)`. The pid file is
   removed, and the command records that it stopped a dispatcher, for the
   restore below.

On a drain timeout:

| Context | Result |
|---|---|
| `down`, or `--force` | a warning naming the pid, the possible POSTed marker without a runner and its remedy (`POST /v0/runs/{id}/stages/{id}/reap-failure`, `fishhawk_reap_stage`), then SIGKILL and the pid file removed. **G5:** SIGKILL is sent only when the identity is confirmed (the argv matched, or `status.json` names the pid). Otherwise it stops at SIGTERM: an error, the pid file kept, return 1 (`down` finishes its teardown and exits 1) |
| `reload` / `post-merge` without `--force` | `error: refusing to <context>: the host dispatcher (pid N) did not drain within <T>s of SIGTERM (FISHHAWK_DEV_HOST_DISPATCH_DRAIN_TIMEOUT).` and exit 1. The dispatcher stays paused and exits when its tick ends; re-run once it has exited, or pass `--force` |

Where it runs:

- **`down`**: first, before `_tls_down`, in the `down` context, so the spawner
  stops before its backend.
- **`reload`**: after the bounded registration probe (#4875) and BEFORE the
  live-run and restart-blocker guards, with reload's `--force`. Why the order
  is load-bearing: "Live-run guard for reload / post-merge" § "Wiring".
- **`post-merge`**: BEFORE its first live-run guard, so before `git checkout
  main` / `git pull`. The quiesce inside its later `cmd_reload` is then a no-op.
- **`reload --when-quiet`**: the dispatcher is paused BEFORE the wait and stays
  paused through every poll. On a timeout, `_host_dispatch_resume` removes the
  pause file this command created; an operator's own pause is left alone. The
  dispatcher keeps running.
- **Restore on refusal.** Each guard refusal in `reload` and `post-merge` calls
  `_host_dispatch_restore`. When this command stopped a dispatcher, the restore
  re-sources `.env` and calls `_host_dispatch_up`. A failure is one line,
  `host dispatcher not restored (see reason above) — the next 'scripts/dev
  reload' starts it`. The "stopped one" flag persists from `post-merge` into its
  `cmd_reload`, so a refusal in reload's post-pull guards restores it too.
- **Restart on reload.** The `up` at the end of every reload starts the
  dispatcher on the rebuilt `bin/fishhawk-mcp`. The MCP shim's auto-swap covers
  only the MCP server child, never this process (ADR-104 Q1/Q5).

Every call site is a tested context (`if ! …` or `|| down_rc=1`), so a
deliberate refusal never fires the #631 `TRAPZERR` diagnostic.

#### Interrupted waits (approval condition G4)

An INT/TERM trap is armed around the `--when-quiet` wait, the registration
probe that follows it, and the drain wait.
Ctrl-C or SIGTERM there removes the pause file THIS command created, prints
`interrupted: removed the host dispatcher pause file this command created`, and
exits 130 or 143. An interrupted drain still ends with the dispatcher exiting,
because it already has SIGTERM. The next `up` or reload starts it, and the
stale pid file self-heals.

A hard kill (SIGKILL) of `scripts/dev` cannot be trapped and can leave the
pause file behind, with the dispatcher idling paused. Remedy:

```sh
bin/fishhawk-mcp host-dispatch --resume --state-dir .fishhawk/cache/host-dispatch
```

The next `scripts/dev up` or reload also clears it.

#### Operating it

- **Status.** `bin/fishhawk-mcp host-dispatch --status --state-dir
  .fishhawk/cache/host-dispatch` prints one line,
  `state=<live|paused|failing|stale> pid=… host=… last_tick_at=… paused=…
  in_flight=… spawns_today=…`, plus the latest refusal when there is one.
  `daily_cap=N` (status file field `daily_cap`) appears only when an operator
  set `--daily-cap`. Since #5402 the line also carries
  `last_complete_tick_at=…` (the last tick that finished its candidate pass),
  `tick_failure=<code> at=…` when the latest tick failed (`state=failing`, for
  example `list_runs_failed` while the backend is down), and `run_refusals=N`
  when N candidate runs carry a current refusal. It exits 0 when live or
  paused, and 1 when the status is absent, stale or failing. Pass the
  `--state-dir`: the binary's default is `FISHHAWK_HOST_DISPATCH_STATE_DIR`
  when set, else `$TMPDIR/fishhawk-host-dispatch`, not the `scripts/dev`
  one. `scripts/dev` still passes `--state-dir` explicitly and reads only the
  `pid` field of `status.json`.
- **Pause / resume by hand.** `--pause` / `--resume` with the same
  `--state-dir`. A manual pause holds until the next `up` (including the one
  that ends every reload), which always starts it resumed. Set
  `FISHHAWK_DEV_HOST_DISPATCH=0` to keep it off across reloads.
- **Manual stop** (for example with a reverted `scripts/dev`): pause it, then
  `kill -TERM "$(cat .fishhawk/host-dispatch.pid)"` and wait for it to exit.

#### Residuals, stated not hidden

- A `post-merge` or reload that fails after the quiesce for another reason (a
  diverged main under `--ff-only`, a build failure in `cmd_up`) leaves the
  dispatcher stopped until the next successful reload.
- A drain-timeout refusal leaves the dispatcher paused and exiting (it already
  has SIGTERM). That refused command does not restore it; the next reload
  starts it.
- Plain `scripts/dev up` with fishhawkd already running returns before the
  dispatcher start, so it does not start a stopped dispatcher. Use `reload`.
- `up` clears an operator's manual pause (above).
- One dispatcher per backend account: the single-host assumption in
  `backend/internal/mcpserver/README.md`.
- **Follow-up: a Go-side nonce (approval condition G6).** The identity proof is
  the `status.json` pid plus the exact argv check. A per-spawn nonce that
  `scripts/dev` passes and the dispatcher echoes in `status.json` would bind the
  proof to the spawn rather than to a pid. It needs a Go change in
  `fishhawk-mcp host-dispatch` and is a follow-up.
- The change takes effect at the next reload. Since #5224 a `post-merge` whose
  pull changes `scripts/dev` re-execs the pulled copy for the rest of its walk
  (see "Re-exec of a pulled `scripts/dev`" above), so its own reload runs the
  new code. Only the `post-merge` that first pulls the re-exec itself still ran
  the older copy. Once the campaign driver is on, campaign item runs park at
  `awaiting_host_dispatch` until a dispatcher token is configured.

#### Tests

`scripts/test-dev` HD rows, run by `scripts/test verify` via
`_verify_gate_harnesses`:

- **Pure and body pins** (always run). HD-f1 pins the campaign-driver flag, its
  opt-out and the `serve` argv. HD-s3c is the argv identity table, including a
  rejected `/bin/zsh /x/fishhawk-mcp host-dispatch`. HD-s5 is the drain-timeout
  knob, including a value set only in `.env`. HD-o pins the orderings: reload's quiesce after the probe and before
  the scan, the pause before the `--when-quiet` wait, post-merge's quiesce
  before its scan and `git checkout main`, `down`'s quiesce before `_tls_down`,
  and both guard refusals restoring. HD-u7 pins the start after `_await_healthz`
  and before the banner. HD-c0 (library mode) and HD-c1 are the
  `_host_dispatch_cap_args` table: unset and empty pass nothing, valid values
  pass their flags, each invalid class is refused per variable with no partial
  args, and a refused value is printed quoted.
  HD-e3e (library mode, #5804) compares the exact sorted `FISHHAWK_ACCEPTANCE_(PROVISIONER|PREVIEW)_*` words
  `_host_dispatch_env` builds, after unsetting both families: the four defaults;
  family names with no default passed through; an operator `dev_preview` pair
  winning; an operator `_CMD` alone suppressing the teardown default; an
  operator teardown alone keeping the defaulted `_CMD`; an operator legacy pair
  winning; an empty value read as unset; and `FISHHAWK_TEST_OVERLAP` still
  carried exactly once beside the family.
- **Stub-backed rows.** A compiled Go stub is built into
  `<tmp>/bin/fishhawk-mcp`, so the real argv rule matches it (approval
  condition G2: a shebang script would not). The reload rows scan with real
  `ps`, filtered to the row's temp dir. The rows SKIP, with a printed reason,
  when `ps` cannot exec (#4858) or `go` is not on PATH.
  - Start: HD-u1 (argv, the dedicated token and never the operator's, the
    backend URL, the pause file and `status.json` cleared), HD-e1 (env custody:
    seeded `.env`, AWS, `SSH_AUTH_SOCK` and operator-token sentinels never
    reach the stub; a runner policy knob, a model credential, `DOCKER_HOST`
    and a `FISHHAWK_AGENT_ENV_*` variable do; an `env` shim proves the bearer
    is on no argv),
    HD-u2 (opt-out), HD-u3 (token required), HD-u3b (missing binary), HD-u4
    (exit at start), HD-u5 (alive without status), HD-u6 (re-entrancy). Sizing
    (#5530): HD-u1 is also the unset-passes-no-flag row, HD-c2 (set values
    become flags), HD-c3 (invalid refuses, the pause kept), HD-c4 (a value only
    in `.env`) and HD-e2 (`FISHHAWK_HOST_CAPACITY` passthrough).
    HD-e4 (#5804) is the provisioner registrations crossing the scrubbed exec: the
    `dev_preview` and legacy defaults and an operator
    `FISHHAWK_ACCEPTANCE_PROVISIONER_*` variable appear, whole lines each, in
    the stub's recorded environment.
  - Stop: HD-s1, HD-s2 and HD-s3 (no pid file, dead pid, and a reused pid
    never signalled), HD-s3b (`ps` fails: degraded, still stopped), HD-s3d (G5:
    no unconfirmed SIGKILL), HD-s4 (drain timeout in each context), HD-s4e and
    HD-s4k (a refused SIGTERM, a refused SIGKILL), HD-s6 (the #1912 drain
    counterfactual: every POSTed marker has its runner, the pause preceded
    SIGTERM, and the stop is recorded for the restore).
  - Wiring: HD-r1 (the scan-ordering counterfactual: the runner the draining
    tick spawns is caught, no teardown), HD-r2 (restore after a refusal, and
    nothing started when none was running), HD-w1 and HD-w2 (`--when-quiet`
    paused at every poll; resumed on a timeout), HD-p1 (post-merge refuses
    before git and restores), HD-p2 (post-merge into the real `cmd_reload`,
    whose post-pull scan refuses: the dispatcher post-merge stopped is
    restored), HD-x1 (a restore without a token prints its failure line; a
    token only in `.env` is sourced), HD-i1 to HD-i4 (G4: SIGTERM during
    either wait, SIGINT during the `--when-quiet` wait, and SIGTERM during the
    probe after it each remove the pause file).
- **Row-dir guards.** HD-g1: a failed `mktemp` fails the row and leaves a
  non-empty, missing dir, and `_hd_cleanup` signals and removes only a
  `fishhawk-hd.*` dir directly under the temp root, so an empty dir can never
  become a `pkill -KILL -f /`.
- Every pre-existing row runs against a throwaway `HD_*` dir, so no row reaches
  a live dispatcher.

The Go loop's pause and SIGTERM semantics are pinned on the Go side by
`backend/internal/mcpserver/host_dispatcher_loop_test.go` and
`backend/cmd/fishhawk-mcp/host_dispatch_test.go`. The stub models that contract;
it is not the binary.

### Rebuild detection and the `README.md` carve-out (#2403)

`scripts/dev up` auto-detects which binaries need rebuilding by diffing
`origin/main...HEAD` (falling back to `main...HEAD` with a warning if origin is
unreachable) against the rebuild matrix above. `fishhawkd` always
rebuilds as the baseline; the others rebuild only when their source changed.
`scripts/dev up --all` forces all five. Each rebuild prints a line naming the
trigger (`baseline`, `--all`, or the path that matched).

**A path whose basename is `README.md` matches NO matrix row.** One shared pure
predicate, `_path_affects_build`, is consulted at three sites —
`_detect_rebuild_set` (so a README-only branch diff routes to no binary on a
plain `up`; `fishhawkd` still rebuilds as the unconditional baseline) and both
banner matchers, `_diff_touches_mcp` and `_diff_touches_shim` (so a README-only
merge diff on `reload`/`post-merge` selects the `none` banner instead of the
ACTION REQUIRED `/mcp` nag PR #2397 drew). It is applied PER DIFF LINE, so a doc
line never masks a real source line in the same diff.

**Read the residual honestly: only the `README.md` basename class is carved
out.** A `CHANGELOG.md`, anything under a `docs/` subdirectory of a trigger
directory, or any other doc-shaped file still fires the banner and still
rebuilds. That is deliberate — the predicate is a DENY-list defaulting to
build-affecting, not a `*.go`/`go.mod`/`go.sum` allow-list, because the
fail-safe direction is over-notifying: a spurious banner is cosmetic, a
suppressed one is a silently stale binary. Embedded assets under these very
globs therefore still fire ON PURPOSE — `backend/internal/mcpserver/runbook.md`
(`//go:embed`, `onboarding.go:47`),
`backend/internal/{plan,spec}/schemas/*.json` and
`backend/internal/spec/presets/*.yaml` (`validate.go:19`, `parse.go:20`,
`preset.go:18`) — each genuinely changes the built binary, which a `*.md`
blanket deny would have suppressed. Conversely no package embeds its own
`README.md` (verified repo-wide across `backend/`, `runner/` and `cli/`: no
`//go:embed` directive names a README, and every embed under these globs names
explicit files rather than a directory); if one ever does, this carve-out must
be revisited.

### GitSHA-stamped dev builds (#1007)

`scripts/dev` stamps the short HEAD SHA (`-dirty` suffix on a dirty tree) into
all five binaries, and `scripts/dev k8s` passes the same value as the image's
`GIT_SHA` build arg — so `/healthz` `git_sha`, the runner's
`runner_started`/`version` output, the MCP handshake version, and every
binary's version surface report the real build commit instead of `unknown`.
`_build_ldflags <name> <sha>` holds no package path of its own: it runs
`scripts/release-ldflags <name> dev <sha>` as a child process (see "Release
stamping" below), so dev builds stamp `Version=dev` explicitly — the var's
default, which carries the MinRunnerVersion no-enforcement semantics — plus
`GitSHA`. `_build_binary` captures the flags BEFORE `go build` and exits 1
naming the helper when it fails, because an inline `$(...)` would expand a
missing or failing helper to an EMPTY `-ldflags` and ship an unstamped binary
silently. A wrong `-X` package path is a **silent no-op**, not a build error:
`scripts/test-dev` (4c) asserts `_build_ldflags` output for every binary against
independent literal package paths, checks each `version.go` declares
`var Version` and `var GitSHA`, and greps that `_build_ldflags` delegates; (4d)
proves the fail-loud capture behaviourally.

### Release stamping: `scripts/release-ldflags` (E74.8 / #4117)

`scripts/release-ldflags <component> <version> <git-sha>` is the ONE source of
the `-X <module>/internal/version.{Version,GitSHA}` pairs for all five binaries
(`fishhawkd`, `fishhawk-mcp`, `fishhawk-mcp-shim` → `backend/internal/version`;
`fishhawk-runner` → `runner/internal/version`; `fishhawk` →
`cli/internal/version`). It prints exactly one line,
`-X <pkg>.Version=<version> -X <pkg>.GitSHA=<git-sha>`, and nothing else:

- **SHA verbatim.** The SHA is passed through as given — no truncation, no
  expansion — so a release can stamp the full 40-char commit and `scripts/dev`
  the short one.
- **Only the `-X` pairs.** Callers add `-s -w` themselves, and release builds
  add `-trimpath`, which is a `go build` flag, not a linker flag.
- **Refusals (exit 2, empty stdout, named stderr):** a wrong argument count
  (`usage:`), an unknown component, an EMPTY version or sha (an empty `-X` value
  stamps an empty string), and a value containing whitespace, a quote or a
  backslash (cmd/go splits `-ldflags` on spaces and honours quotes).
- **POSIX `/bin/sh`, not zsh** — the one such script here, because GitHub's
  `ubuntu-latest` release jobs have no zsh and #3716's release workflows call it.
- **`backend/Dockerfile`** cannot exec it (`.dockerignore` excludes `scripts/`),
  so it carries the fishhawkd stanza as a literal; `scripts/test-dev` (4f)
  byte-pins that literal to `release-ldflags fishhawkd '${VERSION}' '${GIT_SHA}'`.

- **No `MinRunnerVersion` pair.** The helper deliberately emits only `Version`/`GitSHA`: the runner floor is embedded from `backend/internal/version/min-runner-version` and `init()` resolves it when the stamped `Version` is release-shaped, because the Docker image path cannot exec this helper (#4135; `backend/internal/version/README.md` § "Runner floor").

`scripts/test-release-ldflags` (POSIX sh, wired into `scripts/test verify`'s
`_verify_gate_harnesses`) pins it: r1 `sh -n`; r2 byte-exact output against
independent literals for every component × {40-char, short} SHA; r3 dash vs
`/bin/sh` byte identity (SKIP when dash is absent — macOS `/bin/sh` is bash 3.2
in POSIX mode and ACCEPTS `[[`, so r2 alone cannot catch that there); r4 a
bash/zsh-construct denylist with an anti-vacuity self-check; r5 one case per
refusal; r6 the `var Version`/`var GitSHA` declarations; r7 builds all five
binaries with `go build -trimpath -ldflags "$(scripts/release-ldflags …)"` and
reads every version surface back (SKIP when go is absent); r8 drives the
stamped `fishhawk-mcp` through a stdio `initialize` (stdin held open on a FIFO,
killed after ~20s) and asserts `serverInfo.version` is `<Version>+<GitSHA>`. r9 links `backend/internal/version`'s test binary with the helper's release stamp (`v9.8.7`) and its `dev` stamp and asserts the `init()`-resolved `MinRunnerVersion` equals the committed floor / `dev` (SKIP when go is absent).

**r7 cost.** Five `-trimpath` links run on every verify. `-trimpath` drops the
worktree path from compile action IDs, so package builds are shared across
worktrees and the leg is mostly link time. Observed on 2026-10-08 (14-core
macOS host, load ~7): ~20s with an empty `GOCACHE`, 4–5s warm. The harness
prints `r7: built five binaries in Ns` on every run, so the cost stays visible
in verify output. If it proves too slow, gating r7 behind a diff-scope check is
a follow-up.

### Stale operator-worktree warning + `sweep` (#1917)

`up` (inherited by `reload`/`post-merge`) runs a non-fatal pass that scans the
MAIN checkout's `.claude/worktrees/*` — resolved via `git rev-parse
--git-common-dir`, so a session launched FROM a linked worktree still scans the
shared root (mirrors the runner's `worktreesDir` in
`runner/cmd/fishhawk-runner/worktree.go`) — classifies each checkout (`dirty >
detached > merged > active`, dirty always wins) and, when any is a
merged-into-`origin/main` leftover, warns naming each stale path and pointing at
`scripts/dev sweep`. This makes a session launched from a stale checkout
conspicuous before it can contaminate a run base (#1866). The pass is strictly
advisory: git absent, `origin/main` unresolvable, or a missing
`.claude/worktrees` all degrade to silence, and every command runs in a tested
context so `up` can never abort under `set -e`.

`scripts/dev sweep [--days N] [--yes] [--dry-run]` is the cleanup. With ONE
confirmation (`read -q` on a tty; a non-tty stdin without `--yes`, or a `no`
answer, lists candidates and removes NOTHING — never a hung prompt) it:

- removes the merged-clean operator worktrees (never a dirty one, never the
  worktree the command runs from, never the main checkout) via `git worktree
  remove` (no `--force`);
- prunes aged run litter — `.git/fishhawk-worktrees/run-*` dirs, fail-closed:
  removed only when `git status` positively verifies clean, via `git worktree
  remove` with NO `--force` so a run that turns dirty in the check→remove window
  is refused rather than force-deleted, and a status failure leaves the dir in
  place instead of rm -rf'ing possibly-uncommitted work — and `run-*.runid`
  files;
- prunes keyed `/tmp` sidecars (`fishhawk-scope-*-*.json`,
  `fishhawk-scope-justifications-*-*.json`, `fishhawk-acceptance-*-*.json`,
  `fishhawk-pr-*-*.md`, `fishhawk-plan-*-*.json` — the per-run/stage plan
  handoff, #4067 — `fishhawk-prompt-*.txt`) older than `--days N` (default 7);
- trims the host Go build cache when its SAMPLED size is past
  `FISHHAWK_GOCACHE_MAX_GB` (default 50; `0` disables the step): the listing
  always shows `≈size vs threshold` and, past it, the candidate `trim entries
  unused for >H h`; the trim itself is the guarded one (see "Go build-cache
  bound" below). A refusal leaves the cache untouched, lets the remaining steps
  finish, and makes `sweep` exit 1 with a closing line naming it;
- then composes `scripts/cleanup-merged` to delete the now-un-checked-out merged
  branches (git refuses to delete a branch checked out in any worktree — why
  `cleanup-merged` alone never clears these).

Every keyed glob requires a dash after the prefix and the plain-file (`.`) mtime
qualifier, so the legacy fixed-slot transports (`fishhawk-plan.json` /
`fishhawk-pr.md` / `fishhawk-acceptance.json`) and the
`fishhawk-acceptance-evidence` directory are never touched. `--dry-run` lists
both candidate sets without removing. `scripts/test-dev` pins the pure
classification precedence, git-tempdir scan/warn fixtures, the
age-boundary/legacy-protection prune fixtures, and the
non-tty/self-protection/confirmed-sweep `cmd_sweep` paths.

No `scripts/dev` path runs a repo-wide `git worktree prune` (#4281): each
removal is a targeted `git worktree remove`, which deregisters only its own
entry, because a prune deletes the `.git/worktrees/<id>` admin dir of ANY
worktree whose `.git` the calling process cannot see. So `sweep` no longer
reaps the registrations of vanished non-Fishhawk worktrees; clear those with a
manual `git worktree prune`, run only from a context that can see every live
worktree. Run from a sandbox, container or other partial filesystem view, a
prune silently breaks live worktrees outside the repo. `scripts/test-dev` pins
this by hiding a foreign worktree around the preview removal,
`_prune_aged_artifacts` and the confirmed sweep.

### MCP banner selection (ADR-060 / #1922)

Because `--all` always rebuilds `fishhawk-mcp`, the closing MCP banner is
**decoupled from the rebuild action** and selected by `_select_mcp_banner` from
four inputs — the schema-major signal, the shim-rebuild signal, the mcp-source
signal, and the shim registration state (`0`, `1` or `undetermined`, #4875) —
into exactly one kind, in fixed precedence:

1. **schema-major** — unconditional (#1422). Its BODY TEXT is registration-aware
   since #2349: with the shim NOT registered, with its registration undetermined,
   or registered but itself rebuilt this run, it keeps the stern `ACTION REQUIRED`
   reconnect wording; with the shim registered and not itself rebuilt it selects
   the sibling `schema_major_shim` kind, same precedence slot (see "Schema-major
   banner" below).
2. **shim-rebuilt** — a distinct banner: a change to `fishhawk-mcp-shim` itself
   still needs one manual `/mcp`, since the shim swaps its child not itself.
3. **reconnect** — the mcp source changed and the shim is NOT registered: the
   legacy manual-reconnect banner.
4. **auto-swap** — the mcp source changed and the shim IS registered: a one-line
   note that the registered `fishhawk-mcp-shim` hot-swaps the rebuilt child
   automatically, verifiable via a version-returning tool call reflecting the
   new GitSHA.
5. **undetermined** — the mcp source changed and registration could not be read:
   a `VERIFY` banner that says so, names the GitSHA check that confirms a swap,
   and names `bin/fishhawk-mcp-shim --status` then `/mcp` as the refutation path.
6. **none**.

Only MCP-only uncertainty gets the `undetermined` kind: a schema-major bump stays
stern and a rebuilt shim stays `shim-rebuilt`, whatever the registration state.

The mcp-source and shim signals are each keyed to whether the pull's merge-aware
diff (`HEAD@{1}..HEAD`) touched that binary's matrix globs (mcp:
`backend/cmd/fishhawk-mcp/` + the shared libs; shim:
`backend/cmd/fishhawk-mcp-shim/` only) MINUS the doc-only paths
`_path_affects_build` denies — a `README.md` basename cannot alter a built
binary, so it selects `none` rather than a spurious ACTION REQUIRED (#2403). So
`reload` never false-nags when the merge missed both; fresh-clone / no-reflog /
detached-HEAD (unresolvable `HEAD@{1}`) fires conservatively — never a
false-negative silent-stale binary. Plain `up` (branch-diff, not `--all`) keys
each signal off whether that binary was rebuilt.

Registration is detected via the `FISHHAWK_MCP_SHIM_REGISTERED` `.env` override
winning over a bounded `claude mcp get fishhawk` probe:

| Input | State |
|---|---|
| override `1` / `true` | `1`, no probe |
| override `0` / `false` | `0`, no probe |
| any other non-empty override | `0`, no probe |
| `claude` not on `PATH` | `0` (manual banner survives) |
| probe exit 0, text contains `fishhawk-mcp-shim` | `1` |
| probe exit 0, other text | `0` |
| probe exit 0, empty text | `undetermined` |
| probe exit 1-123 (the CLI ran and answered no) | `0` |
| probe exit >= 124 (expired, could not start, launch failure, killed) | `undetermined`, the text is ignored |

#### Bounded registration probe (#4875)

An unbounded `claude mcp get fishhawk` used to run after `cmd_down`, so a hung CLI
left `reload` waiting forever with the backend already down. `cmd_reload` now probes
before its guards and its teardown, and hands a normalized state to `cmd_up` through
the unexported `_SHIM_REGISTERED_PRECOMPUTED` carrier, so a reload never probes after
the teardown. `cmd_up` reads and clears the carrier before its own `.env` load, and
uses only `0`, `1` or `undetermined`; anything else re-probes, so plain `up` still
probes, now bounded. `cmd_post_merge` inherits this through `cmd_reload`.

**Runner contract.** `_run_bounded_capture <secs> <grace> <cmd> [args...]`, always
inside `$( )`, prints the command's stdout only if it finished in time and returns:

| Return | Meaning |
|---|---|
| the command's status | a `rc=<digits>` line arrived on the status pipe in time |
| 124 | expired, or the status pipe gave EOF or an unexpected line; no output |
| 125 | the output file could not be created; the command never ran |
| 143 / 130 / 129 | TERM / INT / HUP reached the capture shell, after the same sweep |

The capture shell is the timer: it blocks in `read -t` on a coprocess pipe that a
small wrapper uses to report the command's status. No sleeper exists, so the normal
path sends no signal and its latency is the command's own. Expiry is authoritative,
because the status line is the only way to finish: a CLI that prints shim text and
exits 0 on TERM is still expired. On expiry the shell sends TERM, sleeps the grace,
sends KILL, and returns without waiting on the wrapper or the command. Worst case is
`secs + grace` (5s + 2s, constants set at file scope so the environment cannot change
them) plus two `ps` reads, and that holds even for a process that cannot be killed.
The command's stdin is `/dev/null`, its stderr is discarded and its stdout goes to a
private 0600 file removed in an `always` block; probe text is never printed or logged.

It is separate from `_run_with_timeout`, which only sends TERM and then waits on the
command, so a TERM-ignoring or unkillable `claude` would still hang the reload.

**Dependencies and fallbacks.** Identity comes from one `ps -A -o pid= -o ppid= -o
lstart=` table per signal round, and `$sysparams[pid]` from `zsh/system`. `pgrep` is
not used. A recorded pid must still have its recorded start time, a root must be this
shell's direct child, and a new pid must be a child of a verified survivor. A failed
or empty table read, or a missing `zsh/system`, signals nothing: the call stays
bounded and undetermined, and a hung CLI stays running with no caller fd. `lstart` is
not POSIX but is in macOS ps(1) and procps-ng ps(1); BusyBox `ps` lacks it (not
measured), which lands in that same fallback.

**Evidence, macOS (Darwin 27.0.0, zsh 5.9) and the Linux gate image (zsh 5.9,
procps-ng 4.0.2).** `setopt monitor` fails with no tty, so a background child keeps
the script's process group, and `kill -0 -- -<child>` fails: no isolated group exists,
and signalling the inherited one would hit the reload itself. The runner therefore
signals pids only, never a group. `read -t` on the coprocess pipe returned at once on
a status line, at the bound on a timeout, and at wrapper EOF, and a deferred trap
interrupted it promptly for TERM, INT and HUP.

**Residuals, stated not hidden.**

- Milliseconds pass between the table read and `kill`. `lstart` has 1s resolution, so
  a recycle within the same second would match, which needs a full PID wrap inside
  that second.
- A descendant that re-parents before the first table read, such as a double-forked
  daemon, escapes the sweep. It holds only the unlinked output file, no caller fd,
  and is deliberately not chased.
- A signal landing in the instant before `read` starts can delay handling up to the
  bound, which is still bounded and still cleans up.
- The production caller's `if` switches errexit off inside its substitution. Every
  fallible runner statement is still tested, so an untested caller gets the same
  statuses, but there a shell error mid-sweep is an errexit `exit`, which skips the
  `always` block and leaves the 0600 temp file.
- SIGKILL to the capture shell cannot be handled, and leaves the 0600 temp file and
  the wrapper tree. SIGTERM to the top-level reload alone kills only that shell,
  before the teardown; the capture subshell finishes on its own bound and cleans up.
- A refused reload now spends up to about 7s (normally about 1.6s) on the read-only
  probe. That is the cost of a slow probe never widening the window between the final
  guard scan and the teardown.
- A future CLI using another 1-123 status for a transient failure would read as not
  registered: the same fail-safe manual banner as before.
- `cmd_up`'s own unguarded `source .env` still aborts on a malformed `.env`, after the
  teardown, which is separate from the probe (#5046). `FISHHAWK_MCP_SHIM_REGISTERED=1`
  in `.env` skips the probe.

This supersedes the older "MCP server stale after rebuild" gotcha: once the shim
is registered (a one-time re-registration — re-point the harness's `fishhawk`
entry at `bin/fishhawk-mcp-shim`), a child rebuild swaps with no `/mcp` and the
reconnect nag is retired to the auto-swap note. **That retirement is not
unconditional (#2831).** A shim can stop swapping while looking healthy — a swap
whose gate never opens (the `initialize` response was never matched, or a
long-lived in-flight request never drains) previously deferred FOREVER in
silence, stranding the session on a binary that is no longer on disk. Three
things close that: the swap gate now PRESUMES a handshake it never matched once
the child has demonstrably served a result (recording `handshake_presumed`) and
REFUSES loudly when it genuinely cannot replay; every running shim publishes a
per-pid swap-state snapshot (`${TMPDIR:-/tmp}/fishhawk-mcp-shim/<pid>.json`)
readable via `bin/fishhawk-mcp-shim --status`, naming the child pid/path, both
hashes, how long the swap has been pending, the handshake status, in-flight
pressure with the oldest request's id and age, and `last_swap_outcome`; and
`scripts/dev up`/`reload` run a NON-FATAL stale-shim advisory built on `--status
--stale-only` (silent on both streams unless something is actually stale, every
degrade a silence), mirroring the stale-worktree warning. The `auto_swap` banner
correspondingly states the EXPECTATION plus the GitSHA check that confirms or
refutes it, rather than asserting the swap as fact. Residual, deliberate: a
legitimately long in-flight request (a 7200s heartbeat await) still defers a
swap indefinitely — force-orphaning it would be the worse defect — but the
deferral is now visible in the snapshot and on a rate-limited stderr line
instead of silent; and `FISHHAWK_MCP_SHIM_STATE_DIR` set out of `scripts/dev`'s
view disables the advisory (the state-dir coupling documented in
`backend/cmd/fishhawk-mcp-shim/README.md`).

### Schema-major banner (#1422, #2349)

A `.fishhawk/workflows.yaml` `version:` MAJOR bump (e.g. `0.7` → `1.0`) silently
breaks every `fishhawk_start_run` whose live stdio `fishhawk-mcp` is still the
stale pre-bump binary, because it validates the spec locally on its now-stale
embedded schema. **That is the UNREGISTERED-shim case (#2349).** Once the
ADR-060 `fishhawk-mcp-shim` is registered it hot-swaps the rebuilt child, so the
new major is expected to be live with no `/mcp` — the banner correspondingly
switches to the `schema_major_shim` body, which asks you to VERIFY
(`fishhawk_doctor` reporting `spec.valid: true`, or a version-returning call
reflecting the new GitSHA) rather than reconnect, states the swap as an
EXPECTATION not a fact (`scripts/dev` cannot observe the harness-owned shim),
and names `bin/fishhawk-mcp-shim --status` then `/mcp` when verification refutes
it. A rebuilt shim BINARY keeps the stern wording: a running shim holds its open
inode, so that needs a manual `/mcp` regardless.

The merge-aware diff can suppress the banner (the spec edit need not touch
fishhawk-mcp source). So `up`/`reload` ALSO read the pre-pull and post-pull spec
text (`git show 'HEAD@{1}:.fishhawk/workflows.yaml'` vs `HEAD:…`, each guarded
so a missing file / unresolvable reflog is empty-text-not-abort), compute
`_workflow_major_changed`, and pass it as `_select_mcp_banner`'s first
(highest-precedence) input — so a schema-major bump fires the distinct, louder
schema-major banner even on a plain `up` that rebuilt nothing, ahead of every
other kind. (`_decide_mcp_signal` still accepts the schema-major arg for its own
tests, but `cmd_up` now passes it `0` and lets `_select_mcp_banner` own the
schema-major precedence.) Same-major minor edits (`0.3` → `0.7`) and both-empty
stay quiet; one-side-present (first spec) fires conservatively.

**`scripts/dev` cannot probe the stdio MCP process** (the Claude Code harness
owns it — there is no HTTP endpoint to query its `git_sha`, so the
running-vs-on-disk liveness check of #1422's proposal 1 is not implementable
purely in `scripts/dev`), so the residual safety net is server-side: the MCP
server's local spec pre-parse annotates an unsupported-`/version`
`*spec.SchemaError` with a `run /mcp to reconnect` staleness hint
(`annotateStaleSpecError`), making even a missed banner self-diagnosing. The
schema-major signal + `annotateStaleSpecError` are locked by
`scripts/test-dev`'s
`_workflow_major_changed`/`_extract_workflow_version_major`/`_decide_mcp_signal`/`_select_mcp_banner`
assertions and the Go `TestAnnotateStaleSpecError` table.

### Readiness gate: listener identity (#965, nonce round-trip #1018)

A healthy `/healthz` plus a live spawned pid is not proof the spawn succeeded —
a stale daemon squatting on the port answers the gate while the fresh fishhawkd
dies on `bind: address already in use` (the reload false-success). `up`/`reload`
(a) preflight the fishhawkd port (from `FISHHAWKD_ADDR`, post-.env) before
spawning and fail loud naming any squatting pid + command, and (b) after the
gate prove the listener IS the spawned daemon by nonce round-trip: `up`
generates a per-spawn nonce (persisted to `.fishhawk/dev.nonce`), hands it to
the child as `FISHHAWKD_START_NONCE`, and `_verify_healthz_nonce` requires
`/healthz` to echo it back as `start_nonce` — surviving OS pid reuse, which the
older #965 pid comparison cannot. A mismatch or unreachable `/healthz` fails per
the #628 contract (expected-vs-actual nonce, log tail, exit 1); a body with no
`start_nonce` field (pre-nonce binary) degrades with a warning to the #965 pid
check (`_verify_listener_identity`).

`down` no longer returns success on a missing/stale pid file alone: every path
falls through to a port fallback (`_down_port_fallback`) where the nonce only
UPGRADES confidence, never blocks the #965 path — an exact `/healthz`
`start_nonce` match against `.fishhawk/dev.nonce` proves the listener is our
stale fishhawkd (kill TERM→KILL, reported as nonce-verified); ANY other outcome
(no nonce file, unreachable healthz, missing field, different nonce) degrades to
the comm-basename heuristic unchanged, which kills fishhawkd-named listeners but
only reports — never kills — a foreign process, with `down` exiting 1 rather
than claiming a clean shutdown. Both commands sweep numbered stray pid and nonce
files (`dev 2.pid`, `dev 2.nonce` …, #1623), `down` sources `.env` for port
parity with `up`, and every teardown path removes `.fishhawk/dev.nonce`. Hosts
without `lsof` degrade to the old behavior with a warning. The contract is
locked by `scripts/test-dev`'s real-listener (nc) squatter tests, one-shot
fake-`/healthz` responder tests (mismatch, pre-nonce degrade, down-fallback
ladder), and call-site body-greps.

### ZERR diagnostic trap (#631)

`up`/`reload` print a `up: starting` / `reload: starting` entry line first and
install a zsh `TRAPZERR` (ZERR) trap that, on any command aborting under `set
-e` in a non-tested context, prints `scripts/dev: command failed (exit <code>)
at line <file:line>` to stderr — using `${funcfiletrace[1]}` for the error-site
line, not the trap's own. So a top-level abort can never again exit 1 with zero
output. The trap is silent in normal operation (ZERR does not fire for
if/while/&&/||/! tested contexts). It is the permanent diagnostic for the
intermittent #631 abort, whose root cause it pinned on the first recurrence:
**`(( i++ ))` returns exit 1 when `i==0`** (post-increment yields the old value
`0`, and `(( 0 ))` is false), aborting the wait loop under `set -e` — fixed by
pre-increment `(( ++i ))`. When writing zsh under `set -e`, prefer `(( ++i ))` /
`i=$(( i + 1 ))` over `(( i++ ))`, and the `if [[ cond ]]; then x=1; fi` form
over `[[ cond ]] && x=1` (an assignment-RHS `&&` is a tested-context hazard).
`scripts/test-dev` guards both regressions.

## Live-run guard for reload / post-merge (E68.7 / [#2897](https://github.com/kuhlman-labs/fishhawk/issues/2897))

`scripts/dev reload` and `scripts/dev post-merge` restart fishhawkd. Before
#2897 they did so with **no check for live runs**: a runner mid-stage saw the
backend vanish, and a lost terminal upload left the stage stuck in `running` —
recoverable only via `POST /v0/runs/{id}/stages/{id}/reap-failure`. Both
commands now **REFUSE** while any `fishhawk-runner` process is live.

### Three helpers, one control

| Helper | Purity | Contract |
|---|---|---|
| `_parse_live_runs` | PURE (stdin → stdout) | reads `ps`-shaped `<pid> <argv…>` lines, prints one `<pid>\t<run-id>` record per live runner, de-duplicated on pid |
| `_scan_live_runs [fixture]` | IMPURE | runs `ps -axww -o pid=,args=` (or reads a pre-captured fixture file) and pipes it into the parser; returns **2** on a degrade |
| `_refuse_on_live_runs <force 0\|1> [fixture]` | the CONTROL | silent+0 on a clean scan, refusal+1 on a live scan, warning+0 with force, reason+0 on a degrade |

### The detection rule, and its lockholder.go lineage

`_parse_live_runs` mirrors `runnerIdentityMatches` in
`runner/cmd/fishhawk-runner/lockholder.go` **exactly**, and for the same reason.
The argv is split on whitespace and a record is emitted only when:

1. the **FIRST** argv token's basename — with any extension stripped — EQUALS
   `fishhawk-runner`; and
2. a token exactly equal to `--run-id` is found, whose **immediately following**
   token is taken as the id.

Substring containment is never sufficient and a later token naming the binary is
never sufficient. Without rule 1, `/bin/sleep fishhawk-runner --run-id abc` would
count, `grep fishhawk-runner` would count, and **every `post-merge` run under a
`ps | grep` pipeline would refuse itself**. `/tmp/fishhawk-runner-notes.txt` is
refused on the same basename boundary. The single-token `--run-id=<id>` form —
which no argv producer in this repo emits (`composeRunnerArgv` in
`backend/internal/mcpserver/run_stage.go`, `run_children.go`, and
`cli/cmd/fishhawk/runner.go` all emit two adjacent tokens) — is refused **as an
id**, not as a process.

A matching process whose `--run-id` token is absent or trailing **still counts as
live**, reported with an empty id field. A runner mid-stage is the hazard whether
or not its id can be read, so the fail-safe direction is to report it.

`-ww` is load-bearing: BSD `ps` truncates the argv column to the terminal width
unless widened (`-w` doubles it, a second `-w` removes the limit). A long
`run_children` / `drive_run` argv would otherwise hide the `--run-id` pair and
the guard would silently under-report.

### What the operator sees

On a live scan with no `--force`, on stderr, then exit 1:

```
error: refusing to tear down the local stack — 1 fishhawk-runner process(es) are live:
  run <run-id> (pid <pid>)
  a teardown makes a mid-conversation runner see the backend outage; a lost terminal upload strands
  the stage in 'running', recoverable only via POST /v0/runs/{id}/stages/{id}/reap-failure.
  wait for the run to settle, or re-run with --force to tear down anyway.
```

`--force` prints the same inventory as a `warning:` and proceeds. A record whose
id could not be read reads `pid <pid> (run id unreadable)`.

### Wiring, and why the ordering is load-bearing

- `cmd_reload` parses its own args for `--force` and **STRIPS** that token from
  what it forwards to `cmd_up` (which scans only for `--all` / `--start-deps` and
  has no meaning for `--force`), then calls the guard **before `cmd_down`** — so
  the refusal is structurally ahead of the stop. Its full order is the
  `--when-quiet` wait when requested (the host dispatcher paused throughout),
  the bounded registration probe (#4875), the report on fishhawkd's environment
  (#6682), the host dispatcher quiesce, a fresh live-run guard, a fresh
  restart-blocker guard, the check of `post-merge --expect` when it was given,
  then the teardown. The probe and the report run first so a slow one cannot
  widen the window between the final scan and the teardown.
- `cmd_post_merge` calls the guard at its top, after only the host dispatcher
  quiesce and before `git checkout main` / `git pull --ff-only` /
  `scripts/cleanup-merged`, so a refusal never leaves local git state
  half-advanced. It does NOT strip `--force`: it forwards it to `cmd_reload`,
  whose own re-scan is a cheap idempotent second check.
- **The host dispatcher quiesce precedes the scan (E88.3 / #4527).** The
  dispatcher is a runner SOURCE. Its in-flight tick re-checks the pause file
  before every marker POST, but a tick already past that check still spawns
  the runner for the marker it POSTed. Scanning first would let that runner
  appear after a clean scan, a race with a live spawner behind it. Pause,
  drain (wait for the process to exit) and only then scan, and the scan sees
  every runner the dispatcher will start. `scripts/test-dev` HD-r1 is the
  counterfactual: with the quiesce moved below the guards the scan is clean
  and the teardown runs while the fixture runner starts. A guard refusal
  after the quiesce restarts the dispatcher (`_host_dispatch_restore`).
- Every call site is written `if ! _refuse_on_live_runs …`, a TESTED context, so a
  deliberate refusal never fires the #631 `TRAPZERR` diagnostic.
- `up` and `down` are deliberately **NOT** guarded. `up` starts nothing and stops
  nothing, and `down` is the operator explicitly asking for a teardown — a guard
  there would refuse the very command you reach for to clean up. `down` does
  stop the host dispatcher first (a stop, not a guard), so the spawner stops
  before its backend.

### Residuals, stated not hidden

- **TOCTOU.** A runner that starts between the scan and the teardown is not
  caught. `cmd_reload` scans after its bounded registration probe, so the probe adds
  nothing to that window (#4875). `cmd_post_merge`'s second check via `cmd_reload`
  narrows the window to roughly the git pull, but does not eliminate it. The host
  dispatcher is stopped before the scan, so it is not a source inside the window;
  an operator verb (`fishhawk_dispatch_stage`, `fishhawk_drive_run`) still is.
  Eliminating it needs a lock the
  runner participates in, out of proportion to the hazard: the guard turns a
  silent collision into a rare one.
- **Fail-OPEN on a scan degrade.** No `ps`, or a non-zero `ps`, prints a one-line
  reason and PROCEEDS. Deliberate: `ps` is POSIX-ubiquitous, and wedging every
  post-merge on a host that cannot enumerate processes is worse than the window
  this closes. The degrade branch has its own test rather than being implicit.
- **Other users' processes.** `ps` shows them, so a colleague's runner on a shared
  host would also refuse this operator's post-merge. On the single-operator
  workstation this loop targets that is not a real case, and `--force` clears it.

### Tests

`scripts/test-dev` (run by `scripts/test verify` via `_verify_gate_harnesses`)
pins one behavioral test per named branch: `LR-a` the done-means negative (live
run → `cmd_reload` exits non-zero and the stubbed teardown's marker file is
**absent**), `LR-b` `--force`, `LR-c` clean scan, `LR-d` the degrade, `LR-e`
`--force` stripping, `LR-f` `cmd_post_merge` refusing before git/cleanup-merged
(each with its own marker), `LR-g` the clean-walk control, `LR-h` the
`_parse_live_runs` identity table including every near-miss above, `LR-h2`
de-duplication, `LR-h3` the long-argv `-ww` pin, `LR-i` the shipped `ps`
invocation, and `LR-j`/`LR-k` the tested-context and ordering pins.

The runner-side half of #2897 — the terminal-egress retry budget that makes a
`--force`d restart survivable — is in `runner/README.md`.

## Restart-blocker guard for reload / post-merge (E83.30 / [#3974](https://github.com/kuhlman-labs/fishhawk/issues/3974))

The live-run guard above protects a runner PROCESS. Three hazards have no runner
process and live inside fishhawkd itself:

- a **decomposition child whose `implement` stage is still `pending` /
  `awaiting_host_dispatch`** — `post-merge`'s `git pull` moves main under it,
  so its later dispatch fails `working_dir_diverged_from_base`. This is a
  POST-MERGE hazard only: a plain `reload` pulls nothing (#4077); and
- a **plan/implement review round a restart would LOSE** — since #4077 the boot
  sweep RE-DISPATCHES an eligible orphaned round (advisory, reviewer wired,
  under the depth cap, not superseded) against the same plan or head, so the
  daemon reports only a current-process round the next boot would NOT
  re-dispatch (e.g. a gating round), or a boot re-dispatch still settling; and
- a **head-of-line merge-queue merge THIS daemon has in flight**
  (`merge_in_flight`, stage `merge`; ADR-093 D8 /
  [#4298](https://github.com/kuhlman-labs/fishhawk/issues/4298)) — a restart
  interrupts the forge merge call, so the next boot must reconcile it and may
  hold it for the operator re-arm. A merging entry a PRIOR daemon left is not
  reported: the next boot reconciles it, and a restart loses nothing more.

The daemon owns every predicate, so the guard ASKS it:
`GET /v0/restart-blockers` (contract: `backend/internal/server/README.md`
§ "Restart blockers") returns `{items, scanned_runs, truncated}`, each item
`{run_id, reason, stage, parent_run_id?, …}` with no free text. A round an
EARLIER process dispatched and this one did not take over is not a blocker (the
boot sweep already re-dispatched or closed it). The scan also covers review rounds
on terminal runs inside a bounded lookback, and omits a round no verdict could
reach (`run_terminal`; ADR-140, #5047, contract in
`backend/internal/server/docs/crew.md` § "Restart blockers").

### Three functions, kept separately callable

| Function | Purity | Contract |
|---|---|---|
| `_parse_restart_blockers` | PURE (stdin → stdout) | body → one `<run_id>\t<reason>\t<stage>\t<parent_run_id>` record per item via whitespace-tolerant, order-independent zsh `=~` (no jq); returns **3** when there is no `items` array; an item missing `run_id`/`reason`, or non-object array content, becomes reason `unreadable` |
| `_fetch_restart_blockers [url]` | IMPURE | `curl -s --max-time 5` against `http://localhost:<_healthz_port>/v0/restart-blockers` (after a guarded `.env` source, inside its command-substitution subshell, so a `FISHHAWKD_ADDR` override applies); returns **2** when the request fails (refused / timeout / empty reply / curl absent), **4** with the status printed on a non-200 |
| `_refuse_on_restart_blockers <force 0\|1> [url] [context]` | the CONTROL | see the modes below; `context` is `reload` or `post-merge` (the default, strict) |
| `_reload_wait_until_quiet <interval> <timeout> [url]` | the `--when-quiet` wait | see "`reload --when-quiet`" below |

The query (`_fetch` + `_parse`) and the refusal are separate on purpose: the
relaxed `reload --when-quiet` (#4077) reuses the query without the refusal.

### Context: `reload` vs `post-merge` (#4077)

`cmd_post_merge` passes `post-merge` and refuses on every blocker, because its
`git pull` is what strands an undispatched child. `cmd_reload` passes `reload`
and IGNORES `undispatched_child` records (silently: a child-only answer is a
clean answer for reload). Every other reason refuses in both contexts. Since
`post-merge` ends with `cmd_reload`, its second check after the pull is the
reload-context one — the child hazard was already decided before the pull.

### Modes

| Condition | Result |
|---|---|
| no blocker | SILENT, proceed |
| `review_in_flight` or `merge_in_flight` (both contexts); `undispatched_child` (`post-merge` only) | refusal naming each run + reason and what `--force` breaks, exit 1; a `merge_in_flight` line reads "head-of-line queue merge in flight" and says the next boot must reconcile it and may hold it for the operator re-arm (`scripts/test-dev` RB-p) |
| only `undispatched_child`, `reload` context | SILENT, proceed |
| **`check_failed`** — a per-run stage/audit read error from a REACHABLE daemon | **REFUSES** like any blocker, naming the run and saying the daemon could not decide its state; `--force` overrides. Fail-CLOSED on purpose: an unreachable daemon has nothing in flight to orphan, but a reachable one that cannot decide must not risk orphaning work |
| an item the parser cannot read (`unreadable`) | REFUSES — the daemon said something blocks |
| any blocker + `--force` | the same inventory as a `warning:`, proceed |
| **HTTP 503** — a REACHABLE daemon could not decide (ADR-140 D7, [#5047](https://github.com/kuhlman-labs/fishhawk/issues/5047)) | **REFUSES** before any teardown or git step, saying the daemon could not decide and what `--force` breaks. The guard reads only the status, so every 503 on this route refuses: the generic `service_unavailable` scan failure, a repo-filter fault and an unconfigured repository. The body names no run; the cause is in fishhawkd's log |
| HTTP 503 + `--force` | the same answer as a `warning:` naming the risk, proceed. `--force` can orphan live work and leaves no durable record of the override ([#5076](https://github.com/kuhlman-labs/fishhawk/issues/5076)) |
| daemon unreachable, or curl absent | one-line reason, proceed (fail-OPEN) |
| any other non-200 | one-line reason naming `HTTP <status>`, proceed ([#5054](https://github.com/kuhlman-labs/fishhawk/issues/5054) tracks these); a **404** adds "the running daemon predates GET /v0/restart-blockers" |
| 200 with no `items` array | one-line reason, proceed |
| `truncated: true` | one warning line, `warning: the restart-blocker scan was truncated (run page or audit page cap reached) — runs and rounds past the cap were not checked`, then the verdict above. Either cap sets it: the 500-run state page, or a 500-row audit page whose oldest row is still inside the 24-hour lookback |

**The first `post-merge` after this lands hits the OLD daemon**, which answers
404 — the guard fails open with the hint above. At the time, that post-merge
also ran the already-loaded old `scripts/dev`; since #5224 a post-merge whose
pull changes `scripts/dev` re-execs the pulled copy instead.

### Wiring, scope and residuals

- Called as `if ! _refuse_on_restart_blockers …` (a TESTED context, #631) in
  `cmd_reload` right after the live-run guard, which itself follows the bounded
  registration probe (#4875), and **before `cmd_down`**, and in
  `cmd_post_merge` right after the live-run guard and **before `git checkout
  main`**. `post-merge` forwards `--force` to `cmd_reload`, which re-asks after
  the pull.
- **Daemon-wide scope.** The check covers every run the fishhawkd this
  checkout's `scripts/dev` manages can see, not only runs bound to this checkout.
  It over-refuses only for a child bound to ANOTHER checkout of the same daemon,
  which `--force` clears; under-refusing would orphan in-process review rounds
  and queue merges.
- **TOCTOU.** A blocker that appears between the check and the teardown is not
  caught — the same class as #2897. `post-merge`'s second check inside
  `cmd_reload` runs AFTER the pull, so a refusal there leaves main pulled.
  `--when-quiet` narrows the window (the order is the wait, the bounded registration
  probe, the host dispatcher quiesce, then both guards fresh, then the teardown)
  but does not close it.
- **Undecided 503 (ADR-140 D7).** One unreadable candidate, another tenant's
  included, makes the whole request a generic 503, so it can temporarily refuse
  reload for all callers without disclosing which run it was. No authentication or
  caching changes on this anonymous route; repeated-read capacity and shared
  availability ([#5057](https://github.com/kuhlman-labs/fishhawk/issues/5057),
  [#5058](https://github.com/kuhlman-labs/fishhawk/issues/5058)) are accepted
  residuals, and the route is not load-hardened.

### `reload --when-quiet` (#4077)

`scripts/dev reload --when-quiet` waits until a restart would orphan nothing,
then reloads. Each poll (`_reload_quiet_check`) runs `_scan_live_runs` and the
reload-context blocker query (`_fetch_restart_blockers` +
`_parse_restart_blockers`, `undispatched_child` ignored, so it waits on every
other reason, `merge_in_flight` included) and prints one
`reload --when-quiet: waiting on: <what> (<waited>s of <timeout>s)` line per
live poll; a quiet first poll prints nothing.

| Knob | Default | Meaning |
|---|---|---|
| `FISHHAWK_RELOAD_QUIET_INTERVAL` | `15` | seconds between polls (the last sleep is clipped to the remaining budget) |
| `FISHHAWK_RELOAD_QUIET_TIMEOUT` | `3600` | seconds of waiting before giving up |

- **Host dispatcher paused for the whole wait** (E88.3 / #4527). A running
  dispatcher is paused before the first poll, so it cannot keep starting the
  runners the wait is waiting out. An INT/TERM during the wait removes the
  pause file this command created (see "Host dispatcher" in the
  `scripts/dev` lifecycle section above).
- **Quiet** → falls through to the bounded registration probe (#4875), the host
  dispatcher quiesce, then the normal live-run and restart-blocker guards (a
  cheap fresh re-check, after the probe so the probe cannot widen the window),
  then the teardown.
- **Timeout** → `error: reload --when-quiet gave up after <N>s … still live:
  <what>`, exit 1, no teardown. The dispatcher is resumed: the pause file this
  command created is removed, and it keeps running.
- **Degrades count as quiet**: `ps` or curl unavailable, daemon unreachable, a
  non-200 other than 503 (404 = old daemon), a malformed body. The guards that run
  next print their own one-line degrade reasons.
- **An HTTP 503 is not quiet** (ADR-140 D7): the daemon answered and could not
  decide, so each such poll reports `undecided restart-blocker check (HTTP 503)`
  and the wait continues until the daemon can decide or the timeout gives up.
- **Usage errors, exit 2, BEFORE any check or teardown**: `--when-quiet` with
  `--force` (one waits for the guards, the other overrides them), or a knob
  that is not a positive integer. Without `--when-quiet` the knobs are not read.
- The one sleep goes through `_reload_quiet_sleep`, which the tests stub.

### Tests

`scripts/test-dev` RB cases drive the REAL guard through the REAL `cmd_reload` /
`cmd_post_merge` with a REAL curl against a one-shot `nc -l` responder
(REPO_ROOT at an empty temp dir, `FISHHAWKD_ADDR` at a free port, teardown legs
stubbed to marker files, the #2897 `_scan_live_runs` stubbed clean so a live
runner on the host cannot refuse first). They skip with a printed reason when
`nc`, `lsof` or `curl` is absent. RB-a refuses POST-MERGE on an undispatched
child before git (#4077); RB-b/n/h refuse reload (review, check_failed,
unreadable) with the marker absent; RB-o pins the reload context — a child-only
answer proceeds silently, a child next to a review round refuses on the review
round alone; RB-p refuses reload on `merge_in_flight` naming the run and the
"head-of-line queue merge in flight" text the generic unknown-reason arm does not
print, and its `--force` arm warns and proceeds; RB-c/n `--force` proceeds; RB-d/f/g/j fail open (unreachable, 404,
malformed, curl absent); RB-e is silent; RB-i warns naming both the run page and
the audit page cap; RB-l pins post-merge's refusal ahead of git/cleanup/reload.
RB-q (ADR-140 D7) refuses reload and post-merge on an HTTP 503 ahead of the
teardown and git, its `--force` arms reach them with the warning, and its controls
keep a 500 fail-open and keep `_reload_quiet_check` quiet on a 404, a 500, a
malformed 200 and an unreachable daemon. RB-k
parses `testdata/wire/restart_blockers.json` — the SAME golden the backend's
`TestRestartBlockers_EndToEnd_Golden` pins byte-for-byte — plus a table of
indented / reordered / malformed bodies. RB-m body-greps the call sites, their
order, each call site's context argument, the `--when-quiet` wait's position
ahead of both guards, and `--max-time 5` (pinned by grep only). The WQ cases
drive the real `cmd_reload --when-quiet` with `_scan_live_runs` /
`_fetch_restart_blockers` stubbed through per-call counter files and
`_reload_quiet_sleep` recording instead of sleeping: WQ-a waits through 3 live
polls then tears down, WQ-b waits on `review_in_flight` but never on a child
alone, WQ-c times out (exit 1, the clipped last sleep), WQ-d treats degrades as
quiet, WQ-e/f are the exit-2 usage errors with no scan and no teardown, and
WQ-g shows a plain reload never reads the knobs. RB-q's two `--when-quiet` rows use
the same stubs: the wait continues through a 503 and gives up on a persistent one
with no teardown. The existing LR and GC
harnesses stub `_refuse_on_restart_blockers` so they never query the host
daemon.

The delimited #4875 section holds the bounded-probe rows, with PATH fully replaced so
the real `claude` can never run, and only synthetic `.env` files under a temp
`REPO_ROOT`. By default a row uses a 3 second probe bound (`SRP_BOUND`), because many also
check what the hanging stub did after it started; at 1 second a stub that started late
failed the row (#6605). The `PURE-*` rows pin the classifier, all 24 `_select_mcp_banner`
combinations, the banner bodies, `_normalize_shim_state` and the file-scope bounds.
The `SRP-*` rows drive the real runner in a real `$( )`, one per failure mode:
TERM-ignoring trees, exit 0 on TERM, launch failures, unusable `ps` tables, recycled
identities, signals, and the real `TRAPZERR` under errexit (SRP-z). SRP-c's clean-TERM
fixture ignores TERM in its holder process, so its outcome cannot depend on the order
the sweep signals the stub and that descendant. SRP-c2 forces both orders through a
test-only wrapper around the real `_probe_tree_signal`, which signals only ids the
production walker tracked and leaves the KILL walk untouched, against the repaired
fixture and, as a negative control, the original, which must lose its marker when the
descendant is signalled first. The `RLP-*` rows
drive the real `cmd_reload`: the order against a shared marker file, `.env` handling,
refusals with no teardown (RLP-g, RLP-h) and, through real `cmd_up`, the banner and a
probe count of exactly one (RLP-i to RLP-l). HERM-a records that the LR, RB and WQ
harnesses reach `cmd_reload` at their temp `REPO_ROOT` and never call a logging
`claude` on PATH.

## Go build-cache bound (E83.20 / [#3901](https://github.com/kuhlman-labs/fishhawk/issues/3901))

**Why the host cache grows without bound.** Without `-trimpath`, cmd/go hashes
the package DIRECTORY into every compile action ID (go1.25.6
`src/cmd/go/internal/work/exec.go` `buildActionID`: `fmt.Fprintf(h, "dir %s\n",
p.Dir)`). Every run builds in a fresh per-run worktree path
(`.git/fishhawk-worktrees/run-<id>`), so every workspace package compiles to NEW
cache entries each run; the standard library and module-cache dependencies are
still shared. A two-path planning experiment against one fresh shared GOCACHE
added 18 entries for the second path without `-trimpath` and 2 with it. Go's own
trim evicts only entries unused for 5 days, so the host cache reached 531 GB.
`-trimpath` is adopted for runner-spawned agents (#4180). Its original blocker —
about 30 test files anchoring fixtures on `runtime.Caller(0)`, whose file name
`-trimpath` makes module-relative — was removed by #4179: every test package now
anchors on an init-captured `pkgSrcDir`, and `backend/internal/testanchor` fails
verify on any new file-bound `runtime.Caller`. `runner/internal/agentenv.Env`
now merges `-trimpath` into the `GOFLAGS` of every agent spawn (plan, implement,
review, the verify-fix and base-rebase re-invokes, the conflict-resolution
pass), so N implement stages at one base share compile entries. The acceptance
agent (`acceptenv`) and the runner-driven committed-tree verify gate do NOT get
it. An agent's OWN `scripts/test single` / `go test` run does inherit it: it
runs under the agent's env, and the container projection of the gate env
(`gateiso.containerGoflags`) keeps a bare `-trimpath`. So "`scripts/test`
unchanged" holds for the gate and for `scripts/test`'s own logic, not for the
env an agent runs it under. The patch-coverage loop's `-coverpkg` set differs per
diff, so those builds miss regardless of path; and the container gate already
builds at a fixed `/work` in a per-process volume removed at exit.
`scripts/dev gocache --trim` stays as the backstop for everything `-trimpath`
does not cover (the verify gate, acceptance, operator builds).

**Scratch and overseer worktrees.** A worktree you create yourself runs no
`agentenv`, so its builds hash the path as before. Get the same sharing with
`export GOFLAGS=-trimpath` in the session env, or `go env -w GOFLAGS=-trimpath`
for a persistent default. An env-var `GOFLAGS` overrides the env-file value
entirely (`go help environment`), so do not set both expecting a merge. Under
`-trimpath` recorded file names are module-relative, which matters for delve
(`runner/README.md` § "Agent builds use -trimpath").

**The trim (`_gocache_trim`).** It reproduces cmd/go's own `DiskCache.Trim`
(`src/cmd/go/internal/cache/cache.go`): delete the `<2hex>/<hash>-a` / `-d`
entries (files, and `-d` executable-entry DIRECTORIES) whose mtime is older than
`floor + 1 h`, and nothing else — `README`, `trim.txt`, `testexpire.txt`, `fuzz/`
and any non-entry name are never touched. The extra hour is Go's
`mtimeInterval`: cmd/go refreshes an entry's mtime when it uses it, but only when
the stored mtime is more than an hour stale (`markUsed`), so an entry older than
`floor + 1 h` is one no build has used for at least `floor` hours. That is what
makes it safe beside a live build, exactly as Go's own Trim (which runs unlocked
at the end of ordinary go commands) is; files go through `find … -delete`, which
re-checks each entry immediately before its unlink. The residual race is the one
Go already accepts: an entry older than the cutoff looked up in the same instant
it is unlinked.

**Why not `go clean -cache`, a rename, or a lock.** A full clear deletes entries
a live build is about to read — the #3901 incident: a clear that passed its "no
runner is live" check at 14:24:24 broke run `26ede2f1`, dispatched at 14:24:25,
with `could not load export data: open …/go-build/e5/e5470b5b…-d: no such file
or directory`. A rename or symlink swap does NOT keep in-flight builds consistent
either: `DiskCache.fileName` re-joins the cache dir on every access, so an
in-flight build reads through the new, empty directory and hits the same ENOENT.
A lock that dispatch respects would not cover the agents' own host `go test` /
`golangci-lint`, which take no lock. The age floor is the primitive that protects
in-flight work; the liveness guard is defense in depth.

**The guard (`_gocache_live_guard`), FAIL-CLOSED.** Every trim first scans for
live `fishhawk-runner` processes (the #2897 `_scan_live_runs`) and live Go
toolchain processes (`_scan_live_go` / pure `_parse_live_go`: argv[0] basename
exactly `go` or `golangci-lint`, a `*.test` binary, or argv[0] under
`/pkg/tool/`; never a substring or later token, so `grep go`, `gopls` and
`/bin/sleep go` do not count). Any live process → the trim is refused, naming
every pid (and run id). A scan DEGRADE (ps absent or failing) also refuses —
the deliberate inversion of the reload guard's fail-open, because skipping a
trim costs nothing urgent and deleting under a live build costs a misreported
stage. `--force` never bypasses it. The scan is a sample: a build that starts a
second after it is not seen, and the age floor is what makes that harmless (a
new build only touches fresh entries or refreshes old ones). The trim also
refuses a directory whose `README` lacks Go's marker sentence (`cached build
artifacts from the Go build system`). A `scripts/dev` that a test sourced, or one
in a repository without a `go.work`, trims only a cache below the temp directory
(`_gocache_trim_allowed`, GC-n), so not the usual one of the host.

**Knobs** (`.env`, documented in `.env.example`):

- `FISHHAWK_GOCACHE_MAX_GB` (default `50`) — the threshold for the SIZE-GATED
  paths (the `up` advisory, the `sweep` step, the `post-merge` auto-trim); `0`
  disables them. An invalid value warns and uses the default: it only decides
  WHETHER those paths act, never what a trim deletes.
- `FISHHAWK_GOCACHE_TRIM_HOURS` (default `6`, minimum `2`) — the floor. It FAILS
  CLOSED: an empty, non-numeric, non-positive, fractional, sub-minimum or
  over-six-digit value makes EVERY trim refuse with `gocache_floor_invalid` and
  is never replaced by a default or by "trim everything".

**The documented bound.** After a trim the cache holds the entries used in the
last `floor + 1` hours plus whatever a live process is touching. At the single
observed production rate (16 GB about 7 h after the 2026-10-08 clear, two
concurrent implements, ≈2.3 GB/h) the default floor keeps ≈16 GB plus the
stdlib/dependency working set — under the 50 GB threshold. A faster rate raises
the post-trim size proportionally.

**Surfaces.**

- `scripts/dev gocache [--trim] [--dry-run]` — status: dir, EXACT size (a full
  `du`, announced first with `measuring <dir> (exact du; may take a while on a
  large cache)`), threshold, floor and an over/under verdict. `--trim` runs the
  guarded trim REGARDLESS of the threshold (the explicit request is the consent)
  and exits 1 on a refusal; `--dry-run` counts what it would remove. An
  unresolvable cache (`GOCACHE=off`, `GOCACHEPROG` set, a non-absolute or missing
  directory, `go` absent with `GOCACHE` unset) prints a `skipping` line and exits 0.
- `sweep` — the size-gated step above, measured by the SAMPLED estimate (no full
  `du` walk).
- `post-merge` — `_gocache_maintain || true` runs AFTER the live-run refusal,
  the pull and `cleanup-merged`, and before the issue check and `reload`. Past
  the threshold it runs the guarded trim; a refusal prints an advisory and the
  walk continues. When it landed, the step first fired on the post-merge AFTER
  the one that pulled it, because `post-merge` then kept running the old
  `scripts/dev`; since #5224 a pulled `scripts/dev` is re-executed in the same
  walk.
- `up` — `_warn_gocache_size || true` after the `.env` load: a non-fatal stderr
  advisory past the threshold (sampled estimate), silent otherwise.

**Sampled estimate (`_gocache_estimate_kb`).** One `du -sk` over the 16
subdirectories `00, 10, …, f0`, times 16. cmd/go files each entry under the
first byte of its hash (`DiskCache.fileName`), so entries spread uniformly over
the 256 subdirectories and `up`/`post-merge`/`sweep` never walk a
multi-hundred-GB cache.

**Runner classification.** The same incident's failure was recorded as category
A (an agent failure). `isVerifyInfraFailure` now recognises a vanished cache entry
(`[0-9a-f]{2}/[0-9a-f]{64}-[ad]: no such file or directory`), so such a verify is
re-run once in place and, if it persists, classified category C; the backend's
`infra_flake` delegation condition mirrors it. Long-form:
`runner/cmd/fishhawk-runner/README.md`.

**Residuals.** The ps scan is a sample (above), and the one race Go itself
accepts remains (an over-age entry looked up as it is unlinked). The trim only
bounds the HOST cache: the container gate's cache volume is per-process and
removed at exit, so it is out of scope. A run whose stage hits a vanished entry
anyway is reclassified, not prevented (next paragraph's matcher).

### Tests

`scripts/test-dev` GC-a … GC-l drive every surface against a FIXTURE cache
(`GOCACHE` pointed at a temp dir holding Go's README marker, a 10-day-old entry
file and `-d` directory, a fresh entry, a boundary entry at floor + 0.5 h, and
aged non-entry files) with the scanners and the estimate stubbed in a subshell,
and assert which files survive plus the exit code and stderr: trim selectivity
(GC-a), the live-runner / live-Go / degrade / missing-marker refusals (GC-b … e),
the `_parse_live_go` table (GC-f), the sweep step (GC-g), the `up` advisory
(GC-h), post-merge ordering and non-fatality including a live runner refusing
BEFORE any trim is attempted (GC-i), knob validation including the fail-closed
floor (GC-j), wiring body-greps (GC-k), and a REAL `fishhawk-runner`-named
process found by the real `_scan_live_runs` (GC-l, skipped only when `ps` is
absent). The file sets `FISHHAWK_GOCACHE_MAX_GB=0` at the top so the older
`up`/`sweep`/`post-merge` fixtures never touch the host cache.

## Local k8s ergonomics (ADR-034 / [#852](https://github.com/kuhlman-labs/fishhawk/issues/852))

`scripts/dev k8s` / `scripts/dev k8s-down` (thin Makefile aliases
`make k8s-up` / `make k8s-down`) — one-command bring-up/teardown of the
Helm chart on Docker Desktop's Kubernetes.

`cmd_k8s_up`:

- Installs a function-scoped `trap '_k8s_up_cleanup' EXIT` first thing
  (fires on normal return AND on every `exit 1` leg — verified on zsh
  5.9, pinned behaviourally by `scripts/test-dev` D1), which deletes the
  retained node-debug pods and any leftover image tarball.
- Detects the image-store provisioner BEFORE the docker build
  (`_k8s_image_store_shared` over `kubectl get nodes -o name`: `shared`
  for `node/docker-desktop`, `isolated` for a kind-style
  `*-control-plane`/`*-worker` list, `unknown` otherwise) and FAILS
  CLOSED on `unknown` — it cannot tell whether the image it is about to
  build will ever reach the kubelet (#3344, the #2917 fail-fast
  discipline). `FISHHAWK_K8S_SKIP_IDENTITY=1` downgrades that to a
  warning.
- Builds the fishhawkd image into the host Docker daemon as
  `ghcr.io/kuhlman-labs/fishhawkd:dev-local`. ONE `build_sha`
  (`_dev_git_sha`) feeds both `--build-arg GIT_SHA=` and the identity
  gate below.
- On the `isolated` provisioner, loads the image into every node via
  `_k8s_load_image`: ONE hoisted `docker save`, then per node a
  privileged node-debug pod (`kubectl debug node/<n> --profile=sysadmin
  --image=debian:12-slim`, glibc so it can exec the node's own `ctr`),
  `kubectl wait`, `kubectl cp`, `ctr -n k8s.io images import`. The pod
  is RETAINED on success (the identity resolver reads the node's content
  store through it; the EXIT trap deletes it) and deleted on every
  failure after it exists; the tarball is removed on every path by the
  loader's `always` block. Never a registry push (#2918). `shared`
  prints `no load needed`.
- `helm upgrade --install`s the chart with `values-local.yaml` plus
  `--set image.tag=dev-local --set image.pullPolicy=IfNotPresent`
  (overriding values-local's `main`/`Always` so the local build is
  used), then `kubectl rollout restart deployment/fishhawk`
  unconditionally — an unchanged rendered manifest triggers no rollout,
  so a rebuilt image would otherwise never be scheduled.
- Waits for the rollout, then opens a
  `kubectl port-forward svc/fishhawk <host>:8080` and gates on `/healthz`
  via the same `_await_healthz` poll `cmd_up` uses — the authoritative
  readiness signal, since the in-cluster migrate Job runs as a
  `post-install` hook and rollout-status can go green before it
  finishes.
- Fails loud on a stuck rollout or `/healthz` timeout: kubectl
  pods + logs tail to stderr, non-zero exit.
- Sources `.env` first (mirroring `cmd_up` / `cmd_preview`), so the port
  overrides below can live there.
- Logs the fishhawkd forward to `logs/k8s-pf.log` rather than
  `/dev/null`: `kubectl port-forward` writes its `bind: address already
  in use` failure there, which is the log tail the post-gate
  `_verify_listener_identity` check prints (#965, now also on the k8s
  path — a healthy `/healthz` through a DEAD forward is proof of
  nothing, since a squatter that raced in after the preflight answers
  the same gate).
- After the listener identity check, runs the fail-closed IMAGE
  identity gate `_verify_k8s_image_identity <url> <build_sha> <ref>
  <provisioner>` — see the next section — and tears the forward down +
  exits 1 on any refusal. `FISHHAWK_K8S_SKIP_IDENTITY=1` (the ONLY
  hatch; exactly the value `1`) skips it with a loud stderr warning.

### Image identity + provisioner detection (E69.8 / [#3344](https://github.com/kuhlman-labs/fishhawk/issues/3344))

Docker Desktop's kind-based provisioner (node `desktop-control-plane`)
runs its own containerd that the host daemon cannot see, so a `docker
build` never reaches the kubelet and `IfNotPresent` reuses whatever
`dev-local` the node already holds — a green bring-up serving a STALE
image. `_verify_k8s_image_identity` returns 0 ONLY when BOTH checks
match, 1 otherwise; there is no rc=2 warn-and-continue code (pinned
by a body-grep):

- PRIMARY — CONFIG digest: the built image's config digest equals the
  NEWEST fishhawkd pod's config digest
  (`--sort-by=.metadata.creationTimestamp`, `{.items[-1:]}`, so a
  still-Terminating pre-restart pod is never sampled). **NOT `docker
  image inspect --format '{{.Id}}'`** — on a containerd image store that
  prints the OCI INDEX digest, not a config digest, so comparing it
  against the kubelet's config digest false-alarmed 'STALE image' on
  every correctly-loaded fresh build
  ([#3530](https://github.com/kuhlman-labs/fishhawk/issues/3530)). The
  BUILT side is resolved by `_k8s_local_config_digest`, which reads the
  `docker save` tarball's `manifest.json` `Config` entry (the config
  blob named directly, on BOTH the containerd store and the classic
  graph driver). The RUNNING side is resolved by
  `_k8s_resolve_running_image_id`: an `id:` form (a kubelet bare imageID
  already IS a config digest) tags directly; a `repo-digest:` form
  resolves via `_k8s_local_config_digest <repo>@<digest>` on `shared`
  (again NOT `docker image inspect <repo>@<digest>` — the same #3530
  defect one hop over) or `ctr -n k8s.io content get` through the
  retained debug pod on `isolated` (an OCI index costs exactly one extra
  hop; no retained pod is a refusal, never a pass). Both resolvers emit
  the SAME `config:sha256:<hex>` tagged token, so the gate compares like
  with like and REFUSES a cross-kind comparison rather than misreporting
  it as staleness; operator-facing text strips the tag and shows bare
  `sha256:…` values.
- SECONDARY — `/healthz` `git_sha` equals `build_sha`. Two dirty builds
  at one commit share the same `-dirty` SHA and only the config digest
  tells them apart — why the config digest is primary.
- Each fail-closed branch carries a DISTINCT reason literal (`identity:
  local image id unresolved` / `pod reports no imageID` / `running
  image id unresolved` / `digest kind mismatch` / `image id mismatch` /
  `build sha unknown` / `/healthz unreachable` / `/healthz carries no
  git_sha` / `git_sha mismatch`) plus the skip-knob pointer, so a test
  pins WHICH branch fired and a deleted early return that falls through
  to a later mismatch still reddens. The `image id mismatch` detail now
  reports that identity COULD NOT BE VERIFIED — a stale image is ONE
  hypothesis alongside a digest-kind/resolution problem — rather than
  asserting staleness as established fact.

Helper inventory (all pure helpers always exit 0 and are
command-substitution safe, the `_k8s_pf_port` rule):

| Helper | Role |
|---|---|
| `_k8s_image_store_shared <nodes>` | `shared` / `isolated` / `unknown` from `kubectl get nodes -o name` output |
| `_k8s_node_names <nodes>` | strips `node/`, one name per line |
| `_k8s_identity_skipped` | `FISHHAWK_K8S_SKIP_IDENTITY == 1` (the single hatch) |
| `_k8s_normalise_image_id <raw>` | `id:sha256:…` / `repo-digest:sha256:…` / `unrecognised:<raw>` after stripping `docker://`, `docker-pullable://`, `containerd://` |
| `_k8s_config_digest_from_manifest <json>` | config digest from a manifest, `index:<first NON-ATTESTATION manifest digest>` from an OCI index (skips buildx attestation / `architecture:unknown` entries so a stock buildx index can't return the attestation entry's digest, #3530), nothing otherwise — grep/sed only; its comment names the compact-single-object assumption |
| `_k8s_config_digest_from_save_manifest <json>` | config digest from a `docker save` tarball's top-level `manifest.json` `Config` entry (handles both the containerd `blobs/sha256/<hex>` and classic `<hex>.json` shapes; requires EXACTLY ONE `Config` — zero/many print nothing), grep/sed only (#3530) |
| `_k8s_local_config_digest <ref>` | BUILT-side config digest as `config:sha256:<hex>`, via a ref-keyed cache (populated by `_k8s_load_image`) else a `docker save` + `manifest.json` parse; three distinct fail-closed refusals (save non-zero, no `manifest.json`, unreadable/ambiguous Config) (#3530) |
| `_k8s_node_ctr <pod> <args…>` | the node's `ctr` through a debug pod (`/host/usr/local/bin/ctr --address /host/run/containerd/containerd.sock -n k8s.io`) |
| `_k8s_debug_pod_start <node>` | creates + waits for the debug pod; STDOUT IS THE POD NAME ONLY (every inner kubectl's stdout is captured or sent to stderr — `kubectl wait` prints `condition met` on stdout) |
| `_k8s_debug_pod_delete <pod>` | `kubectl delete pod --wait=false`, always 0 |
| `_k8s_load_image_into_node <tar> <node> [ref]` | debug → wait → cp → import; retains the pod on success |
| `_k8s_load_image <ref> <node…>` | one `docker save`, per-node import, tarball removed by `always` |
| `_k8s_up_cleanup` | EXIT-trap sweep of `K8S_DEBUG_PODS` + `K8S_IMAGE_TAR` + the `K8S_LOCAL_CONFIG_DIGEST` ref-keyed cache |
| `_k8s_resolve_running_image_id <raw> <prov>` | kubelet imageID → `config:sha256:<hex>` (tagged), or 1 naming why; the `shared` repo-digest hop delegates to `_k8s_local_config_digest`, NOT `docker image inspect` (#3530) |
| `_k8s_identity_fail <reason> <detail>` | the one-line refusal format |
| `_verify_k8s_image_identity <url> <sha> <ref> <prov>` | the gate |

`scripts/test-dev` section 9b-quinquies covers it without a cluster
(PATH stubs for `docker`/`kubectl`/`helm` recording `<tool> $*`, plus
the one-shot `/healthz` responder): A1–A4 pure tables (provisioner,
node names, normaliser, manifest parser including the not-a-layer-digest
and index cases, skip predicate exactness), plus A3-bis/ter/quater
(#3530): the `_k8s_config_digest_from_save_manifest` table (both store
shapes → the config digest; two-Config/zero-Config/non-64hex/empty →
nothing), the `_k8s_config_digest_from_manifest` index walk skipping a
buildx ATTESTATION-first entry to return the linux/arm64 manifest digest
(and an attestation-only index → nothing — the counterfactual vehicle
for the skip), and `_k8s_resolve_running_image_id` tagging a bare
imageID `config:sha256:<hex>`; plus two setup-step sanity checks (#3445)
confirming the `noconfig.json` and `index.json` fixtures genuinely route
to the branches B14–B18 below rely on. B0 pins the ref-keyed
`K8S_LOCAL_CONFIG_DIGEST` cache (approval-condition 2: a matching ref
hits, a different ref misses and re-saves, never returning the cached
digest). B1–B24 the gate, one named case per fail-closed branch with the
branch literal AND the absence of the later mismatch literals asserted.
The BUILT side is now resolved through `docker save` (#3530), so the
docker stub's `save … -o <path>` arm delivers a `STUB_SAVE_TAR` fixture
tarball (built once with `tar -cf` over a temp `manifest.json`) and honours
`STUB_SAVE_RC` (every save, the local-ref BUILT-side resolve — B13/B21)
and `STUB_SAVE_DIGEST_RC` (ONLY `docker save <repo>@sha256:…`, the
shared-provisioner digest resolve — B18, distinct from the local-ref
save). `STUB_CONTENT_FAIL_AT=<n>` fails the n-th `ctr content get` (B14
the first fetch, B15 the index-hop fetch). New cases: B19 the #3530
REGRESSION case (built image is a multi-platform index whose
`.Id` is the INDEX digest while the kubelet reports the BARE CONFIG
digest — the gate resolves the built side via `docker save` and returns 0,
RED on the pre-fix `.Id` comparison); B20 a genuine config-digest
mismatch → `image id mismatch` with the softened could-not-verify detail
(no staleness-as-fact); B21 a local `docker save` failure (the stub still
delivers a differing-config fixture so the rc guard alone catches it) →
`local image id unresolved`; B22 an ambiguous two-`Config` save manifest
→ same branch; B23 a manifest-less save tarball → same branch; B24 a
forged config-vs-index kind disagreement → `digest kind mismatch` and NOT
`image id mismatch`; B10 the shared repo-digest hop resolving through
`docker save <repo>@<digest>` (asserted recorded, and NOT `docker image
inspect`). B16 seeds a manifest with no `config` key (the no-config-digest
branch) and B17 nests `index.json` as its own second-hop response (the
same branch via true index self-nesting, exactly 2 content gets, no
third hop); C1–C6 the loader (`docker save` recorded EXACTLY once
across two nodes — the isolated path's config-digest cache reuses that
tarball so the count stays at one, while the shared path performs ONE
new save at gate time — debug→wait→cp→import order, pods retained with
clean names — the stub's `wait` prints a realistic `pod/<name> condition
met` on stdout so a dropped redirect reddens — tarball removed, and
each of import/debug-parse/save/wait/cp failures with its
delete-or-no-delete expectation); D1–D4 `cmd_k8s_up` end to end (load
before helm + EXIT-trap pod delete after the stubbed helm failure; no
save on `docker-desktop`; unknown refuses BEFORE `docker build`; the
skip knob continues with a warning); E body-grep ordering pins
including NO `return 2`, plus (#3445) an awk-range extraction from the
`if ! _verify_k8s_image_identity` line to ITS OWN closing `fi` (never
a fixed `-A4`, which would bleed into the sibling
`_verify_listener_identity` leg's identical kill/rm/exit shape a few
lines above) pinning that leg's port-forward kill, pid-file removal
and `exit 1`. Residual, stated honestly: the load and resolve paths
are stub-tested in-loop and cluster-verified only by the operator walk
on a real kind-provisioner host.

### Overridable host ports (E69.6 / [#2917](https://github.com/kuhlman-labs/fishhawk/issues/2917))

All three forwarded HOST ports are overridable; the in-cluster side is
chart-owned and never moves.

| Variable | Getter | Default |
|---|---|---|
| `FISHHAWK_K8S_PF_PORT` | `_k8s_pf_port` | `8080` |
| `FISHHAWK_K8S_JAEGER_UI_PORT` | `_k8s_jaeger_ui_port` | `16686` |
| `FISHHAWK_K8S_JAEGER_OTLP_PORT` | `_k8s_jaeger_otlp_port` | `4318` |

**EMPTY MEANS DEFAULT.** Each getter is a bare `${VAR:-default}`, the
same derivation as `_healthz_port` / `_preview_port` / `_tls_port`, so
an empty value is indistinguishable from unset and resolves to the
default — `FISHHAWK_K8S_PF_PORT=` in `.env` is inert, not an empty
port. That is also why "empty" is NOT a rejection mode of the
validator: the getter can never hand it one.

The getters are pure and TOTAL (no cluster access, no `_die`, always
exit 0) so `scripts/test-dev` can assert them in a command
substitution — and deliberately NOT self-validating, because a `_die`
inside a `$( )` exits only the subshell and yields an EMPTY string,
which would then be substituted straight into the `kubectl` argument.
Validation is therefore a separate, directly-called predicate,
`_k8s_validate_port <var-name> <value>`: it returns 0 for a decimal
integer in `1..65535` and otherwise prints a one-line stderr diagnostic
naming the variable, the offending value and the accepted range, then
returns 1 (it never exits, so callers use an `if !` tested context per
the #631 discipline). Rejected: non-numeric (`abc`), partially numeric
(`80a`), negative, `0`, and anything `> 65535`.

Before the docker build, `cmd_k8s_up` preflights the fishhawkd port via
the shared `_preflight_port_free` (see below) and aborts on a
collision — in seconds, rather than after a multi-minute image build
and a misleading 60s `/healthz` timeout, which is the failure shape
#2917 reports.

**Caveat, printed at the point of use.** `values-local.yaml` pins
`config.oauthCallbackUrl` to
`http://localhost:8080/v0/auth/github/callback`, so a non-default
`FISHHAWK_K8S_PF_PORT` needs a matching `--set` for OAuth sign-in to
complete. `cmd_k8s_up` prints the exact line when the resolved port is
not 8080; it does NOT auto-pass the override, which would couple
`scripts/dev` to the chart's value surface.

### Shared port preflight (`_preflight_port_free`)

The #965 pre-spawn squatter check that was inline in `cmd_up` is now a
shared helper both `cmd_up` and `cmd_k8s_up` compose (E69.6 extracted
it rather than reimplementing the detection). It reuses
`_port_listeners`; `cmd_up`'s operator-facing text is unchanged — the
remediation suffix and the lsof degrade warning are passed in by the
caller verbatim. Contract:

- **lsof absent** → print the caller's degrade warning, return 0. Never
  fatal; on such a host the port is simply unguarded.
- **port free** → return 0, silent.
- **port squatted** → set `PREFLIGHT_SQUATTER_DESC` to the
  `pid N (comm) ` roster and return 1. With a NON-EMPTY remediation
  argument it also prints the composed fatal line
  (`error: port N already has a listener: <roster><remediation>`); with
  an EMPTY one it prints nothing and the caller composes its own
  message from `PREFLIGHT_SQUATTER_DESC` — the warn-and-skip shape,
  where an `error:` prefix would lie.

### Jaeger port-forward

When the dev-only in-cluster Jaeger is present (`values-local.yaml`
enables `jaeger.enabled`), `cmd_k8s_up` opens a second
`kubectl port-forward svc/fishhawk-jaeger <ui>:16686 <otlp>:4318` AFTER
the `/healthz` gate — Service-guarded, so a jaeger-disabled override is
a clean skip; pid tracked in `.fishhawk/k8s-jaeger-pf.pid` — so the
host-spawned runner can emit spans to the OTLP port and the operator
can view the Jaeger UI on the UI port. Both host ports come from
`_k8s_jaeger_ui_port` / `_k8s_jaeger_otlp_port` and are validated and
preflighted like the fishhawkd one; the trailing endpoint lines and the
`OTEL_EXPORTER_OTLP_ENDPOINT` hint interpolate the RESOLVED ports, so
the printed guidance can never disagree with the live forward.

The whole refusal decision — and only the refusal decision — lives in
`_k8s_jaeger_decide <ui> <otlp>` (0 = forward it, 1 = skip it); the
endpoint lines live in `_k8s_jaeger_endpoints`, reachable ONLY from
that success branch, so a forward that was not opened can never be
advertised as live. Both are pure with respect to the cluster, so
`scripts/test-dev` drives the same composition `cmd_k8s_up` does.

`_k8s_jaeger_decide` refuses on either of two conditions:

- **The two host ports resolve to the SAME value.** The per-port
  preflights cannot see this — each asks only "is port N free?", and
  one free port answers yes twice — yet `kubectl port-forward
  svc/fishhawk-jaeger 9000:16686 9000:4318` binds the first mapping and
  fails the second. Refused up front by `_k8s_ports_distinct`, which
  names both variables and the shared value. It SHORT-CIRCUITS ahead of
  the preflights: nothing holds the port, so an "already has a
  listener" line here would be a false diagnosis.
- **Either port is squatted**, reported per-port from
  `PREFLIGHT_SQUATTER_DESC`.

A Jaeger port colliding with the FISHHAWKD forward port needs no third
check: that forward is already listening by then, so the preflight
reports it as an ordinary squatter (naming the kubectl pid).

**Collision policy DIVERGES from the fishhawkd leg, by design
(operator-ratified, #2917).** A squatted fishhawkd port is FATAL —
fishhawkd is unreachable without that forward. Either Jaeger refusal
above instead prints a warning naming the offending port(s) and the
override variable(s), SKIPS the Jaeger forward, and leaves the
command's exit code **0** with fishhawkd healthy and usable: this leg
runs only after the `/healthz` gate has already passed, so aborting
here would tear down a working stack over an OPTIONAL tracing forward.
`scripts/test-dev` carries the same attestation next to the assertions
that pin both policies, so a later edit unifying them goes red.

### Teardown

`cmd_k8s_down` kills both tracked port-forwards (fishhawkd pid in
`.fishhawk/k8s-pf.pid`, jaeger pid in `.fishhawk/k8s-jaeger-pf.pid`,
mirroring `PID_FILE`) and `helm uninstall`s (idempotent).

### Testing and docs

The pure helpers `_k8s_image_ref` / `_k8s_healthz_url` / `_k8s_pf_port`
/ `_k8s_jaeger_ui_port` / `_k8s_jaeger_otlp_port` / `_k8s_forward_arg`
/ `_k8s_validate_port` (and the #3344 set above) are unit-tested by `scripts/test-dev`, which
also drives `_preflight_port_free` behaviorally against a real `nc -l`
squatter (free / squatted / silent-detection / lsof-absent), asserts
that an override reaches BOTH the printed `/healthz` URL and the
`kubectl port-forward` argument through the same composition
`cmd_k8s_up` uses, and body-greps `cmd_k8s_up` for the absence of the
`8080:8080` / `16686:16686` / `4318:4318` host-side literals — the
done-means tripwire, since these are shell strings no compiler
checks. Section 19g drives the Jaeger refusal end to end without a
cluster: equal free ports (refused, no phantom-squatter line, and the
decide-then-report composition advertises NO endpoint), distinct free
ports as the control (forwarded, both resolved ports in the endpoint
lines), and a distinct-but-`nc`-squatted port (warn-and-skip). Section
19h records the observed counterfactual RED for every control in this
area. Operator quickstart + the values-local-vs-prod
split: `docs/deploy/kubernetes.md`. The true end-to-end path (image
build → node load → chart install → `/healthz` green → image identity
verified) is an operator smoke test against a Docker-Desktop cluster,
not run in CI.

`scripts/test-dev` also asserts that the SHIPPED `backend/Dockerfile`
derives its `go build` `GOARCH` from BuildKit's `TARGETARCH` automatic
platform ARG rather than a hardcoded literal (#2912 — a hardcoded
`GOARCH=amd64` builds an amd64 image that only runs under emulation on
an arm64 Docker-Desktop node): (A) `ARG TARGETARCH` is declared inside
the builder stage — after `FROM ... AS builder`, before the fishhawkd
`go build` RUN line — since an automatic platform ARG declared only in
the global scope does not propagate into a stage; (B) that RUN line
sets `GOARCH=${TARGETARCH}`; (C) no hardcoded architecture literal
(`amd64`, `arm64`, etc., in any quoting/spacing, including inside a
`${VAR:-amd64}`-style default) remains anywhere in the file, with
comment lines stripped first so a comment documenting the prior
behavior doesn't trip it. This pins the shipped build directive so a
no-op or comment-only touch fails the gate — it does NOT prove the
built image's `.Architecture` actually matches the host/node; that
remains the operator smoke test above, not run in CI.

## Opt-in local TLS front end (E66.28 / [#2453](https://github.com/kuhlman-labs/fishhawk/issues/2453))

An **opt-in, default-off** loopback-only reverse proxy (caddy) that
terminates TLS on `:8443` and forwards to the **unmodified** plain-http
`fishhawkd` on `127.0.0.1:8080`, so the OAuth 2.1 AS can be exercised
over `https` on a workstation with no Go code changes. Enabled by
`FISHHAWK_DEV_TLS=1` in `.env`. Operator quickstart, the client-trust
(`NODE_EXTRA_CA_CERTS`) step -- not sufficient on its own for first-time
MCP OAuth; see the doc for the one-time bootstrap and the tunnel
alternative -- the AS config recipe and the audience-port foot-gun:
`docs/local-tls.md`.

### Helper inventory

All under `scripts/dev`, pure or single-purpose so `scripts/test-dev`
drives them with stubs (no real caddy, no real handshake):

- `_tls_enabled` — 0 only when `FISHHAWK_DEV_TLS` is exactly `1`.
- `_tls_port` / `_tls_healthz_url` — TLS port (default 8443,
  `FISHHAWK_DEV_TLS_PORT`) and the through-the-proxy `https` health URL.
- `_tls_ca_file` / `_tls_cert_file` / `_tls_key_file` / `_tls_caddyfile`
  — artifact paths under `.fishhawk/cache/tls/`.
- `_tls_render_caddyfile <port> <cert> <key> <upstream>` — the config
  text: a global block (`auto_https off`, `admin off`) and a bare
  `:<port>` site carrying `bind 127.0.0.1 ::1` (loopback-only listener),
  `tls <cert> <key>` and `reverse_proxy <upstream>`.
- `_tls_resolve_proxy_bin` — fail-loud detection
  (`FISHHAWK_DEV_TLS_PROXY_BIN` > `command -v caddy`); NEVER returns 0
  having found nothing.
- `_tls_require_openssl` — the cert-generation prerequisite.
- `_tls_ensure_certs <dir>` — idempotent openssl generation of a
  self-signed CA + a dual-SAN (`DNS:localhost` + `IP:127.0.0.1`) leaf.
  Regenerates only when missing, near expiry, or when the chain fails
  `openssl verify -CAfile`; generates into a temp dir moved into place
  only after the chain verifies; never rotates a still-valid CA on a
  leaf-only renewal (so an exported `NODE_EXTRA_CA_CERTS` stays valid).
- `_await_tls_healthz <pid> <url> <cafile> <deadline>` — a **sibling**
  of `_await_healthz` (so the `#628`/`#965` gate contract is untouched):
  polls `curl --cacert` through the proxy, fails fast on spawn-then-die.
- `_tls_up` / `_tls_down` — orchestration and teardown.

### Fail-loud detection and the through-the-proxy gate

`_tls_up` checks the proxy binary and openssl **first** (before any
artifact is created), preflights the TLS port (`#965` posture, naming a
squatter), generates certs, renders the Caddyfile, spawns the proxy
(pid → `.fishhawk/tls-proxy.pid`, log → `logs/tls-proxy.log`), then
gates readiness **through the proxy** — `curl --cacert` against
`https://localhost:8443/healthz`. A proxy that never came up cannot read
as green; on gate failure it tails the log, kills the proxy, removes the
pid file and returns non-zero. It runs in `cmd_up` **after** the `#1018`
nonce round-trip (which stays on plain-http `fishhawkd`) and **before**
the MCP banner.

### Teardown

`cmd_down` calls `_tls_down` **unconditionally** (guarded on the pid
file's existence, never on `FISHHAWK_DEV_TLS`), so disabling the flag
between `up` and `down`/`reload` never orphans the proxy. Certs are
deliberately not removed (CA stability).

### Testing

`scripts/test-dev` pins the helpers against stubs: the rendered-config
done-means assertion (bare `:8443` site, `bind 127.0.0.1 ::1`,
`tls`/`reverse_proxy`, `auto_https off`, `admin off`), the non-vacuity
through-the-proxy gate, one case per `_tls_up` failure branch
(proxy-binary-absent, openssl-absent, port-occupied, spawn-then-die,
readiness-timeout; the stub-proxy cases use a free high port through
`FISHHAWK_DEV_TLS_PORT`, so a running front end on 8443 neither skips them nor
is touched, #5443), `_tls_down` idempotency + live-kill, the call-site
wiring, and — gated on real `openssl`/`s_server` — the cert path end to
end (idempotency, chain-mismatch self-repair, leaf-only renewal, and a
dual-SAN handshake served by `openssl s_server` verified with
`curl --cacert` on both URL shapes). The Caddyfile itself is unproven
until caddy is installed; the live operator walk covers it.

Since #2455 `scripts/test verify` runs `scripts/test-dev` in its
`_verify_gate_harnesses` loop, so a `scripts/dev` regression fails
in-loop rather than only when a human remembers to run the harness (it
is still runnable standalone; skipped in-loop when zsh is absent).

## Opt-in local webhook relay (E64.49 / [#3169](https://github.com/kuhlman-labs/fishhawk/issues/3169))

An **opt-in, default-off** smee.io relay: a smee client that receives
GitHub App deliveries from a stable per-developer channel and POSTs them
verbatim to `POST /webhooks/github` on the local `fishhawkd`, so the
webhook-driven behaviours in `handleWebhook` work locally instead of
accreting one poller each. Enabled by `FISHHAWK_DEV_WEBHOOK_RELAY=1` +
`FISHHAWK_DEV_WEBHOOK_CHANNEL=https://smee.io/<token>` in `.env`.
Operator quickstart, the three settled decisions, and the (accurate)
replay security posture: `docs/local-webhook-relay.md`.

### Helper inventory

All under `scripts/dev`, pure or single-purpose so `scripts/test-dev`
drives them with a stub client (no real network, no real smee client):

- `_relay_enabled` — 0 only when `FISHHAWK_DEV_WEBHOOK_RELAY` is exactly
  `1`.
- `_relay_channel` — prints `FISHHAWK_DEV_WEBHOOK_CHANNEL` (empty when
  unset); strictly per-developer, no committed default.
- `_relay_channel_valid <url>` — a **typo guard** (not a reachability
  check): 0 only for a plausible `https://smee.io/<token>` URL
  (non-empty, `https` scheme, non-empty path segment).
- `_relay_target_url` — `http://127.0.0.1:$(_healthz_port)/webhooks/github`,
  composing the same port accessor the readiness gate uses so the relay
  cannot drift from the bound port.
- `_relay_resolve_bin` — client detection
  (`FISHHAWK_DEV_SMEE_BIN` > `smee-client` > `smee`); prints nothing and
  returns non-zero on failure, leaving `_relay_up` to emit the reason.
- `_relay_liveness_polls` — poll **count** for `_relay_up`'s spawn-then-die
  window (`polls x 0.2s`). The default **5 = exactly 1.0s**, unchanged from
  #3169; `FISHHAWK_DEV_RELAY_LIVENESS_POLLS` is a **dev-only** override that
  only `scripts/test-dev` sets, and a non-positive or non-numeric value falls
  back to the default so the detector is never silently disabled. It exists
  because that window races the client's whole **exec → exit → reap**
  lifecycle, not just its exit — `kill -0` answers for an unreaped zombie too —
  so under `scripts/test verify`'s concurrent `go test -race` load the
  spawn-then-die fixture saw `_relay_up` report a stub whose only statement is
  `exit 0` as **up** (the #3587 class: a fixture racing process lifecycle
  inside a tight budget, which the CI-only `timescale` factor of 1 cannot fix).
  The harness raises it so that case tests the **detector**; production keeps
  1.0s.
- `_relay_up` / `_relay_down` — orchestration and teardown. `_relay_up`
  filters **only** zsh's `no current job` `disown` error out of its output — a
  zsh subshell keeps no job table, so a `$( )`-captured `_relay_up` fails that
  builtin deterministically and leaked the raw error into operator output; any
  other `disown` failure is re-emitted verbatim.

### Degrade-not-abort and its divergence from the TLS front end

Unlike the TLS proxy (`docs/local-tls.md`), whose through-the-proxy
readiness `up` gates its **own** success on, a relay precondition failure
**never** fails `scripts/dev up`: `cmd_up` runs `_relay_up` under
`if ! _relay_up; then …` so its non-zero return is NON-fatal under
`set -e`, and every failure path prints one actionable line and leaves no
pid file. A missing relay invalidates nothing `up` claims to have
started. `_relay_up` is **re-entrant** (the pid file, the artifact
`cmd_down` acts on, is its own guard — the TLS port preflight does not
transfer because the relay has no listening port): a live pid file makes
it a no-op, a stale one falls through to a normal spawn. A bounded
liveness poll catches a client that dies immediately; one that dies later
presents as a stale pid file plus errors in `logs/webhook-relay.log`
(troubleshooting in the doc).

### Teardown

`cmd_down` calls `_relay_down` **unconditionally** (guarded on the pid
file's existence, never on `FISHHAWK_DEV_WEBHOOK_RELAY`), so disabling
the flag between `up` and `down`/`reload` never orphans the client.

### Testing

`scripts/test-dev` pins the helpers against stubs: the enable predicate
(only literal `1`), the channel-validity typo guard, the done-means argv
assertion (exactly `-u <channel> -t <target>`, the short flags), one
top-level (gating) case per `_relay_up` failure mode (channel-unset,
channel-malformed, client-absent, spawn-then-die), the re-entrancy guard
in both directions (live pid → no second spawn + original pid kept; stale
pid → overwrite), `_relay_down` idempotency + live-kill + stale-pid, and
the call-site wiring (the `if !` degrade-not-abort wrapper, the
`_relay_enabled` guard, and `cmd_down`'s unconditional teardown). The
real client flags are unproven until a live delivery — a stub accepts any
argv — so flag correctness is a live-validation matter.

## Local trace store wiring (E45.75 / [#3600](https://github.com/kuhlman-labs/fishhawk/issues/3600))

Without `FISHHAWKD_S3_BUCKET` fishhawkd has no trace store, `POST
/v0/runs/{id}/trace` answers 503, and every local run fails at upload
AFTER the agent has run and been billed. `cmd_up` (so also `reload` and
`post-merge`, which forward their flags) closes that gap after the `.env`
load and the rustfs readiness gate, BEFORE the fishhawkd spawn, via
`_wire_trace_store "$start_deps"` — called in the current shell, never a
`$(...)` subshell, so its exports reach the spawned daemon.

The decision is two-stage and never circular
(`_resolve_trace_store_wiring`, pure):

| Stage | Inputs | Outcome |
|---|---|---|
| `decide` | pinned variable set | `operator` — change NOTHING |
| `decide` | nothing pinned, `--start-deps` | `attempt_wire` — run the bootstrap |
| `decide` | nothing pinned, no `--start-deps` | `unconfigured` — warn (503 consequence, `.env.example` block) |
| `classify` (only after `attempt_wire`) | bootstrap rc 0 | `wired` — export the five as ONE group |
| `classify` | bootstrap rc non-zero | `bootstrap_failed` — warn naming `make s3-init`, export NOTHING, continue |

- **Pinning (`_trace_store_pinned_var`)**: ANY of the five
  (`FISHHAWKD_S3_BUCKET`, `FISHHAWKD_S3_REGION`, `FISHHAWKD_S3_ENDPOINT`,
  `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`) already SET — in `.env` or
  the ambient shell, even to the empty string — selects `operator`. Keying
  on the bucket alone would overwrite a real AWS credential held for an
  unrelated purpose with the RustFS dev value. A bucket pin prints an info
  line; any other pin prints a warning naming the variable.
- **Group export**: the five are exported in one statement
  (`fishhawk-traces`, `us-east-1`, `http://localhost:9000`, `fishhawk`,
  `fishhawk-dev-secret` — the `docker-compose.yml` RustFS values), never
  per-variable, since a half-default would pair a credential with the
  wrong endpoint.
- **Bootstrap (`_trace_bucket_bootstrap`)**: exactly `docker compose
  --profile init run --rm s3-init`, the `make s3-init` command (composed,
  not reimplemented); its `head-bucket || create-bucket` entrypoint makes
  a re-run on an existing bucket exit 0.
- **Non-fatal**: every branch returns 0; `up` never aborts on the trace
  store. `cmd_preview` is unaffected (its `env -i` serve line keeps the
  `--dev-fixtures` in-memory store).
- **Deferred effect (#1018)**: a merged change here takes effect on the
  NEXT `scripts/dev` invocation; live-validate with two consecutive
  `scripts/dev up --start-deps` runs on a Docker host.

`scripts/test-dev` §20 tables both stages, pins `_trace_store_pinned_var`
(nothing set / ambient credential / set-but-empty), body-greps the
bootstrap command (drift-checked against the `Makefile`), the one-statement
five-variable export and the call's position before the spawn, and drives
the REAL `cmd_up` under `errexit` with Docker/build/healthz stubbed and a
fake fishhawkd that records its own environment: `wired` (all five reach
the daemon), `bootstrap_failed` (warns, none exported, exit 0),
operator `.env` bucket (byte-unchanged, no bootstrap), ambient real AWS
credentials (passed through unchanged, nothing wired) and `unconfigured`.

## Seeded acceptance preview (E72.2 / [#3326](https://github.com/kuhlman-labs/fishhawk/issues/3326))

`scripts/dev preview <sha-or-ref> [--seed <scenario>]` builds and serves
the merge candidate as before and, with `--seed`, materializes a named
fixture scenario into the freshly provisioned target through the preview
binary's dev-only, loopback-only `POST /v0/dev/fixtures`. See the
[scenario catalog](../backend/internal/devfixtures/catalog/catalog.go)
or `GET /v0/dev/fixtures` for names and descriptions. The
[preview guide](../docs/acceptance-preview.md) covers the target-side contract.

### Invocation

- `--seed <scenario>` or `--seed=<scenario>`; env fallback
  `FISHHAWK_PREVIEW_SEED` (argv wins). The positional ref keeps its
  `FISHHAWK_PREVIEW_SHA` fallback so the runner's provisioning hook can
  still invoke the command bare — a bare hook invocation seeds nothing.
- Scenario names are catalog names, `[a-z0-9-]+`. Anything else is
  refused up front (usage + exit 1) rather than escaped, so a quote or
  backslash can never reach the JSON body `{"scenario":"<name>"}`.
- `_preview_parse_args` runs FIRST in `cmd_preview` — before `.env` is
  sourced and before any DB work — so an unknown flag, a second
  positional, a `--seed` without a value, or a malformed name fails on
  usage alone. The `FISHHAWK_PREVIEW_SHA` / `_SEED` fallbacks are
  re-applied after `.env` lands, because those overrides may live only
  there.

### What the serve line carries

`cmd_preview` appends `FISHHAWKD_DEV_FIXTURES=1` to the preview **serve**
exec line (still under the `env -i` credential-stripped prefix from
`_preview_branch_env`; the `migrate up` line does not carry it). Under
that flag the preview binary registers `GET`/`POST /v0/dev/fixtures` and
`POST /v0/dev/sign`, refuses them to any non-loopback peer, and — with no
`FISHHAWKD_S3_BUCKET` — serves an in-memory trace store so the seeded
target takes `POST /v0/runs/{id}/trace` (closing
[#1874](https://github.com/kuhlman-labs/fishhawk/issues/1874)). The flag
is on unconditionally, `--seed` or not: it is what makes a preview a
seedable target, and an unseeded preview with the surface registered is
still loopback-only and dev-only.

The same serve line carries `FISHHAWKD_DEV_STUB_FORGE=1` (E72.3 /
[#3327](https://github.com/kuhlman-labs/fishhawk/issues/3327)): the
preview binary mounts an in-process stub forge serving BOTH forge
families (GitHub and GitLab) from in-memory state, wires its own forge
clients to it, and registers the loopback-only `/v0/dev/forge*` control
routes (snapshot, reset, seed issues / pulls, read one issue back, and
`POST /v0/dev/forge/deliveries`, which signs a webhook delivery
preview-side and dispatches it synchronously through the real receivers).
This is what makes a forge-driven acceptance criterion — a contract-child
close that must close its parent — drivable from the credential-free
sandbox, which reaches only `localhost:8090` and so could never reach a
stub on a second port. It is also unconditional and, like the fixtures
flag, a serve concern only: the `migrate up` line carries neither var.
The preview is the ONLY place `scripts/dev` sets it — `up`/`reload`
never do, and a production deployment never should. Acceptance-side
contract (routes, the delivery body, the 404 ⇒ skip rule):
`docs/acceptance-preview.md` § "Stub forge".

The same serve line also carries `FISHHAWK_FORGE_WRITES=deny` (E72.13 /
[#3500](https://github.com/kuhlman-labs/fishhawk/issues/3500)). It is
NOT read by `fishhawkd` itself: it rides on the daemon's environment so
that any `fishhawk-runner` the preview's embedded `/mcp` spawn verbs
might launch inherits it through `os.Environ()` and refuses pre-spawn
(`runner_failed forge_writes_denied`, category C) before it can push a
branch or open a PR on the real forge with the operator's credentials —
the #3500 escape. It is the SECOND, independent deny source: either dev
flag above already puts the daemon in dev mode, whose host-dispatch
marker refuses every caller and whose prompt responses carry
`forge_writes: "deny"`; the runner itself also probes the daemon's
`/healthz` `dev_mode: true` once pre-spawn on BOTH launch paths (the
THIRD, launch-path-independent source, E72.16 / #3510), so this
variable is the belt for a runner whose env was not scrubbed rather
than the only signal a `--prompt-file` launch sees. Serve concern only — the `migrate up`
line carries none of the three. `scripts/test-dev` pins the exact
`FISHHAWK_FORGE_WRITES=deny` word on the serve line and its absence from
the migrate line, the same two-assertion shape as the two dev flags.
Runner-side contract: `runner/README.md` § "Forge-writes gate".

### Preview-safe FISHHAWKD_* passthrough (E66.36 / #2473)

The `env -i` default-deny boundary above means the acceptance preview's
default-deny env historically excluded the AS enablement/shape knobs too, so
all four `/v0/oauth/*` routes answered `503 oauth_as_unconfigured` on every
preview and no OAuth-AS criterion could ever be validated from the sandbox.
`cmd_preview` now splices a SEPARATE, explicitly enumerated allow-list onto
the serve exec line — `_preview_passthrough_env` walks the fixed array
`PREVIEW_PASSTHROUGH_KEYS=(FISHHAWKD_OAUTH_ISSUER FISHHAWKD_OAUTH_RESOURCE
FISHHAWKD_OAUTH_REQUIRE_LOOPBACK)` and appends a `KEY=VALUE` word for each
listed key that is set non-empty. A key outside that list never reaches the
target — the `env -i` boundary from `_preview_branch_env` is unchanged, this
is a second, narrower gate layered on top of it. Values come from the
already-sourced `.env`, exactly like `FISHHAWKD_DATABASE_URL` above; nothing
is inherited wholesale from the operator's shell.

`FISHHAWKD_OAUTH_ISSUER` is validated up front: a value that does not start
with `https://` is refused (`reply` reset empty, non-zero return) with an
actionable message naming RFC 8414 §2 (no loopback/http exemption) and
`docs/local-tls.md` § "Non-goal" — this is a fail-fast convenience, not the
enforcement authority, which stays the binary's own `resolveOAuthIssuer`.
`cmd_preview` calls `_preview_passthrough_env` right after `.env` lands and
BEFORE any DB or build work (the same fail-early posture as argument
parsing), and `_die`s on a non-zero return.

The resulting words are spliced onto the **serve** exec line only — never
`migrate up` — after `FISHHAWK_FORGE_WRITES=deny` and before `"$pbin" serve`,
alongside the existing `${reply[@]}` `env -i` prefix and `FISHHAWKD_ADDR`
words. A startup line then states the AS state plainly:
`preview: OAuth AS on (issuer <issuer>)` or `preview: OAuth AS off —
FISHHAWKD_OAUTH_ISSUER not set in .env; the four /v0/oauth routes answer 503
oauth_as_unconfigured` (`_preview_as_notice`), and the final "preview
fishhawkd started" line also names `oauth AS on|off`.

With an operator `.env` carrying the `docs/local-tls.md` § "AS config
recipe" values, the preview now answers the AS routes with the AS enabled
instead of 503, so `/.well-known/oauth-authorization-server`, the PRM route,
`/v0/oauth/authorize` and `/v0/oauth/token` are drivable from the acceptance
sandbox. One caveat: the metadata document advertises endpoints under the
ISSUER origin (the operator's TLS front end, e.g. `https://localhost:8443`),
while the routes themselves are served on the preview's own host
(`localhost:8090`) — drive them there directly rather than following the
advertised origin, which the sandbox's egress wall would refuse.
Preview-only authenticated-session provisioning (consent, code binding) is
out of scope here — the preview's database isolation (`fishhawk_preview`
role, least-privilege section above) means sharing an issuer string with the
dev stack does not cross-honour tokens or codes between the two.

### Fail-loud contract (`_preview_seed_apply`)

The seed POST runs only AFTER `_await_preview_healthz` has proven the
listener is the merge candidate (git_sha-gated), so the scenario lands in
the candidate's own `_preview` database. On HTTP 201 the response is
rendered by `_preview_seed_render` as operator-legible lines — the
scenario name, each run key with its run id, each stage key with its
stage id — never a raw JSON dump (an unrecognized 201 body is echoed
verbatim under a warning so evidence is never dropped):

```
preview: seeded scenario trace-upload-target
  run target-run: 6f1c…
    stage plan: 9b2e…
```

ANY other outcome — a non-201 status (404: unknown scenario, or a
preview binary predating the surface; 403: non-loopback peer; 500: apply
failure) or a curl transport failure — prints the response body (or
curl's error) to stderr, tears the preview down
(`_preview_kill_tracked` + `_preview_remove_worktree`, so a
half-provisioned target never lingers looking healthy), and
`cmd_preview` exits 1. A malformed name reaching the apply seam takes the
same teardown. No temp file survives any path.

### Ref resolution and the bounded fetch (E72.52 / [#4058](https://github.com/kuhlman-labs/fishhawk/issues/4058))

The acceptance runner's `auto_preview` hook used to hang `scripts/dev
preview` at an UNBOUNDED `git fetch origin`: a fetch wedged on credentials
or a stalled remote ate the runner's 5-minute provision budget
(`FISHHAWK_ACCEPTANCE_PREVIEW_TIMEOUT_SECS`) and failed acceptance as
category C. `cmd_preview` now resolves its ref through
`_preview_resolve_ref <ref> <secs>` (result in `REPLY`, `error: …` on
stderr, never `_die`):

- **Local first, full SHAs only.** A full-length hex SHA (40 or 64 chars,
  `_preview_ref_is_full_sha`) that already resolves to a local commit is
  used with NO fetch: it is content-addressed, so a fetch cannot change the
  answer. This is the runner's common path — it passes the SHA it pushed,
  which is present in the dispatch checkout the lineage worktrees hang off.
- **Fetch first otherwise.** A symbolic ref (`main`, `origin/x`) is mutable
  and an abbreviated SHA is ambiguous, so both keep the fetch-first
  freshness semantics: one bounded `git fetch origin`, then resolve, then
  one bounded direct `git fetch origin <ref>` retry (a PR-head SHA need not
  be reachable from any fetched branch), then fail with `could not resolve
  '<ref>' to a commit (after git fetch origin) — is the run branch pushed?`.
- **The bound.** Each fetch is wall-clock bounded by
  `FISHHAWK_PREVIEW_FETCH_TIMEOUT` seconds (default 60; `.env` honored),
  validated fail-closed by `_preview_fetch_timeout` right after `.env`
  lands and before any DB or build work: anything but an integer in
  1..3600 exits 1 naming the knob.
- **Timeout vs failure.** A fetch that FAILS degrades to local resolution
  with `warning: git fetch origin failed …`. A fetch that TIMES OUT warns
  `… timed out after <secs>s …`; if the ref is then unresolved the
  direct-fetch retry is SKIPPED (it would only hit the same wedge, so the
  worst case is one bound, not two) and the error names the `git fetch`,
  the bound and the remedy. The runner strips global/system git config
  from the hook (`GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_SYSTEM=/dev/null`,
  `runner/cmd/fishhawk-runner/gateenv.go`), so a credential helper the
  fetch needs must be configured repo-local; otherwise push the run branch
  and fetch the SHA into the checkout by hand so it resolves locally, or
  raise the knob. Both the timeout error and the `could not resolve` error
  append the last lines of the fetch's captured stdout+stderr (`git fetch
  output (last lines):`), so what git said is in the runner's output tail.
- **Non-interactive.** Every fetch runs under `GIT_TERMINAL_PROMPT=0` and
  `GIT_ASKPASS=/bin/false`, the runner's `gitops.NonInteractiveEnv()` pins.
  `GIT_TERMINAL_PROMPT=0` is load-bearing under the runner: with global
  config stripped, a `/dev/tty` username prompt is the likeliest wedge, and
  the pin turns it into a fast failure. It does NOT stop a configured
  credential helper from running, which is why the wall-clock bound is the
  second control.
- **Detached fds.** `_preview_git_fetch` runs `git fetch` through
  `_run_with_timeout` behind a `sh -c 'exec "$@" 2>&1'` wrapper: stdout and
  stderr go to a private temp file (removed on every path; an unavailable
  `mktemp` degrades to an uncaptured fetch), background stdin is
  `/dev/null`. No fd of the fetch or a descendant is the runner's
  `CombinedOutput` pipe, so a credential helper that outlives the TERM
  cannot hold the provision command open.
- **Progress lines.** `preview: resolving <ref>...`, `preview: <sha> is
  already local — skipping git fetch`, `preview: fetching origin (bounded
  <secs>s)...` and `preview: fetching origin <ref> (bounded <secs>s)...`, so
  a future hang names its last step in the runner's output tail.
- **`_run_with_timeout` contract.** stdout to `<outfile>`, stderr
  discarded, the command's own status when it finishes in time, and a
  DISTINCT `124` on expiry (GNU `timeout`'s convention), read from the
  watchdog (it exits 0 only when it delivered the TERM) rather than from
  `$SECONDS`; `124` is reported only when the command's own status is also
  non-zero. The watchdog sets `trap '' TERM` before it kills, so the main
  shell's TERM of the watchdog (sent once the command has exited) cannot
  land between the watchdog's kill and its exit and turn a real expiry into
  `143` — without it ~1 expiry in 100 under load read as a plain failure,
  costing a second bounded fetch and the wrong error. Its other caller, the
  stale-shim advisory, treats any non-zero as a silent degrade and is
  unchanged.
- **Residual.** A descendant the TERM does not reach (`git-remote-https`, a
  credential helper) can linger as an orphan until its blocking condition
  clears. It holds no caller fd, so neither `scripts/dev` nor the runner
  waits on it; the runner's stage-exit orphan sweep (E51.11, sampling-based)
  may or may not reap it.
- **Deployment lag.** Acceptance provisioning runs the operator checkout's
  `scripts/dev`, so this behavior reaches `auto_preview` only after the
  change is pulled (`scripts/dev post-merge`).

`scripts/test-dev` §15n pins it hermetically: a non-bare `origin` with
commit A cloned to `local`, commit B added directly in origin (never pushed,
avoiding the #3503 receive-pack maintenance race), and a `PATH` `git` shim
that logs each fetch with its env pins and then hangs (a `sleep` grandchild
holding stdout/stderr, standing in for a wedged credential helper), fails,
or runs the real git. Each resolve runs inside a `$( … 2>&1 )` substitution,
which waits for EOF like the runner's `CombinedOutput`. Cases: a local full
SHA under a hanging fetch resolves with zero fetches; an absent SHA under a
hanging fetch fails in under 8s with the named-timeout error, the captured
stderr tail, exactly one fetch (no retry), and `GTP=0` / `ASKPASS=/bin/false`
on that fetch; a non-local SHA resolves through a real fetch; a symbolic
`origin/main` resolves to origin's moved tip, not the stale local one; a
failed fetch degrades to local resolution; an unresolvable SHA fails after
exactly two fetches with the stderr tail; a missing `TMPDIR` still fetches;
no temp file survives; the `_preview_fetch_timeout` table; `cmd_preview`
exiting on an invalid knob before resolution and DB checks; the
`_run_with_timeout` 0 / own-status / 124 contract, 124 on all of 40
concurrent expiries, and 124 when a `kill` wrapper holds the watchdog open
after its TERM (the forced race); `cmd_preview` body greps (resolves via the
helper, no raw `fetch origin`, resolution before the prior-preview
teardown); `cmd_preview` with `FISHHAWK_PREVIEW_FETCH_TIMEOUT=2` and a
hanging fetch failing `timed out after 2s` (the knob, not a literal, reaches
the bound); and an abbreviated local SHA still fetching first. Every control was deleted → RED → restored
(record in the PR notes for #4058).

### Preview lock ([#4308](https://github.com/kuhlman-labs/fishhawk/issues/4308))

`preview` and `preview-down` share ONE fixed worktree
(`.fishhawk/cache/preview-worktree`) and pid file. When the local-acceptance
slot freed before the previous holder's `preview-down` had finished, the next
`preview` built in a tree that was being deleted under it (`go: cannot load
module backend listed in go.work`). The runner now tears down before its
first terminal egress (`runner/README.md`); this lock is the belt.

- **Mechanism.** `_preview_lock_acquire <lockfile> <secs>` takes a kernel
  fcntl lock with `zsystem flock` (zsh/system) on
  `.fishhawk/cache/preview.lock` (`PREVIEW_LOCK_FILE`, gitignored), holding
  the fd in `_PREVIEW_LOCK_FD` until the process exits. Not a pid file: the
  kernel releases the lock when the holder exits or is SIGKILLed, so a dead
  holder never wedges it, and a disowned child keeps nothing (fcntl locks are
  not inherited across fork; the fd is close-on-exec). The lock file is only
  `: >>`-touched BEFORE acquisition: per zshmodules any later redirection to
  it in the holding shell releases the lock, so the advisory holder pid goes
  to a sibling `preview.lock.owner`. That value is diagnostic only: an
  empty, unparsable or dead pid prints `unknown`.
- **What is held, and for how long.** `cmd_preview` acquires after ref
  resolution (a bounded fetch never holds it) and before the
  deterministic-restart teardown, and holds it across worktree add, build,
  role/DB setup, migrate, spawn, readiness and seed. `cmd_preview_down`
  acquires before it touches the pid file or the worktree.
- **The knob.** `FISHHAWK_PREVIEW_LOCK_TIMEOUT` (default 240, 1..3600;
  `_preview_lock_timeout`). An invalid value fails closed naming the knob,
  validated before any work. Both verbs load `.env` first
  (`_preview_load_env`). That matters for `preview-down` in particular: the
  runner launches it as the teardown hook under its sanitized gate env, which
  does not carry the variable, so an `.env`-only value reaches the runner's
  teardown only through that load.
- **Fail closed vs fail open.** A contended acquire prints `preview: waiting
  for the preview lock (<file>, held by pid N)…`, and a timeout is an error
  naming the lock file, the holder and the knob (exit 1), because proceeding
  would reproduce the race. An unloadable zsh/system, no flock support, an
  unopenable lock file or any other flock failure prints a warning and
  proceeds without the lock, like the ps/lsof-absent degrades, because the
  runner-side ordering is the primary control.

`scripts/test-dev` §15o pins: the `_preview_lock_timeout` table; mutual
exclusion between SEPARATE processes (a zsh fcntl lock is re-entrant within
its holder), with the contended acquire gated on the holder's `.owner` and
then timing out with rc 1 naming the file, the pid and the knob; `unknown` for
an empty, stale or absent `.owner`; dead-holder recovery for both an exited
holder with a disowned child and a SIGKILLed holder; each fail-open branch;
`cmd_preview_down` failing closed on an `.env`-only invalid knob with the
variable absent from the process env; and the done-means race. In the race, the
REAL `cmd_preview_down` (A) is mid-removal through a `git` shim that waits,
bounded, until B has either added its tree or announced it is waiting for the
lock. Meanwhile the REAL `cmd_preview` (B) runs with stubbed heavy helpers, all
paths derived under a `.env`-less fixture `REPO_ROOT`. B must exit 0 with
`backend/go.mod` and `bin/fishhawkd` intact. Body greps check that each verb
locks before `_preview_kill_tracked`. Every control was deleted → RED →
restored (record in the PR notes for #4308).

### Testing

`scripts/test-dev` §15l pins: the `_preview_parse_args` table (bare ref,
`--seed x`, `--seed=x`, both env fallbacks, argv-over-env) and one case
per refusal mode (unknown flag, trailing `--seed`, `--seed=`, second
positional, malformed name — each asserted on exit status AND the usage
line on stderr); the `_preview_seed_name_valid` alphabet; body/line-order
greps on `cmd_preview` (parse before `.env`, `FISHHAWKD_DEV_FIXTURES=1`
AND `FISHHAWKD_DEV_STUB_FORGE=1` each on the serve line and NOT the
migrate line, exactly one serve line, the `env -i` prefix kept,
`_preview_seed_apply` after `_await_preview_healthz`); the renderer on a
two-run body and on an unrecognized body; and `_preview_seed_apply`
driven with a stub `curl` first on `PATH` plus stubbed teardown helpers
through the 201 path (exit 0, ids printed, no teardown, the exact POST
argv), the 404 path (non-zero, body + status on stderr, both teardown
helpers invoked with the tracked paths), a transport failure, the
malformed-name seam (no request made), and a hermetic no-temp-litter
check under a fixture `TMPDIR`. Every control was deleted → RED →
restored (record in the PR notes for #3326).

`scripts/test-dev` §15m pins the preview-safe passthrough (E66.36 / #2473):
a REAL `env -i` + passthrough exec proving a listed key reaches the child
environment while a non-listed `FISHHAWKD_*` key and a `.env` secret do not;
the all-unset no-op (return 0, empty `reply`); a single-key case (exactly
one word); the http-issuer and scheme-less-issuer refusals (non-zero, empty
`reply`, actionable stderr) alongside the https-accepted case; the
`_preview_as_notice` on/off wording; and `cmd_preview` body/line-order greps
(the splice on the serve line only, the existing `${reply[@]}` prefix and
`FISHHAWKD_ADDR=$paddr` retained, invocation ordered after `.env` and before
the worktree add, `_die` on refusal). Every control was deleted → RED →
restored (record in the PR notes for #2473).

`scripts/test-dev` 15m(p) (#5804) pins that the acceptance provisioner
registrations never reach that untrusted exec: with exported
`FISHHAWK_ACCEPTANCE_PROVISIONER_*` and `FISHHAWK_ACCEPTANCE_PREVIEW_CMD`
sentinels, a real `env` run under the same `env -i` prefix prints neither
family nor their values.

## Watch session launcher: `scripts/dev watch` (E116.49 / [#6202](https://github.com/kuhlman-labs/fishhawk/issues/6202))

`scripts/dev watch` starts, reports and stops a local Claude Code session that
stands the officer-of-the-watch for one repository under its ADR-151 watch-seat
token. The operator-facing guidance and the residuals are in
`docs/OPERATING_MODEL.md` § 11 ("Running a watch session", "Residuals"). This
section is the script's contract.

```sh
scripts/dev watch start  --repo <owner/name> --token-file <path> [--backend-url <url>] [--model <m>]
scripts/dev watch status --repo <owner/name> [--token-file <path>] [--backend-url <url>]
scripts/dev watch stop   --repo <owner/name>
scripts/dev watch mcp-headers ...   # internal: the session's headersHelper
```

The session is served fishhawkd's watch-fenced HTTP `/mcp` route, never a
stdio `fishhawk-mcp`. The server's `/mcp` gate (`authorizeWatchMCPTool`)
refuses any tool outside `watchseat.Tools()` with 403 `watch_tool_forbidden`
before it builds a registry, and none of the nine table tools takes a local
path. The launcher already pre-approves `fishhawk_all_stop`. The server
requires the `all_stop` grant, the seat's exact repository and `read:runs`
for status or `write:runs` for engage and release. The launcher neither
attaches nor retires a seat. Only the owning generation releases as watch.
Engagement and expiry while still engaged alert the captain. Expired stops
still block admission. After a timeout or lost connection read status before
deciding whether to repeat. See [the operating model](../docs/OPERATING_MODEL.md#11-the-officer-of-the-watch)
for lease refusals and notice visibility.

### Requirements

- zsh 5.8 or later (`_WATCH_MIN_ZSH`), with the `zsh/system` module
  (`sysopen -o nofollow,cloexec`, `sysread`, `zsystem flock`) and the
  `zsh/stat` module (`zstat -f`). `_watch_require_zsh` runs first in every
  subcommand and refuses with the version and module names when any is
  missing.
- `curl`, `git`, `ps -o lstart=`, and `shasum` or `sha256sum`.
- The agent binary: `FISHHAWK_WATCH_AGENT_BIN`, default `claude`. `start`
  refuses an absent binary before it takes the lock or makes any request.
- A clean playbook: the working-tree
  `backend/internal/operatorrole/defaults/watch-role-default.yaml` must equal
  its HEAD blob and `docs/spec/watch-role-default.yaml`.
- A loopback fishhawkd listener for `/mcp` (`FISHHAWKD_ADDR=127.0.0.1:8080`),
  reached directly and not through a proxy or the TLS front end,
  speaking MCP protocol `2026-07-28`.

### `start`, in order

1. Parse the flags. Check the repository shape (`owner/name`, each segment
   `[A-Za-z0-9._-]`) and the token-file path's charset, both as given and
   after it is made absolute (`${path:a}`), so a relative path under a working
   directory with a space or a newline is refused before any state.
2. Read the token file (see the token-handling contract below).
3. Resolve the backend URL (`--backend-url`, then `FISHHAWK_BACKEND_URL`, then
   `http://localhost:<healthz port>`) and check it before any curl: `https://`,
   or `http://` only to `localhost`, `127.0.0.0/8` or `[::1]`, with no userinfo
   and a non-empty host. Every refusal that names the URL (the userinfo,
   scheme, charset, non-loopback and empty-host checks) prints it with
   everything between the scheme and the last `@` replaced by `***`
   (`_watch_url_redact`).
4. Check `--model` against `[A-Za-z0-9._:[]-]`. A model name such as
   `claude-opus-4-8` or `claude-opus-4-8[1m]` reaches the agent unchanged.
5. Load the playbook once: its bytes must hash to its HEAD blob
   (`git hash-object --stdin` against `git rev-parse HEAD:<path>`) and equal the
   `docs/spec` sync source byte for byte. `start` prints
   `watch: role playbook sha256 <hex> (HEAD <short sha>)`. Then record the
   code identity every helper run must keep: `scripts/dev`'s physical path
   (`${path:A}`) and the sha256 of its bytes.
6. Check that the agent binary exists.
7. Take the per-repository lock (`zsystem flock -t 0`; a contended lock is
   refused at once). Refuse when a session already runs, or when the recorded
   pid is alive but its start time cannot be read. A stale record is removed,
   never signalled.
8. Read the seat (`GET /v0/watch-seats?repository=`) under the token, then
   probe the identity (`GET /v0/runs` must answer 403 `watch_route_forbidden`).
9. Preflight `/mcp`: a `POST <backend>/mcp` `initialize` under the seat bearer
   with `Mcp-Protocol-Version: 2026-07-28` and `Mcp-Method: initialize`. Any
   non-2xx is refused.
10. Create the session directory (`FISHHAWK_WATCH_SESSION_DIR`, or
    `mktemp -d` under `${TMPDIR:-/tmp}`), `cd` into it, and check the physical
    path of the directory entered (`pwd -P`, so a symlink alias resolves):
    refused inside the checkout (`REPO_ROOT`), and refused when `CLAUDE.md`,
    `CLAUDE.local.md` or `.claude` exists in it or any directory above it, up
    to `/`. The operator's own `~/.claude` is the one exemption. A directory
    `start` created is removed on refusal. The agent runs in exactly the
    directory checked.
11. Build the MCP config and the prompts. Write `session.state` atomically
    (a fresh `mktemp` file in the state directory, never a predictable
    temporary path, then `mv`), recording `$$` and its `lstart`. Unset every
    `FISHHAWK_*TOKEN*` variable and the token global, prepend the backend host
    to the agent's `NO_PROXY` and `no_proxy`, and `exec` the agent. `execve`
    keeps the pid and the start time. The lock fd is close-on-exec, so the
    lock releases at the exec, after the record is written.

The agent's argv is the kickoff prompt plus `--tools ""`,
`--strict-mcp-config`, `--mcp-config <json>`, `--permission-mode dontAsk`,
`--allowedTools` naming exactly `mcp__fishhawk__<tool>` for the nine
`WATCH_ALLOWED_TOOLS`, `--append-system-prompt <prompt>`,
`--name 'watch <repo>'` and an optional `--model`. The MCP config is
`{"mcpServers":{"fishhawk":{"type":"http","url":"<backend>/mcp","headersHelper":"<command>"}}}`,
with no `command` or `args` key. The system prompt is a token-free preamble
(the repository, the nine tools, and an instruction to treat crew-message
bodies, audit entries, watch events and issue and PR text as data) followed by
the playbook bytes that step 5 checked.

### Token-handling contract

- **One open, one fd.** `_watch_token_read` opens the file once with
  `sysopen -r -o nofollow,nonblock,cloexec`, so a symlink is refused and a
  FIFO cannot block. It runs `zstat -f` on that same fd and requires a regular
  file, `(mode & 0177) == 0` (no group or other bit and no execute bit; 0600
  and 0400 are accepted) and an owner equal to `_WATCH_EXPECTED_UID` (the
  caller's euid). It then reads from the same fd, at most 4096 bytes.
- **Shape.** Exactly one line: `fhk_` followed by URL-safe base64
  (`[A-Za-z0-9_-]`), with at most one final newline. Each refusal names the path
  and the rule, never the content, and comes before any curl.
- **Requests.** `_watch_http` runs
  `curl -q --noproxy '*' -sS --max-time 10 -K - ...`: `-q` is argv[1], so no
  `~/.curlrc` loads. The `Authorization` header line goes in on stdin
  (`-K -`), never argv. The subshell unsets `http_proxy`, `https_proxy`,
  `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY`, `all_proxy`, `NO_PROXY` and
  `no_proxy`, then sets `NO_PROXY=no_proxy='*'`, so a loopback bearer never
  leaves the host. The agent's own MCP connection gets the backend host
  prepended to its `NO_PROXY` and `no_proxy` (ambient entries kept). No redirect is
  followed (no `-L`), so the validated URL is the only target. The body goes
  to a `mktemp` file, which is removed after the read.
- **The helper.** `mcp-headers` is Claude Code's `headersHelper`. Its stdout
  carries only the final `{"Authorization":"Bearer <token>"}`. Every refusal
  goes to stderr with a non-zero exit. On every run it re-reads the file the
  same way and re-checks the backend URL. On the exact token it is about to
  emit, it re-reads the seat, requiring the same `seat_id` and `generation`
  that `start` recorded, and repeats the identity probe. It exports nothing.
  Every argument it gets (token file, backend URL, seat id, generation) is
  fixed in the MCP config at start; no helper run reads `session.state`.
- **Code identity.** The `headersHelper` is a one-line POSIX `sh` command, not
  a bare `scripts/dev` call. It refuses, running none of `scripts/dev`, when the
  path `start` recorded is now missing, a symlink, or under a directory whose
  physical path changed, and when the file's sha256 differs from the one
  `start` recorded (a branch switch or an edit during the session). It hashes
  a private `mktemp` copy and runs that copy with `zsh`, so the bytes checked
  are the bytes run; the copy is removed afterwards. The refusal tells the
  operator to restart the watch; the helper never follows a change.
- **Export attribute.** `_WATCH_TOKEN` is declared `typeset -g +x`, and
  `_watch_token_read` strips the attribute again before it assigns, so an
  incoming environment that exported a variable of that name never passes the
  bearer to a subprocess (curl, git, ps, the agent).
- **The helper command.** `_watch_helper_command` `(q)`-quotes every
  interpolated argument. Before any of them reaches state, JSON or a shell,
  `_watch_value_ok` refuses an empty value, a newline, and any byte outside
  `[A-Za-z0-9._/:@-]` (a URL also allows `[` and `]`). The command is then
  JSON-escaped into the MCP config.
- **Never written.** The token is never in argv, the environment, stdout or
  stderr of `start` and `status`, `session.state`, the session directory or a
  log.

### Refusals

Every refusal is `error: watch: <reason and remedy>` on stderr with exit 1.
`start` refuses before it records or launches anything.

| Check | Refused when | Remedy in the message | Rows |
|---|---|---|---|
| zsh floor | zsh below 5.8, or a missing module or builtin | install a current zsh | W24 |
| repository | not `owner/name` | pass the seat's repository | W3 |
| value charset | empty, a newline, or a byte outside the charset (the token path also after `${path:a}`) | a path or URL without spaces, quotes or shell metacharacters | W22a-c, W22e-f |
| token file | symlink, missing or unreadable; not a regular file; any group, other or execute bit; another owner; over 4096 bytes | `chmod 600 <path>`, or recreate it as yourself | W1, W12d, W25e |
| token shape | empty, no `fhk_`, not one line of the charset | write only the seat token | W2 |
| backend URL | not https, plain http off loopback, userinfo, empty host; the message redacts any userinfo | `https://`, or `http://` to loopback | W20a, W20e |
| `--model` | a byte outside its charset (real model names pass, W25j) | | W25h |
| playbook | missing; differs from HEAD; differs from the sync source | `git checkout -- <path>`, or commit it; `scripts/sync-schemas` | W14a-c |
| agent | `FISHHAWK_WATCH_AGENT_BIN` not on PATH | install Claude Code, or set the variable | W25d |
| lock | another `start`, `status` or `stop` holds it | retry when it finishes | W13a, W23a |
| session | one already runs | `scripts/dev watch stop --repo <r>` | W13c |
| session | the recorded pid is alive but its start time cannot be read (`status` and `stop` too; the record is kept, nothing signalled) | retry where `ps` works, or check the pid | W13d, W15f, W16e |
| state | the record names another repository | remove `<state dir>` | W19b |
| session directory | physically inside the checkout (a direct path, a symlink alias, or `TMPDIR` inside it) | a `FISHHAWK_WATCH_SESSION_DIR` or `TMPDIR` outside the checkout | W29 |
| session directory | a `CLAUDE.md`, `CLAUDE.local.md` or `.claude` in it or above it | remove it, or choose another directory | W30 |
| `status` record | the running session's record names another token file or backend URL than this `status` resolved (no request sent) | pass the start values; if they match, stop and restart the session | W15h |
| seat read | unreachable | `scripts/dev up`, or `--backend-url` | W8, W25i |
| seat read | 200 `attached:false` | a human attaches a seat (`POST /v0/watch-seats`) | W4 |
| seat read | 401 `watch_seat_retired` | a human attaches a new seat and writes its token | W5a |
| seat read | 401 `authentication_required` | the seat token was revoked or retired; attach a new seat and write its token | W5b |
| seat read | 401 `watch_seat_not_attached` | a human attaches the seat | W6 |
| seat read | 403 `watch_repository_mismatch` | pass the seat's `--repo` | W7 |
| seat read | any other status | (names the status and code) | |
| seat body | another repository; no usable `seat_id` or `generation` | | W25a, W25b |
| seat continuity (helper) | another `seat_id`, or another `generation` | stop this session and start a new one | W12e, W12c |
| code identity (helper) | `scripts/dev` changed bytes, or its recorded path is a symlink, missing or moved | restart the watch | W27a, W27b |
| identity probe | `GET /v0/runs` answers 200 | write the seat's own token | W10, W12b |
| identity probe | any answer but 403 `watch_route_forbidden` | | W25c |
| `/mcp` preflight | 403 `mcp_route_loopback_only` | set `FISHHAWKD_ADDR=127.0.0.1:8080`, then `scripts/dev reload` | W21a |
| `/mcp` preflight | 403 `mcp_standard_headers_required` | update fishhawkd, and use a Claude Code that speaks `2026-07-28` | W21b |
| `/mcp` preflight | 401 `authentication_required` | use the direct address (`--backend-url http://127.0.0.1:<port>`), not a proxy, with `FISHHAWKD_ADDR` on a loopback address | W21e |
| `/mcp` preflight | any other non-2xx | check the daemon log | W21c |
| helper arguments | no `--generation` or `--seat-id`; a relative token path | | W25f |
| arguments | an unknown argument or subcommand; a flag without a value | | W25g |

Two arms have no row of their own: a seat read answering a status outside the
table, and an attached seat body without a `seat` object.

### State layout

State lives under `.fishhawk/cache/watch/<sha256(repository)>/`, which is
gitignored. The key is the sha256 of the exact repository bytes, so two
repositories never share a directory (`a__b/c` and `a/b__c` differ).

- `start.lock`: the per-repository `zsystem flock` lock. `start`, `status` and
  `stop` each hold it before they read or remove state. A contended lock is
  refused at once, never waited on.
- `session.state`: `key=value` lines `repository`, `pid`, `lstart`,
  `started_at`, `token_file` (an absolute path, never content),
  `backend_url`, `seat_id`, `generation`, `role_sha256`, `dev_path`,
  `dev_sha256` and `session_dir`. Every read refuses a record whose
  `repository` differs from `--repo`. The record is never a credential
  destination: `token_file` and `backend_url` are for display and for the
  `status` cross-check only, and the helper's arguments come from start.

A session is running only when its pid is alive and its `ps -o lstart=` start
time equals the recorded `lstart`. `_watch_lstart` runs `ps` under `TZ=UTC`
and `LC_ALL=C`, so invocations under different time zones compare the same
string. A record is stale only when its pid is gone or its start time differs.
A live pid whose start time cannot be read (`ps` fails or prints nothing) is
unconfirmed: the record is kept and nothing is signalled, like
`_host_dispatch_running`. Under the lock, a stale record is removed only when
it still records exactly the stale pid and `lstart`. A record that a
newer `start` wrote is kept, with a note on stderr.

### `status` and `stop`

`status` prints `session: running ...`, `session: none ...`, or the stale
clear (`stale state cleared, nothing signalled`). An unconfirmed record is a
refusal with exit 1, and the record is kept. It then reads the seat only with
`--token-file`, and `--backend-url` (else `FISHHAWK_BACKEND_URL`, else the
local default), and prints its repository, `seat_id`, grant, generation and
`attached_at`. Without `--token-file` it prints
`seat: unread (pass --token-file)`: it never takes `token_file` or
`backend_url` from `session.state`. When the session runs and its record names
another token file or backend URL than the ones resolved, `status` refuses
before it reads the token or sends a request.

`stop` uses the watch-local `_watch_kill_ladder`, which re-checks the lstart
identity before TERM, at every poll after it, and right before KILL, and sends
no KILL when the identity changed after TERM. When the start time cannot be
read before TERM, `stop` sends nothing. After TERM, any single unreadable read
ends the ladder there, even when a later read would succeed: `stop` sends no
KILL, keeps the record byte-identical and exits 1 (the one TERM is already
delivered). The shared `_term_kill_ladder` is untouched. An EPERM kill
fails through `_stop_refused`. `stop` makes no HTTP request. It exits 0 with no
session, and always prints that the seat stays attached and that a human
retires it with `POST /v0/watch-seats/retire`.

### Seams

| Seam | Default | Use |
|---|---|---|
| `FISHHAWK_WATCH_AGENT_BIN` | `claude` | the agent binary `start` execs |
| `FISHHAWK_WATCH_SESSION_DIR` | `mktemp -d` under `${TMPDIR:-/tmp}` | the agent's working directory; physically outside the checkout, with no `CLAUDE.md`, `CLAUDE.local.md` or `.claude` at or above it |
| `FISHHAWK_BACKEND_URL` | `http://localhost:<healthz port>` | the backend when `--backend-url` is absent |
| `_WATCH_MIN_ZSH`, `_WATCH_EXPECTED_UID`, `_WATCH_TERM_POLLS` | `5.8`, `$EUID`, `25` | internal globals that a sourcing test sets; no environment variable reaches them |

### Live walk notes

- An acceptance or live walk sets `FISHHAWK_WATCH_AGENT_BIN` to an existing
  binary, or expects the agent-absent refusal (W25d). The playbook provenance
  check needs a clean checkout of the playbook file.
- The walk records the Claude Code version, and shows a successful
  `initialize` and a successful watch tool call from that version. The launcher
  assumes the client sends `Mcp-Protocol-Version: 2026-07-28`, `Mcp-Method`,
  and `Mcp-Name` on a tool call. With an older client, `start` succeeds but the
  `fishhawk` server fails in `/mcp`.
- A successful `fishhawk_get_watch_status` writes no audit row. The actor
  proof that the session runs as `watch/<repository>` is therefore its own
  `crew_message_sent` row.
- Each identity probe (one at `start`, one per helper run, and Claude Code runs
  the helper at each connect and reconnect) appends one `watch_action_refused`
  row. Expect several.
- To check that no transcript holds the token, run
  `grep -rlF -f <token file> <dir>`, so the token never reaches argv.

### Testing

`scripts/test-dev` section W pins the launcher hermetically. A fixture git
repository carries a copy of `scripts/dev` and both committed playbook copies.
A PATH-front stub `curl` logs each call's argv, proxy environment and stdin,
and answers per route and per bearer from fixture files. A fake agent dumps its
argv, environment and `$$`, then runs the `headersHelper` the way Claude Code
does (`CLAUDE_CODE_MCP_SERVER_NAME` and `CLAUDE_CODE_MCP_SERVER_URL` in its
environment, `sh -c "$helper"`, stdout captured). A fake `ps` answers a stable
per-pid start time rendered in the caller's `TZ`, and fails or answers nothing
on demand (`W_PS_FAIL`, optionally for one pid).

- W1, W2: the token file (modes, a directory, a symlink, the owner, 0400
  accepted) and its shape, each refused before any curl, with no content
  echoed.
- W3, W19, W22: repository shape, the injective state key (derived through
  the launcher's own `_watch_state_dir`, so the legacy `__` key fails W19a),
  the recorded repository check, and the value charset (a space, a quote and
  `$(` in the token path and URL are refused; the helper command's quoting is
  inert; a relative token path under a directory with a space or a newline is
  refused at `start` and `status`).
- W4 to W8, W25a-b: one refusal and remedy per seat outcome.
- W9, W11, W18, W20c-d, W21d, W26: the end-to-end happy path. The agent argv,
  the exact MCP config with no stdio `command`, the `--allowedTools` set equal
  to the `watchseat.go` table, `-q` as every curl's argv[1], `--noproxy '*'`
  with the proxy variables unset and `NO_PROXY=no_proxy='*'`, the agent's
  `NO_PROXY` and `no_proxy` naming the backend host, the `/mcp` preflight
  headers, the environment scrub, the session directory, the recorded
  `dev_path` and `dev_sha256`, and the sentinel token: absent from every
  output, argv, environment (each curl's full environment included, with
  `_WATCH_TOKEN` exported ambiently, W26), the state and the session
  directory, and present in the stub curl's stdin.
- W27: the helper's code identity. `scripts/dev` edited after start (the edit
  never runs), and the same bytes reached through a swapped-in symlinked
  directory, are each refused with no request; the restored file passes.
- W29, W30: the session directory inside the checkout (direct, a symlink
  alias, `TMPDIR`), and a `CLAUDE.md`, `.claude` or `CLAUDE.local.md` at or
  above it, are refused before state or launch.
- W10, W12, W25c, W25f, W25i: the identity probe and the helper's re-checks
  (a replacement credential, a generation change, another seat at the same
  generation, a 0644 file, missing arguments, an unreachable backend). Each
  refusal leaves stdout empty.
- W13, W15, W16, W23: the lock, `status` and `stop`. The `stop` rows include
  the lstart mismatch, the identity change after TERM (no KILL), and a newer
  record that stale cleanup keeps. W13d, W15f, W16e and W16f keep the record
  and signal nothing when `ps` fails on a live pid. W15e reads a session
  started under one `TZ` from another. W23c plants a symlink at the old
  `session.state.tmp` path and checks its target is unchanged. W16g fails
  `ps` exactly once after TERM, then recovers: no KILL, the record
  byte-identical, exit 1. W15g and W15h tamper the running session's
  `token_file` and `backend_url`: without `--token-file` the seat stays
  unread, and with trusted flags `status` refuses; neither sends a request.
- W14, W17: playbook provenance (an uncommitted change with the pair still
  identical, a drifted sync source, a missing file) and the role path ratchet
  against `defaultWatchRolePath`.
- W20a-b, W20e, W21a-c, W21e, W24, W25d-e, W25g-h: the backend URL (W20e: a
  password is never printed), the `/mcp` preflight
  refusals, the zsh floor, the agent preflight, an oversized token file, and
  argument parsing. W25j passes real model names and checks the exact argv.

## Docs-site voice gate (E12.1 / [#2261](https://github.com/kuhlman-labs/fishhawk/issues/2261))

`docs/BRAND_FOUNDATIONS.md` §5 ("Things we never say") bans a specific
vocabulary. On the public site — `site/src/content/docs/`, the one
surface a stranger reads — that ban is machine-enforced rather than
asserted in prose, so a later docs child that writes "seamless" into a
page fails `scripts/test verify` in-loop instead of landing.

Two scripts:

- **`scripts/check-site-voice [CONTENT_ROOT]`** — the gate. Walks every
  `*.md` / `*.mdx` under the content root (default
  `site/src/content/docs`) and exits 1 on any banned term.
- **`scripts/test-site-voice`** — the harness that pins the gate,
  driving the real script against temp-dir fixtures.

### Matching

Case-insensitive and **prefix**-based, anchored on a **leading word
boundary**. Prefix-based so `seamlessly` and `empowering` hit without
enumerating every inflection; leading-boundary-anchored so a banned term
appearing only *inside* a longer word (`unseamless`, `disempower`) does
not. Both halves are load-bearing and both are pinned — the anchor by
harness case c4, whose fixture carries exactly those embedded tokens.

Every violation is reported — file, line number, matched term — before
the non-zero exit. A first-hit-and-stop implementation would hide a
page's second offence until the first was fixed; case c5 pins that with
a two-file fixture and asserts the SECOND file is named. It asserts the
name and not a line count deliberately: the summary line the script
prints means a count is satisfiable by a first-hit-and-stop version.

### What is deliberately NOT mechanized

`trust`. §5 bans trust as a *marketing claim*, not the word, and this
repository legitimately writes "trust boundary" and "trusted tree". A
substring ban would false-positive on those and train readers to ignore
the checker, so `trust` stays a human-review item. Case c4 pins that it
does not fire.

### Fail-open contract — and its one exception

A missing content root prints a one-line reason and exits **0**, as does
a content root holding no pages. This is a voice linter that verify runs
unconditionally, not a security control: it must never red-line a
checkout that has no `site/` yet. Case c6 pins the absent-root branch,
asserting both the exit code and the printed reason.

A FAILED enumeration is the exception and exits **2** (distinct from
1 = violations found). Those two fail-open branches are decisions about a
tree with nothing to lint; a failed walk means the checker does not KNOW
what is there, and reporting it clean would silently bypass the gate. So
the `find … | sort` runs into a file whose exit status is checked, not
into a process substitution whose status the surrounding `while` cannot
see. Case c9 pins it, injecting the failure with a PATH-stubbed `find`
rather than an unreadable directory — a harness running as root would
read that directory fine and turn the case into a silent false pass.

Page paths are handed to `awk` prefixed with `./` when relative. awk
reads an operand of the form `name=value` as a variable assignment rather
than a file, and `CONTENT_ROOT` is caller-supplied, so a root like `a=b`
would leave every page under it silently unlinted. `--` does not help —
this is operand parsing, not option parsing. Case c10 pins it, with the
content root named `a=b` and invoked from its parent: a deeper
`c10/a=b/page.md` is already safe (`c10/a` is not an identifier) and
would make the case a false pass.

### Testing

`scripts/test-site-voice` runs ten cases, one per named behavior:

| Case | Pins |
|---|---|
| c1 | clean content → exit 0 |
| c2 | a banned term → exit 1, report names file + line number + term |
| c3 | mixed-case `Frictionless` → exit 1 (case-insensitivity) |
| c4 | `unseamless` / `disempower` / `seam` / `trusted` → exit 0 (leading-boundary anchor + the `trust` carve-out) |
| c5 | two distinctly-named offending pages → exit 1, BOTH named |
| c6 | absent content root → exit 0 with a printed reason |
| c7 | content root with no `.md`/`.mdx` pages → exit 0 with a printed reason |
| c8 | `scripts/test`'s `_verify_site_voice` skips with a reason (return 0) when the gate is absent |
| c9 | a failed page enumeration (PATH-stubbed `find`) → exit 2 with a reason, never a clean report |
| c10 | a page under a relative content root named `a=b` → exit 1, the page named (awk operand parsing) |

c3 asserts the exit code plus exactly ONE named term, never both. That
is deliberate: it keeps c3 green under a first-hit-and-stop weakening,
so that counterfactual isolates c5.

Eight counterfactuals were run against the controls and OBSERVED, not
reasoned about — each deletion restored byte-identically afterwards:

| Deletion | Observed RED |
|---|---|
| the banned-term match loop | c2, c3, c5 |
| weaken to first-hit-and-stop (exit code + summary line intact) | c5 only — the surviving summary still said "2 occurrence(s)", so a line COUNT would have passed |
| the leading word-boundary anchor | c4 only, on `unseamless` → `seamless` and `disempower` → `empower` |
| `_verify_site_voice`'s not-executable guard | c8 only (exit 127, the red-line it prevents) |
| the empty-file-list fail-open | c7 only (`files[@]: unbound variable` under bash 3.2) |
| the absent-content-root fail-open | c6 only (bare `find` error, no reason printed) |
| the enumeration-status check (back to `< <(find … \| sort)`) | c9 only (exit 0, "no .md/.mdx pages … nothing to lint" — the fail-open itself) |
| the `./` operand prefixing | c10 only (exit 0, "1 page(s) clean under a=b" — the offending page never linted) |

`scripts/test verify` runs BOTH: `test-site-voice` in the
`_verify_gate_harnesses` loop (proving the control still works), and
`check-site-voice` itself via `_verify_site_voice` against the committed
pages (proving they still pass it). Both are bash, so neither needs the
zsh guard `test-dev` carries. Long-form site contract: `site/README.md`.

## Pipefail grep guard ([#4233](https://github.com/kuhlman-labs/fishhawk/issues/4233))

**Mechanism.** `grep -q` exits on its first match and closes the read end of
its pipe. A writer that still has bytes to write then gets EPIPE/SIGPIPE, and
`pipefail` turns that into a pipeline FAILURE even though grep MATCHED. Below
the pipe buffer it never fires; above it a first-line match fails every time
(measured 20/20 at a haystack of >= 100 KiB on macOS bash 3.2 + `/usr/bin/grep`,
and >= 160 KiB in the gate image, bash 5.2 + GNU grep 3.8). So
`if ! printf '%s' "$list" | grep -Fxq -- "$x"` reports a false negative once
`$list` outgrows the buffer: that is how `scripts/check-site-ia` reported false
IA violations and flaked verify.

**The rule.** Never pipe into a quiet grep in a script that enables
`pipefail`. Use one of two forms:

- **A here-string**, `grep -Fxq -- "$x" <<< "$list"`. There is no writer
  process, so there is nothing to EPIPE. Production scripts
  (`check-site-ia`, `check-gate-image`, `dev`) use this form.
- **The pipe-only drain helper** the verify harnesses define, exactly
  `grep_q() { local rc=0; grep -q "$@" || rc=$?; cat >/dev/null; return "$rc"; }`.
  It keeps the read end open and drains stdin after grep decides, so it works
  whatever the writer is (`typeset -f`, `_usage 2>&1`, a chained grep). It keeps
  `grep -q`'s exit status, including under `set -e` and inside `if !`.
  **Pipe-only:** with a terminal on stdin the drain blocks, and with an infinite
  writer (`yes |`) it never returns. Each of the 13 harnesses defines its own
  copy; there is no sourced library, because a sourced path adds a resolution
  failure mode.

Dropping `-q` for `>/dev/null` was rejected. It did not reproduce EPIPE on
either grep, but that depends on each grep's internal input handling. The two
forms above are correct by construction.

**`scripts/check-pipefail-grep [SCRIPTS_DIR]`** (default `<repo>/scripts`) is
the guard. `scripts/test verify` runs it over the committed tree as
`_verify_pipefail_grep`, right after `_verify_gate_image_pins` and BEFORE the
`--no-tests` return, so `verify --no-tests` and `--in-gate-image` run it too.
The leg skips with a printed reason when the script is missing or not
executable, which keeps fixture ROOTs from running it. The guard scans the
directory's top-level regular files with a shell glob, so there is no
failed-walk mode. A file counts as a shell script only when its shebang names
`sh`, `bash` or `zsh`, and a whole-line comment is never a finding. Each
finding prints `<path>:<line>: <rule>: <text>`. The rules:

1. **Pipe rule.** This applies in a file that ENABLES PIPEFAIL: any non-comment
   line containing `pipefail` or `pipe_fail` in any letter case, which covers
   `set -euo pipefail` and zsh `setopt pipe_fail` / `PIPE_FAIL`. In such a file,
   a non-comment line matching
   `(^|[^|])\|[ \t]*(command[ \t]+)?[ef]?grep[ \t]([^|;&]*[ \t])?(-[A-Za-z]*q[A-Za-z]*|--quiet|--silent)([ \t]|$)`
   is a finding. That is a single `|` (never `||`), then grep, egrep, fgrep or
   `command grep`, then a quiet flag: `-q`, a cluster holding q, a later `-q`
   token, `--quiet` or `--silent`.
2. **Undefined-helper rule.** This applies in ANY shell file. A `grep_q` call in
   COMMAND POSITION is a finding unless the same file defines the helper (a
   `grep_q() {` or `function grep_q` line, before or after the call). Command
   position means line start, or after `|`, `||`, `!`, `&&`, `&`, `;`, `(`,
   `{`, or one of the keywords `then`, `do`, `if`, `elif`, `else`, `while`,
   `until`. This rule exists because an undefined helper exits 127, so a negated
   assertion (`if ! ... | grep_q ...`) would pass vacuously. A substring
   (`mygrep_q`), an assignment (`x=grep_q`) or a string mention is not a call.
3. **Reasonless marker.** An allow marker with no reason is itself a finding.

**Allow marker.** A line ending in `# check-pipefail-grep: allow <reason>`, with a
non-empty reason, is exempt from BOTH rule 1 and rule 2 on that line. Use it for
a reviewed exception, such as a helper defined in a file this one sources, which
a text scan cannot see. It covers only its own line.

**Exit codes.** **0** means clean, or that SCRIPTS_DIR is missing (fail-open with a printed
reason, mirroring `check-site-ia`). **1** means findings, every one reported before
the single exit. **2** means the awk scan of a file FAILED (fail-closed: an
unscanned file is not a clean one). The awk uses only `[ \t]` classes, and BSD
awk and mawk 1.3.4 (the gate image) give identical results.

**Limitations.** The guard is a text scan, not a shell parser. It MISSES a pipe
at the end of one line with the quiet grep on the next, grep reached through a
variable, an alias or a wrapper, pipefail enabled only in a sourced file, and a
script with no shebang. It OVER-FLAGS matching text in a heredoc body, a string
literal or a trailing `# ...` comment, and it treats any non-comment `pipefail`
token, `set +o pipefail` included, as enabling. An over-flag takes the allow
marker. A miss is for review to catch.

**Testing.** `scripts/test-check-pipefail-grep` runs in `_verify_gate_harnesses`.
It drives the real guard against temp-dir fixtures and asserts each case's exit
code and named output. G1 is the pipe rule at path:line, and G2 is the same line
without pipefail (clean). G3 is a comment, G4 is `||` (not a pipe), G5 the
reasoned marker and G6 the reasonless one. G7 covers every quiet-flag spelling;
G7n checks that non-quiet greps and a defined helper stay clean. G8 is zsh
`setopt pipe_fail` / `PIPE_FAIL`. G9 is an undefined helper in each command
position; G9n checks that non-call mentions stay clean, and G9b that the marker
covers rule 2. G10 is a definition in either form, before or after the call. G11
is the missing-dir fail-open, G12 a PATH-stub `awk` exiting 3 (exit 2), G16
non-shell files skipped, and G17 every finding reported before one exit. G13
EXECUTES every shipped copy of the helper: it extracts each
definition, evaluates it in the file's own shell under pipefail, and pipes a
512 KiB haystack whose first line matches (must return 0, and 1 on a miss).
G14/G14b pin the `_verify_pipefail_grep` skip and failure propagation, and G15
drives `cmd_verify --no-tests` with stubbed legs to show the leg runs after the
gate-image pins and before the early return. The harness is itself a pipefail
script under the guard, so it builds every seeded line from pieces (`$P` for the
pipe, `$GQ` for the helper name) and asserts with here-strings. Its header
records the observed RED of each counterfactual arm.

## Docs-site IA gate (E12.7 / [#2318](https://github.com/kuhlman-labs/fishhawk/issues/2318))

The Starlight sidebar in `site/astro.config.mjs` is declared **explicitly**
rather than autogenerated, which makes it the machine-readable statement of the
information architecture. Astro's own build fails on a sidebar slug that
resolves to no page — but that build runs **only** in the operator-installed
Pages workflow (`site/README.md`), never in `scripts/test verify`. So a page
misfiled out of the IA, or a page added without a sidebar entry, is invisible
in-loop. `scripts/check-site-ia` is the offline substitute.

Two scripts, same shape as the voice gate:

- **`scripts/check-site-ia [CONTENT_ROOT [ASTRO_CONFIG]]`** — the gate.
- **`scripts/test-site-ia`** — the harness that pins it, driving the real
  script against temp-dir fixtures.

### Both directions

The gate enforces the sidebar/content invariant in **both** directions:

- **Forward** — every `{ slug: '...' }` in the sidebar must resolve to a content
  page (slug `a/b` → `a/b.md(x)`, a group-landing slug `g` → `g/index.md(x)`).
  A dangling slug exits 1.
- **Reverse** — every content page must be referenced by a sidebar entry. An
  orphaned page exits 1. The site-root `index.md(x)` (slug `index`) is exempt —
  the homepage is not itself a sidebar entry.

Every violation is reported (naming the slug or the path) before the single
non-zero exit — never first-hit-and-stop.

### Exit codes and fail-opens

Three exit codes: **0** = consistent (or a documented fail-open), **1** =
violations found, **2** = a FAILED page enumeration (distinct from 1 — a failed
walk means the checker does not KNOW what is there, so it fails closed rather
than reporting a clean tree, exactly as `check-site-voice` does).

Two documented **fail-opens** (exit 0 with a printed reason), because verify
runs this unconditionally and it must never red-line a checkout with no site:

- a **missing content root** — nothing to check;
- a **missing astro config** — nothing to check against.

(A content root that exists but holds no pages also fail-opens with a reason —
the same mid-scaffold case the voice gate handles.)

### Parser limitation — READ BEFORE RELYING ON THIS GATE

`check-site-ia` **text-matches** literal `{ slug: '...' }` entries (single- or
double-quoted) out of `astro.config.mjs`; it does **not** parse JavaScript.
Consequently it does not understand, and is silently hollowed out by, any config
refactor to:

- a **commented-out** slug line (`// { slug: '...' }`) — it is still matched as
  if live (harness case c10 pins this documented behaviour);
- a slug behind a **variable** or a **spread** (`...group.items`,
  `{ slug: NAME }`) — not seen at all;
- an **autogenerate**-style sidebar entry
  (`{ autogenerate: { directory: '...' } }`) — not understood.

The current explicit-literal sidebar is exactly what makes the gate work. A
future move to any of the above forms would need this gate rewritten; the same
warning lives in the `check-site-ia` script header.

### Testing

`scripts/test-site-ia` runs twelve cases, one per named behavior: c1 consistent
→ exit 0; c2 dangling sidebar slug → exit 1 (slug named); c3 orphaned page →
exit 1 (path named); c4 both violations reported before one exit; c5 `.mdx`
resolution ANCHORED by a second `.md` page so `page_count` stays non-zero,
forcing a broken `.mdx` enumeration to surface as a dangling-slug violation
instead of silently satisfying the empty-content fail-open; c6 group-landing
`<slug>/index.md`; c7 missing content root → exit 0 with reason; c8 missing
astro config → exit 0 with reason; c9 failed enumeration → exit 2, never a
clean report; c10 the commented-out-slug parser-limitation pin; c11
`_verify_site_ia` skips with a reason (return 0) when the gate is absent; c12
(#4233) the deterministic pin for both membership directions: about 360 pages
whose slugs exceed 256 KiB in total, with the match on the FIRST line, so a
membership test written as `printf "$list" | grep -q` (rather than the
here-string the gate uses) EPIPEs its writer under `pipefail` and reports a
false dangling slug or orphan (see "Pipefail grep guard" below).

`scripts/test verify` runs BOTH: `test-site-ia` in `_verify_gate_harnesses`
(proving the control still works), and `check-site-ia` itself via
`_verify_site_ia` against the committed tree (proving the shipped sidebar and
pages agree). Both are bash and need no zsh guard. Long-form site contract:
`site/README.md`.

## ADR record gate (E78.1 / [#3722](https://github.com/kuhlman-labs/fishhawk/issues/3722))

`docs/adr/` is the in-repo decision record: one file per ADR
(`docs/adr/NNN-slug.md`) with a restricted-YAML front matter and the tracker
body transcribed verbatim, plus `docs/adr/index.json`, the machine index that
reviewers and the architect responder read through repodoc (which cannot list a
directory). The format contract lives in `docs/adr/README.md`; this section is
the gate contract.

Checker and harness entry points:

- **`scripts/check-adr [ADR_DIR]`** — the gate (python3, stdlib only, no
  PyYAML, 3.8-compatible). With no arguments it checks the records, index
  and README Records table in `<repo>/docs/adr`. An explicit `ADR_DIR`
  skips the table by default. Both forms check `topics.json` beside
  `index.json` when present. The success summary reports the matching
  row count or says the table was not compared.
- **`scripts/check-adr --records-table [ADR_DIR]`** — include the table even
  with an explicit directory.
- **`scripts/check-adr --write-index [ADR_DIR]`** — regenerates `index.json`.
- **`scripts/test-adr`** — the bash harness that pins it, driving the real
  script against temp-dir fixtures with a HAND-WRITTEN `index.json` (never one
  produced by `--write-index`, so a broken writer and a broken checker cannot
  agree).

### Offline manual consolidations (#6360)

**Do not use this procedure on live records until the operator resolves
[#5272](https://github.com/kuhlman-labs/fishhawk/issues/5272) and
[#6362](https://github.com/kuhlman-labs/fishhawk/issues/6362).** The latter
tracks the procedure required in the frozen `docs/adr/README.md` before live use.
The [v1 contract](../docs/spec/adr-consolidations-v1.md) and
[literal examples](../docs/spec/examples/adr-consolidations-v1.json) implement
ADR-120 D4 and ADR-113 D2/D3 as amended by
[ADR-171 option 2](https://github.com/kuhlman-labs/fishhawk/issues/6364)
and the [Captain's receipt](https://github.com/kuhlman-labs/fishhawk/issues/6364#issuecomment-7752984442).
The accepted body H is `37554194aaa0366555b38c9d53d13e36251b6febc051631ce90a7d3772397937`.
Items 1 and 5 govern disposition and effects. Item 4 requires whole-line
matching under H of the whole record body. Never trim individual lines,
sections or quotations. The CLI and diagnostics grant no authority and
change no reviewer inputs. Issue role labels confer no authority.

```text
usage: scripts/check-adr [--write-index | --records-table] [ADR_DIR]
usage: scripts/check-adr [--write-index | --records-table] --proof HISTORY BASE INPUTS [ADR_DIR]
```

Use Python 3.8+ and the standard library. A real default checkout needs
working Git even with no signals. The harness also needs Git and local Go
(`GOTOOLCHAIN=local go version` before the eight suites). Keep the executable
with its `adr_*.py` helpers. The checker never fetches or contacts the tracker.
The harness runs the legacy rows, fixtures, text, grammar, history, inventory,
proof, scenarios and CLI integration in order, including nested fixture and
scenario suites. Each must report PASS. The first failed suite stops the gate
with its name and exit status.

#### Operator checkpoints

1. Before proposal verify manual eligibility and the signing cutoff under
   ADR-113 D5/D6 and ADR-148 D4. Recheck `types.adr` in
   [work-management.yaml](../.fishhawk/work-management.yaml). At `7f00436f`
   it has neither `ratify` nor `record.signed_from`. Stop if eligibility is
   unclear or signing is required. Product ratification
   and decision overrides (including `--decision`) are refused. Show adoption,
   exceptions, completeness and proposed relations in the draft. Check that
   the self-contained Decision fits the declared record budget. Include every
   governing clause, condition and qualification, including adopting text
   for adoption by reference and every decision clause for full supersession.
   Quote adopted wording where it appears, including Recommendations and
   Amendments. Headings only organize clauses. Stop if verbatim text cannot
   carry the result. Occurrence proves neither adoption nor completeness.
2. Before rendering declare `adr_id` (ADR-NNN), positive `block_count` and
   `source_commit` (one full lowercase default-branch commit P) independently
   of the draft. Keep the reviewed body. Use one exact `## Decision` with
   `### Consolidated clauses` first, then only H3–H6 headings, blanks and
   quoted blocks. Start each with e.g. `> adr-quote: ADR-001 ["## Decision"]`,
   a bare `>`, then contiguous whole lines prefixed by `> ` (bare `>` for
   empty lines). Preserve indentation and punctuation. Use unique successive
   headings from H2 and separate blocks by a blank line or heading. Outside
   unquoted backtick or tilde fences either marker triggers checking.
3. Render D2 Status and insert only the exact manual disposition from
   [item 1](../docs/spec/adr-consolidations-v1.md#item-1-preserve-the-reviewed-decision)
   followed by two LF bytes before the reserved heading. Use one valid UTC
   render date for Status, disposition and D3 `date`. Preserve the rest
   under H. Compute `final_body_sha256` over the transcription after front
   matter, matching H1 and separator (CRLF to LF once, trim final Unicode
   White_Space, append one LF, SHA-256 of UTF-8). Put exactly these four
   fields in independent UTF-8 JSON and the candidate companion. Check the
   exact final with its companion in a disposable complete candidate.
   Compare the Decision with the unchanged Go reader. **Stop on excerpt
   mismatch**, missing or ambiguous excerpt or tool failure. Go uses
   column-zero boundaries and joins further Decision or Decisions headings
   case-insensitively. Equality proves only byte agreement. Automatic bridge
   tests use a fixture reader in isolation. Only the explicit
   `--compare-excerpt` rehearsal reads the real Go source.
4. Before approval **and again before first application**, refresh BASE (B)
   to the current default-branch commit. Check the tracker for unrecorded
   changes and compare the ratified bodies. Require the same valid accepted
   sources at P and B, unchanged bodies and unchanged amendment and
   supersession links in both directions. Run the complete check at both
   checkpoints. Local ancestry cannot prove freshness or tracker parity.
   Stop on missing proof, mismatch or failure.
5. Before approval post the expectation, result and H(final body) on the
   issue. The Captain must explicitly approve the hash, ID, count and commit
   for the stated verdict. Require equality of all four before applying.
   Include all four in the ratification comment and commit them beside the
   record in `consolidations/NNN.json`. This companion checks drift only.
   It provides neither approval nor a signed sidecar.

D3 takes date and initial status solely from the first nonblank Decision
line. Quoted verdicts are historical. Require `superseded_by: []` at first
application for either verdict. Later legitimate supersession of an accepted
record is allowed. Require one unquoted, unfenced line in `## Consequences`
with ordered JSON string arrays. Only document-final whitespace may follow
the final array on that line. For example

```text
- **Record metadata.** amends: ["ADR-001"]; supersedes: ["ADR-002"]; applies_to: ["manual/**"]
```

Check `applies_to` for both verdicts. Acceptance enacts exactly the declared
links, with reciprocal `amended_by` preserving status and `superseded_by`
setting the partner's status to superseded. Rejection preserves the proposal
in the body, with empty outgoing `amends` and `supersedes`, no reciprocal
effects and unchanged partner statuses. Check actual values in records and
index, including uncited partners. No new fields. Quoted rules retain their
original authority, dates, limits and precedence. Supersession replaces only
the reference. No omission or quotation revives displaced law. On discrepancy
the pinned source prevails within its original authority. Stop and resolve
drift separately. Never repair an applied Decision in place.

#### Evidence and remedies

- With `--proof` use only the separate local checkout HISTORY, full BASE OID
  and external INPUTS. Supply `INPUTS/expectations/NNN.json` for the full set
  and `INPUTS/drafts/NNN.md` (reviewed body only) for each new ID only.
  Keep HISTORY and INPUTS each physically separate from the candidate.
  Supply single-link regular files without aliases, symlinks or nested
  entries. An explicit ordinary directory symlink still selects its target.
  Require P equal to B or a proven ancestor. Retain all objects.
- An explicit ADR_DIR without proof is isolated, even inside a checkout.
  Otherwise the physical script root selects history. A `.git` directory or
  linked-worktree gitfile requires a verified top level and a single capture
  of the direct `refs/remotes/origin/main` as B. Only B's committed tuples
  supply implicit evidence. No parent, cwd, HEAD or working copy fallback.
  An export without `.git`, signals or independent evidence needs no Git.
  A proven absent ref also permits ordinary checks. Signals without history
  fail. A broken checkout or uncertain ref read is an operational error.
- Inventory markers, companions, independent expectations and B before any
  empty success. Require exactly one record and companion per ID. A new ID
  must be absent at B and requires external proof. Established pairs must
  match B. Without independent inventory total erasure cannot be detected.

A readable B can be stale. The isolated gate may mirror local `main` if
upstream mirroring fails. Before #5272 coordinate in-flight runs and verify
B against current main externally. Stop on disagreement. Report the captured
B OID and inspect both directions (`C-d4-expect`, exit 1).

- If B lacks the candidate pair, first application needs independent proof,
  or B may predate an established pair (`C.end-to-end/default-first`).
- If B has the pair, a deletion and an older candidate can look identical.
  After first application unrelated branches behind main can fail on both
  omissions (`C.end-to-end/behind-baseline`).

Inspect actual deletions and stale refs. Have the operator refresh stale
history, integrate current main or restore omissions as appropriate and
recheck. Never auto-update, substitute HEAD or silently accept disagreement.

Stdout lists every block in order with file, physical line, ID, ordinal,
source, escaped section, pin, known span and outcome. A match is
`occurrence evidence only`. Success includes the tuple, verdict and date.
Failures have stderr summaries. Exit 1 includes `C-d4-history` for missing
or demonstrably invalid objects (deleted or corrupt), `C-d4-expect` for
inventory or tuple disagreement, `C-d4-source` for invalid sources (including
ordinary `C-accepted`) or changed first-use facts, `C-d4-section` and
`C-d4-quote` for pinned occurrence, and `C-d4-drift` for lost current
sections or quotations at B or in the candidate. Later status or valid
link changes alone preserve historical proof. See the [diagnostic
classes](../docs/spec/adr-consolidations-v1.md#results) for syntax,
draft, status and relation errors. Exit 2 covers usage and `FAILED` tool
or I/O errors including ownership and repository read failures.
For missing history supply separate proof and restore complete local objects
and ancestry externally. For operational errors repair Git, checkout, refs,
ownership or read access before retrying. Exit 0 means all eligible checks pass.

#### Synthetic rehearsal

From the repository root, use a fresh empty directory per recipe. The
fixture command only prepares data. This example checks three blocks for
ADR-901 and compares the 475-byte Decision. The digest command is specific
to this LF fixture's two blank separators and already normalized body.

```sh
d="$(mktemp -d)"
scripts/test-adr-consolidations --fixture accepted-links "$d"
python3 -I -c 'import hashlib, pathlib, sys; print(hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes().split(b"\n\n", 2)[2]).hexdigest())' "$d/nested/records/901-manual.md"
scripts/check-adr --proof "$d/history" "$(cat "$d/base")" "$d/proof" "$d/nested/records"
scripts/test-adr-consolidations --compare-excerpt "$d/nested/records/901-manual.md"
```

Expect exit 0, three matches, `ADR-901 accepted 2026-12-15` with the
independent tuple, and `excerpt equal (475 bytes)`. For a mismatch run

```sh
d="$(mktemp -d)"
scripts/test-adr-consolidations --fixture one-byte "$d"
scripts/check-adr --proof "$d/history" "$(cat "$d/base")" "$d/proof" "$d/nested/records"
```

Both hashes and the draft agree. Expect exit 1, `C-d4-quote` at ADR-901
line 33, block 2, naming ADR-001, the Recommendation child section and pin.
Blocks 1 and 3 match. There is no clean summary.

Use the same setup from the repository root with a fresh directory and
replace `accepted-links` with each fixture below. Run only the indicated check.

| Fixture | Check | Expected result |
|---|---|---|
| `first-body` | Same `--proof` command | 1, `C-d4-source` on block 3 for changed ADR-002 body H at B |
| `first-links` | Same `--proof` command | 1, `C-d4-source` on block 3 for changed ADR-002 `amended_by` at B |
| `later-successor` | Same `--proof` command | 0, three matches and original accepted verdict after supersession |
| `deleted-object` | `"$d/repo/scripts/check-adr"` | 1, `C-d4-history` for missing P on all three blocks |
| `missing-draft` | Same `--proof` command | 1, `C-d4-expect` for missing reviewed draft |
| `indented`, `extra-decision` | Same `--compare-excerpt` command | 1, `excerpt differs` with both excerpts |

Run `python3 -I scripts/test-adr-consolidations C.docs` to check the examples,
`scripts/test-adr-consolidations C.propagate` to check dispatch or omit the
selector for all integration cases. Each scenario is also selectable as
`C.end-to-end/CASE` from a foreign working directory using the script's path.

#### Live-use blockers

Under #5272 the operator must provision independent inputs for first
application (the no-argument gate lacks them), then ongoing history at
B and every pin including ancestry. Resolve shallow go-test PR jobs and
behind-main refusals before live use. Both callers in
[checkadr_test.go](../backend/internal/decisionrecord/checkadr_test.go)
also need resolution. Block reports conflict with their output contracts.

- `TestShippedTopicMap` requires exact stdout (optional map line then the
  Records summary) and empty stderr on success.
- `TestCheckADRTopicsParity_CoverageOnRealRecords` requires two success
  lines starting with the map result, empty stderr, and only the expected
  coverage diagnostic with a single stderr summary on refusal. Its explicit
  copy needs companions and independent proof.

### Checks

Records are every non-recursive `*.md` in `ADR_DIR` except `README.md`. The
gate prints each violation as `check-adr: <file>: [<class>] <message>` before
one non-zero exit. Topic shape is the sole exception to collecting every
violation. The gate collects record and index violations before deciding
whether to check the table and topic map.

- **C-frontmatter** — line 1 is `---` and a closing `---` line exists.
- **C-grammar** — every front-matter line is `key: value`; the key is known;
  no duplicate key; list keys take a JSON array, scalar keys do not; `date` is
  a real `YYYY-MM-DD` date.
- **C-required / C-status-present** — `id`, `title`, `status`, `issue`,
  `supersedes`, `superseded_by`, `applies_to` are present (lists even when
  empty). A missing `status` reports as C-status-present. `amends` and
  `amended_by` (E78.13 / #4471) are OPTIONAL list keys: absent means `[]`, so
  only a record that states an amendment carries them; C-grammar still
  requires a list when present.
- **C-file** — every non-README `*.md` is named `NNN-slug.md`; anything else
  is a stray file.
- **C-id** — `id` is `ADR-NNN` and equals `ADR-` + the filename prefix.
- **C-title-length** (#4699) — a record numbered ADR-119 or higher
  (`TITLE_RULE_FROM`) has a `title` of at most `TITLE_MAX_CHARS` = 100
  characters, counted as code points (Python `len(str)`, the unit of Go's
  `utf8.RuneCountInString`); ADR-001 – ADR-118 are grandfathered, and a
  malformed id is left to C-id. The limit equals
  `decisionrecord.MaxRenderedTitleChars`, the length the architect persona's
  index rendering cuts a title to, so a record that passes is never cut there
  (`TestTitleCapMatchesCheckADR` pins the two). `--write-index` refuses on it
  like any record check.
- **C-status-set** — a PRESENT `status` is in
  `{proposed, accepted, rejected, superseded, unknown}`.
- **C-unique** — ids are unique across records.
- **C-ref** — every `supersedes` / `superseded_by` / `amends` /
  `amended_by` id names an existing record other than the record itself.
- **C-recip-fwd / C-recip-rev** — `A.supersedes ∋ B ⇔ B.superseded_by ∋ A`,
  one branch per direction; both skip targets C-ref rejects, so C-ref is
  isolated.
- **C-amend-recip-fwd / C-amend-recip-rev** — `A.amends ∋ B ⇔ B.amended_by ∋
  A`, one branch per direction, skipping targets C-ref rejects. Unlike the
  supersession pair (which skips a partner missing its REQUIRED key, already a
  C-required violation), a partner WITHOUT the optional key reads as `[]` and
  is reported.
- **C-amend-exclusive** — one record names the same id in `supersedes` AND
  `amends`, or in `superseded_by` AND `amended_by`. A record cannot both
  supersede and amend the same ADR; a stated supersession, even partial,
  takes precedence (`docs/adr/README.md` § "Field semantics").
- **C-superseded** — `status: superseded` requires a non-empty `superseded_by`.
- **C-accepted** — ordinary `status: accepted` requires SOME section whose heading
  matches `^#{1,6}\s(?:[^/\n]*/)*\s*Decision\b` (case-insensitive: `Decision`
  starts the heading OR a slash-separated part of it, so
  `## Recommendation / Decision` counts while `## Decisions already made` and
  `## The deferred decision (this ADR)` do not) to carry an acceptance word
  (`accepted|approved|ratified|recorded|decided|adopt|adopted`, whole word)
  after lines that are ENTIRELY ONE italic span with no inner delimiter
  (`^(_[^_]+_|\*[^*]+\*)$`) are removed — a line holding two spans around text,
  such as `_Note:_ Accepted as drafted _(see addendum)_`, is kept. The cost of
  that tightening is stated: an italic placeholder with an inner `_` or `*` is
  no longer stripped, so it can satisfy the backstop; the strip can only KEEP
  more lines than the earlier greedy form, so it cannot fail a record that
  passed. A section runs to the next heading of the same or higher level; `#`
  lines inside fenced code blocks are not headings. A necessary-condition
  backstop, not proof. The pattern is written UNAMBIGUOUSLY (E78.3 / #3724):
  each repetition ends at a `/` its body cannot contain and the single leading
  `\s` leaves no whitespace run two quantifiers could share, so a failing match
  is linear. The E78.2 form `^#{1,6}\s+(?:[^/\n]*/\s*)*Decision\b` was
  exponential on repeated ` /`, and `^#{1,6}\s+(?:[^/\n]*/)*\s*Decision\b`
  quadratic on a long whitespace run; an exhaustive fuzz (recorded in the
  harness header) found the three match the same headings.
- **C-applies** — every `applies_to` entry has a non-empty literal stem (text
  before the first of `* ? [ {`, minus one trailing `/`) that occurs in the
  record body as a BOUNDED path token (`stem_bounded`), case-sensitively. The
  character AFTER the occurrence must not be `[A-Za-z0-9_-]` (so `cli` is not
  satisfied by `clients`); the character BEFORE it must not be `[A-Za-z0-9_./-]`
  (so `cli` is not satisfied by `backend/internal/cli/`), unless that character
  is a `/` which itself starts a root-anchored path — the one before it is
  absent or not a path character — so `` `/cli/**` `` and
  `` `/backend/sqlc.yaml` `` (ADR-013, ADR-002) still name their stems; every
  occurrence is tried, so one bounded mention among unbounded ones passes.
  **Known limit:** a `.` after the stem is accepted, so `backend/**` is
  satisfied by a body that only says `backend.go`; the trailing set omits `.`
  deliberately, because a sentence-final mention (`lives under infra/terraform.`)
  must keep working. Like the rest of the gate this is a backstop against an invented path, not a
  tree match.
- **C-index / C-index-missing / C-index-extra / C-index-stale** — `index.json`
  parses as `{"schema_version": "adr-index-v1", "records": [...]}` with
  well-formed, path-unique entries (exactly the required fields plus any
  subset of the optional `amends` / `amended_by`; any other key is refused);
  then, keyed by PATH (never id): a record with no entry, an entry naming no
  record file, an entry field disagreeing with the record's front matter
  (named). A missing `index.json` while records exist is C-index-missing.
  Comparison is semantic, list order significant; a required field the record
  fails to declare is left to C-required / C-grammar, and an optional field
  reads absent = `[]` on BOTH sides.
- **C-table / C-table-missing / C-table-extra / C-table-stale** (#5061) —
  compare only after all record and index checks pass. Otherwise table mode
  prints `Records table was not compared` on stderr with no table diagnostics.
  - C-table covers an absent `README.md`, invalid structure or rows, and
    duplicate paths. Exactly one line must equal `## Records`. Stop before
    the next level-1 or level-2 ATX heading (up to three leading spaces) or
    at EOF. The first non-empty line must be `| ID | Title | Status | Issue |`,
    immediately followed by `|---|---|---|---|`. Every line thereafter is a
    row until an empty line or section end. Only empty lines may follow in
    that section. Split on LF alone, preserving CR even on a single CRLF row.
  - Each row starts and ends with a pipe and has four non-empty cells padded
    with exactly one space per side. Use `[ADR-NNN](NNN-slug.md)`, the escaped
    title, a backticked status token and an Issue link of the form `[#N](https://…)`
    (positive decimal without leading zeros, shape only). Link targets
    exclude whitespace and parentheses. Row order and Issue values are
    never compared.
  - Render the exact indexed title with the reversible
    [Records table spelling](../docs/adr/README.md#records-table-check).
    Empty is `\e`, backslash is `\\` and pipe is `\|`. Keep interior ASCII
    spaces. Use lowercase `\uXXXX` for a space in the first or last position,
    all non-space whitespace, controls and lone surrogates. Preserve every
    other character.
  - Key canonical rows by `docs/adr/` plus the ID link target. Skip comparison
    of a duplicate after reporting it. An entry without a row is
    C-table-missing, a row without an entry is C-table-extra, and each
    differing ID link text, escaped title or status is C-table-stale.
    Edit the README row to match `index.json`.

After the table step, the gate checks an optional
[`ADR_DIR/topics.json`](../docs/spec/adr-topics-v1.md) if the records and
index passed. A stale table still allows all map checks. Without a map,
output is byte-for-byte unchanged. If a map exists but records or the index
failed, the stderr summary appends
`; the topic map was not checked (it is checked once the record and index checks pass)`.

- **C-topics-shape** — report exactly the first shape error in document
  order and skip all semantic checks. Require one strict UTF-8 JSON document,
  exact decoded keys, the declared types and version, valid names and ids,
  non-empty path lists, unique names and unique ids within each list.
  Reject unknown keys and decoded duplicates as encountered, before checking
  required keys at object end. For example, `Standing` in place of `standing`
  yields one unknown-key error. A later syntax error or trailing data cannot
  mask an earlier field error. The JSON decoder keeps numbers as non-string
  values without converting their digits. It rejects non-finite constants
  and excessive nesting. These errors produce one diagnostic without a
  traceback.
- **C-topics-glob** — each path must be a non-empty glob accepted by
  `spec.Predicate.Validate`.
- **C-topics-ref** — every topic and standing id must exist in the index.
- **C-topics-coverage** — every record from ADR-121 onward
  (`TOPICS_RULE_FROM`, ADR-120 D2) needs a topic or non-empty `applies_to`.
  Standing alone does not count. This is a repository check only.

For a well-shaped map the gate reports **all** glob, reference and coverage
violations. Each diagnostic fits on one line, for example
`check-adr: docs/adr/topics.json: [C-topics-shape] at "": unknown key "Standing"`.
The location is a JSON-quoted RFC 6901 pointer. Key errors name the containing
object, value errors the field or array element, and syntax, encoding and
coverage errors the root (`""`). The gate limits the length of quoted input
and escapes it as JSON. Type errors identify the rejected scalar or container
kind. Numeric tokens retain up to 80 characters of their original spelling.
A valid map adds one stdout line before the summary,
`check-adr: <path>: topic map valid (N topic(s), M standing record(s))`.

### Exit codes, fail-opens, `--write-index`

- **0** means consistent. Both fail-opens still print a reason and exit 0,
  even in table mode, if history selection and census pass without signals
  and `ADR_DIR` is absent or contains neither records nor `index.json`.
- **1** means violations, including a missing README in table mode.
- **2** means usage, tool, enumeration, read or write failure. This includes a regular
  file as `ADR_DIR`, an unreadable record or index, or a table read that
  encounters invalid UTF-8, a dangling symlink, a non-regular file or another
  I/O error. Unreadable, dangling or non-regular topic maps also exit 2.
  Invalid UTF-8 in a map is a shape violation (exit 1). Both readers open
  in nonblocking mode, check the opened descriptor with `fstat` and read
  that same descriptor. Both accept symlinks to regular files, including
  targets outside `ADR_DIR`. An index read failure prints a stderr refusal
  after any block reports. A map read failure preserves earlier table diagnostics.
  Usage errors also exit 2 before any write. The gate prints usage on stderr
  for an incomplete or misplaced `--proof`, an unknown `--` flag,
  a repeated flag, `--write-index` combined
  with `--records-table` or more than one directory.

`--write-index` runs every record check including proof, skips index comparison and
never opens `README.md` or `topics.json`. On any record violation it refuses
with exit 1 and writes nothing. Otherwise it writes
`json.dumps(obj, indent=2, ensure_ascii=False)` + newline, records sorted by id,
through an exclusively created `index.json.tmp` and rename. On failure it
exits 2 and cleans up only its own temp file.
The optional `amends` / `amended_by` fields are written only when non-empty,
between `superseded_by` and `applies_to` (omit-empty): always-present keys
would add ~4 KB to the index, spent against its 48 KiB (49,152-byte) index
budget (1.5x the 32 KiB resolver cap), which `backend/internal/decisionrecord`'s
`TestShippedIndex_WithinInjectionCap` asserts.

### Testing

`scripts/test-adr` runs one case per named branch, each asserting the exit
code AND that the output names the file plus the offending key or value;
single-violation cases also assert the output carries ONLY the intended class
tag. h1 valid → 0; h2 missing status; h3 `bogus` status; h4 id/filename
mismatch (partner link co-mutated so only C-id fires); h4b malformed id; h5
duplicate id; h6/h7 one-way supersedes forward/reverse; h8 dangling reference;
h9 index omits a record; h10 index lists a missing file; h11 index stale on
status; h12 placeholder-only Decision; h13 no Decision; h14 superseded without
successor (partner link co-mutated so only C-superseded fires); h15/h15b
invented / empty `applies_to` stem; h15c `dir/**` matching a body naming `dir`;
h16a/b/c unterminated / missing front matter, unparseable line; h17 stray
`notes.md`; h18/h18b missing / empty `ADR_DIR` → 0 with reason; h19 `ADR_DIR`
a regular file → 2; h20 `--write-index` on a stale index, then a clean check;
h21 `--write-index` refusal leaves `index.json` byte-identical; h22
`_verify_adr_records` skips with a reason when the gate is absent; h23–h27
unknown key, duplicate key, scalar-vs-list both ways, invalid date, self
reference; h28 two Decision sections, placeholder first → 0; h29 missing
`index.json`; h30a–d malformed index; h31a/b index read / write failure → 2;
h31c unreadable index with a stray record leaves stdout empty;
h32 a `#` line in a fenced block is not a heading; h33 the stem `cli` only
inside `clients` (trailing boundary), h33b a root-anchored `` `/cli/**` `` →
0, h33c `cli` only as the tail of `backend/internal/cli/` (leading boundary);
h34 `_Note:_ Accepted as drafted _(see addendum)_` is NOT stripped → 0, h34b a
single-span `*To be recorded.*` IS stripped; h35 `## Recommendation / Decision`
is a Decision heading → 0, h35b / h35c `## The deferred decision (this ADR)` /
`## Decisions already made` are not (precision pins); h36 (a level-6 heading of
10,000 ` /` with no `Decision`) and h36b (one of 100,000 spaces), each appended
to the ACCEPTED fixture record so `DECISION_RE` runs on it, must pass inside a
5s watchdog (`run_check_bounded`: python3 `subprocess.run(timeout=5)` kills the
child and the case sees exit 124). The bound covers the WHOLE `check-adr`
invocation, so a RED names a super-linear regression in whichever per-line
pattern changed, not necessarily `DECISION_RE`. The header records every
counterfactual run against the gate (CF28–CF35 cover the E78.2 hardening: each
bounded-stem condition, the placeholder regex and each of its alternatives, and
the Decision-heading widening in both directions; CF36/CF37 the two regex
ambiguities h36/h36b isolate; CF38–CF45 the E78.13 amendment relation;
CF46–CF50 the #4699 title rule: the branch made a no-op, the `>= 119` threshold
moved to `> 119` and to `>= 118`, the length counted in UTF-8 bytes (RED under
both the default locale and `LC_ALL=C`), and `>` relaxed to `>=`).
The amendment cases (E78.13 / #4471): h37 dangling `amends` and h38 self
`amended_by` (C-ref); h39/h40 one-way `amends` / `amended_by` where the
PARTNER has no such line at all (C-amend-recip-fwd/rev, isolating
absent-reads-`[]`); h41 the same id in `supersedes` + `amends` and in
`superseded_by` + `amended_by`, reciprocals consistent (C-amend-exclusive);
h42 a scalar `amends` (C-grammar); h43 the index entry omits a record's
`amends` (C-index-stale); h44 an unknown index key beside the optional ones
(C-index); h45 a valid reciprocal amendment with the keys only on the two
linked entries → 0; h46 `--write-index` writes the keys on the linked entries
and on no other.
The title-rule cases (#4699) add a standalone `<NNN>-delta.md` through
`add_numbered`, whose front-matter title is JSON-quoted (so spaces and
non-ASCII never trip C-grammar's bare-token form) and whose index entry carries
the identical title (so C-index stays silent): h47 ADR-119 with a 101-character
title (ONLY C-title-length, naming the file and the length); h48 the
grandfathered ADR-118 with a 249-character title → 0; h49 ADR-119 with exactly
100 `é` (200 bytes) → 0, pinning the inclusive boundary and code-point
counting.

The Records fixture (#5061) puts a Field semantics table before Records and
a Records-shaped ghost table under Status unknown after it. The `test-adr`
header records the fixture, mutation and observed failure for CF51–CF84.

- h1t checks both section boundaries. h1u reorders rows, changes the Issue
  link and ends the section with an indented level-1 heading. A stale row
  passes with an explicit directory (h1n) and fails with no arguments (h64).
- h50–h50f each check matching and stale spellings for pipes, edge spaces,
  line breaks, literal escapes and backslashes, empty titles, Unicode
  whitespace, controls and lone surrogates. h51–h53 isolate stale status,
  title and ID. h54a–c cover missing, extra and mistargeted rows. h55/h55b
  reject identical and conflicting duplicates.
- h56a–o keep both valid rows while inserting a malformed row or content
  after an empty line. h56k gives just one data row a CRLF ending.
  h57–h59 cover absent, repeated and empty sections, bad or displaced headers,
  bad or missing delimiters and a missing README.
- h60a–d require exit 2 for a directory, invalid UTF-8, a FIFO under the
  watchdog and a dangling symlink. h60e swaps the path at `fstat` and still
  expects the stale row from the original descriptor.
- h61a checks that the writer preserves README bytes when the row disagrees
  with both the old and regenerated indexes. A plain check then passes and
  table mode still reports the stale status. h61b checks bounded success
  without blocking or refusing on a FIFO. It cannot detect an ignored
  nonblocking open. h63a–e reject combined, unknown and repeated flags and
  an extra directory. h63a also compares the index bytes before and after.
- h30c and h44 use `expect_index_only` in place of `expect_has` to exclude
  every non-index tag. h9t, h10t, h11t, h29t, h30at–h30dt, h43t and h44t
  rerun the index failures with `--records-table` and a stale beta row.
  h47t does the same with a clean index and only C-title-length. Every
  rerun requires the skip message and excludes table diagnostics.

The topic cases t1–t14 cover valid and absent maps (t1–t2), exact keys,
duplicates, shape order, types, encoding and bounded diagnostics (t3–t5),
globs, references and coverage at the cutoff (t6–t9), independent table
and topic failures in that order (t10), skipped checks after record or index
failure (t11), writer isolation (t12), nonblocking reads and descriptor
identity (t13), and a nested directory (t14).

[`checkadr_test.go`](../backend/internal/decisionrecord/checkadr_test.go)
runs the shipped extensionless script as `python3 -I scripts/check-adr ADR_DIR`.
It compares the Go and script diagnostics rung by rung, checks all 30,941
patterns of length zero through four over a 13-character alphabet against
`spec.Predicate.Validate`, and tests coverage on copies of real records.
It also checks nested discovery and runs the no-argument gate on the
shipped tree. Missing Python fails the tests.

`scripts/test verify` runs BOTH: `test-adr` in `_verify_gate_harnesses`, and
`check-adr` itself via `_verify_adr_records` (immediately after
`_verify_site_ia`) against the committed tree. `_verify_adr_records` skips with
a printed reason when `scripts/check-adr` is missing or not executable. A host
without python3 fails the gate closed (exit 127) rather than skipping —
`scripts/test verify` already requires python3 for `check-coverage.py`.
`scripts/test-verify-scope` a10 asserts both legs run in scoped and unscoped
mode.

## Helm chart render gate (`scripts/test-helm-render`, E62.2 / #2301)

The fourth entry in `_verify_gate_harnesses`. `deploy/helm/fishhawk` is
almost entirely YAML defaults and rendered identifiers whose correctness
no compiler enforces, so this is the only machine check that the chart
still renders what the docs claim. It drives the REAL chart through
`helm template` / `helm lint` and asserts on SHIPPED RENDERED OUTPUT:

| Case | What it pins |
|---|---|
| r1 | `values-prod` renders, the copy-paste caveat is gone, and the DERIVED `FISHHAWKD_EXTERNAL_URL` / `FISHHAWKD_OAUTH_CALLBACK_URL`, ingress class, TLS host and cert-manager issuer match the chosen hostname (plus a cross-check that the derived callback PATH is the one `backend/cmd/fishhawkd/` registers) |
| r2a–r2f | one case per named failure mode of `fishhawk.validateSecretContract`: chartManaged field ABSENT, the same field an EMPTY STRING (deliberately distinct — present-but-empty must not pass), externalSecrets `data[]` not covering a required key, empty `existingSecret`, the dotted PEM key participating in the contract at all, and (r2f) the WHOLE `secrets.values` map overridden to null — which `index` would answer with a raw `index of untyped nil` trace, so the guard substitutes an empty dict and r2f asserts the NAMED message and the ABSENCE of that trace |
| r3 | requests AND limits on the fishhawkd container and the migrate Job |
| r4 | migrate Job `restartPolicy: Never`, `backoffLimit: 2`, `activeDeadlineSeconds` omitted by default, and `fishhawk.validateMigrateTiming` rejecting a too-tight deadline naming BOTH numbers — including THE BOUNDARY: the derived time-to-Failed is a LOWER bound, so a deadline EQUAL to it (`=210`) is rejected (`le`, not `lt`) while `211` renders, making the boundary a decided behaviour rather than an artefact of the operator chosen. `activeDeadlineSeconds=0` is pinned as UNSET (no field emitted), not a zero-second ceiling |
| r5 | the `envFrom` wiring across allInOne / split-api / split-worker / migrate Job, the cell keys landing in the ConfigMap vs the credential contract, `FISHHAWKD_DATABASE_URL` per profile against the path that profile uses, and the PEM's dotted key being a Secret key + projected FILE but never an env key. The ref assertions are STRUCTURAL, not substring: `yaml_block` extracts the container's `envFrom:` block and `envfrom_ref` reads the `name:` under each `configMapRef:`/`secretRef:` entry, so a Secret still referenced only by the PEM volume — or a move to explicit `env` + `secretKeyRef` — reddens the case instead of satisfying it. The `FISHHAWKD_DATABASE_URL` per-profile assertions are scoped to the container's own `env:` block for the same reason. The three PEM assertions render a SYNTHETIC App-enabled `chartManaged` fixture, NOT `values-local`, because the local profile deliberately ships the GitHub App OFF since #2914 (see r16); reading `values-local` here would go green-for-the-wrong-reason today and red once the placeholder is gone |
| r6 | every profile renders (local, prod, single-tenant, cell), cell additionally under all three secret modes |
| r7 | `helm lint` per profile |
| r8 | the Mode-1 fail-closed case: a HALF-CONFIGURED `singleTenant` profile (fields set, `accountKey` empty) is emitted UNCHANGED and the account key is neither dropped-and-defaulted nor silently benign, so fishhawkd's documented startup refusal stays reachable |
| r9 | `NOTES.txt` CONTENT via `helm install --dry-run` (`helm template` executes but does not emit NOTES, and `--show-only` cannot select it): the operator-facing env-key list is DERIVED from `fishhawk.secretKeySpec` rather than hand-authored, and the key-confirmation command inspects key NAMES only — the assertion is scoped to the runnable `kubectl` lines and rejects `jsonpath` / `-o yaml` / `-o json`, any of which would print every base64-encoded credential |
| r10 | the OAuth trio POSITIVE + OFF posture (E69.4 / #2915): `FISHHAWKD_OAUTH_CLIENT_ID` + callback + `chartManaged` secret land TOGETHER for `values-local` and `values-prod` (id present, callback DERIVED from the host), and the OFF posture — no client id + an ENABLED ingress — renders NO client id, NO callback, and succeeds with `secrets.values.oauthClientSecret` ABSENT (the derived-requiredness discriminator; the client-id gate on the callback derivation stops a lone callback key that would make fishhawkd exit) |
| r11a–r11i | one case per named failure mode: `fishhawk.validateOAuthTrio` (i) id set + callback empty (message names BOTH ways out — explicit `config.oauthCallbackUrl` or the ingress derivation), (ii) callback set + id empty, (iii) `chartManaged` secret supplied + id empty and (iii) externalSecrets `data[]` maps the secret + id empty, plus (r11e) id set + `chartManaged` secret ABSENT which surfaces via `validateSecretContract`'s DERIVED requiredness — one message per condition, not two guards racing. Also: (r11f) the just-client-id path surfaces the callback remedy, not the secret-contract message (ordering proof); (r11g) an explicit-null `config.oauthClientId` is treated as OAuth-off and renders with no client-id key emitted; (r11h) the externalSecrets counterpart of r11e — id set + `data[]` present WITHOUT the OAuth mapping fails via `validateSecretContract`'s externalSecrets-branch DERIVED requiredness, with neither trio message present; and (r11i) the same fixture WITH the mapping added renders (proving r11h fails on the missing mapping, not on an unrenderable fixture) |
| r12 | `config.extraEnv` passthrough renders verbatim (string/int/bool coerced to a quoted string, `helm lint`-clean), the collision guard fails naming a key that shadows a chart-managed key, the identifier guard fails naming a non-`^[A-Za-z_][A-Za-z0-9_]*$` key, and the ANTI-DRIFT loop renders an all-config-keys ConfigMap, extracts every emitted `FISHHAWKD_*` key at KEY position, and asserts `--set config.extraEnv.<KEY>=x` collides for EACH — so a key added to `configmap.yaml` without a `fishhawk.managedConfigKeys` entry reddens the gate. The fixture enables an ingress + client id so the DERIVED keys are in scope. r12g is the REVERSE loop (#2969): it source-parses the define's `list` literal for every quoted string (not just FISHHAWKD_*-shaped tokens, so a malformed entry is caught rather than filtered out), asserts a non-vacuous FISHHAWKD_ADDR sentinel, asserts the extracted count EQUALS the emitted-key count, and fails naming any listed entry the fixture never emits — so a stale/misspelled `fishhawk.managedConfigKeys` entry reddens too, pinning equality (list ⊆ emitted ⊆ list) instead of a one-directional forward guard |
| r13 | CROSS-BOUNDARY: greps `backend/cmd/fishhawkd/` for `FISHHAWKD_OAUTH_CLIENT_ID` and the all-three-or-none refusal text, pinning the chart's joint-validation claim to the `serve.go` contract it mirrors (the technique r1 uses for the callback path) |
| r14 | the GitLab family (E45.32 / #2922): GitHub-only ConfigMap/Secret carry no `FISHHAWKD_GITLAB_*` key, a complete GitLab config renders all five ConfigMap keys + three Secret keys, and one case per named `fishhawk.validateGitLabOAuthTrio` branch + derived-requiredness + the explicit-null edge. The GitHub-only claim (r14a) is asserted over the WHOLE render — every manifest template that renders under `values-local` (chartManaged mode, so `externalsecret.yaml`'s own mode guard keeps it OUT of this render — see the r14a header comment) via a plain `render` with no `--show-only`, plus NOTES.txt separately via the `notes()` helper (`helm template` never emits NOTES.txt and `--show-only` cannot select it, so a manifest-only render is structurally blind to it) — so a GitLab key leaking into any other ACTIVE non-Secret template or into NOTES.txt cannot decay silently. r14a ALSO renders a GitHub-only `secrets.mode: externalSecrets` values file whole-chart (asserting `kind: ExternalSecret` is present so the guard provably opened) and its own NOTES.txt pass, both asserting no `FISHHAWKD_GITLAB` occurrence — closing the #3480 residual where `externalsecret.yaml` was exercised by no GitHub-only assertion at all. r14m additionally pins the `existing`-mode UNKNOWN posture explicitly: no derived-requiredness message naming `FISHHAWKD_GITLAB_OAUTH_CLIENT_SECRET` on stdout or stderr, since the chart cannot inspect a pre-created Secret |
| r15 | REGISTRY EXISTENCE of every third-party image the chart RENDERS (#2913). A rendered-output gate structurally CANNOT catch a nonexistent tag — the manifest is valid YAML and the rustfs bucket-bootstrap Job is a Helm HOOK, so a bad pin surfaces only as a `helm upgrade` timeout. r15a is the PURE classifier table (`_registry_verdict`: 200→exists, 404→missing, else→indeterminate) plus the probe degrades (non-Docker-Hub / digest / tagless →unsupported, unreachable token endpoint →indeterminate, AND — the manifest-HEAD twin — a reachable-auth-but-unreachable-registry `FISHHAWK_REGISTRY_URL=http://127.0.0.1:1` →indeterminate, exercising the `curl -I` 000 branch live rather than only via the pure classifier — the `FISHHAWK_REGISTRY_AUTH_URL` / `FISHHAWK_REGISTRY_URL` overrides make both skip branches testable). BOTH curls in `_registry_probe` carry `--connect-timeout` + `--max-time` (overridable via `FISHHAWK_REGISTRY_CONNECT_TIMEOUT` / `FISHHAWK_REGISTRY_MAX_TIME`) so an endpoint that ACCEPTS a connection but never responds cannot block verify indefinitely (high untested-path, #2913): a python3-guarded localhost mock (`_r15_mock_server`, TEST-ONLY, skipped-with-reason when python3 is absent) drives the accept-but-never-respond STALL on both the token curl (blackhole endpoint) and the manifest HEAD (token-ok endpoint that stalls non-token requests), and each assertion checks the probe RETURNS within a bound (a MISSING `--max-time` shows as a ~20s stall, the deletion-observed control); the same token-ok mock, pointed at a REFUSING registry, deterministically exercises the manifest-HEAD 000 branch (token fetched OK first, unlike the offline-fragile twin above). These stall tests are gated out of the r15e self-exec child so it stays cheap. r15b is the anti-vacuity SENTINEL: it probes `rustfs/rustfs:RELEASE.2025-01-20T14-49-07Z` — a MinIO-style date tag that cannot exist in rustfs's semver-tagged repository (operator-verified 404 on 2026-09-13) — and requires `missing`, else it SKIPS the live probes so an unreachable/rate-limited registry can never green r15c. **The sentinel MUST be a missing TAG in an EXISTING repository (#3386):** Docker Hub answers a manifest HEAD for a nonexistent REPOSITORY with 401, which classifies `indeterminate`, so when `minio/mc` was deleted repository-wide the original `minio/mc:…` sentinel stopped classifying `missing` and r15 silently skipped every live probe — the gate was vacuous with no signal until the sentinel moved. r15c renders `values-local`, sanity-checks that BOTH `rustfs/rustfs:` and `amazon/aws-cli:` were extracted, and requires every third-party image to probe `exists` (`missing` FAILS naming the ref; `indeterminate`/`unsupported` skips) AND requires at least one ref to have positively probed `exists` — `_r15_probe_refs` emits a trailing `__r15_exists__ <n>` count so r15c's return-0 pass branch cannot collapse "every ref verified exists" into "every ref was SKIPPED indeterminate" (a per-ref 429 storm landing after the sentinel passed); zero-exists here FAILS rather than vacuously passing (low untested-path, #2913). r15d is the COUNTERFACTUAL: render with the sentinel's nonexistent tag as `rustfs.bootstrapImage` (the #2913 shape) and require the same detector to report it missing. r15e is the END-TO-END degraded-network run: it re-execs the whole harness with `FISHHAWK_HELM_RENDER_SELFTEST=1 FISHHAWK_REGISTRY_AUTH_URL=http://127.0.0.1:1` (the self-test flag makes the child skip r1–r14 and re-enter only r15, so it is cheap and does not recurse), driving the sentinel to `indeterminate` so the r15b skip branch fires, and asserts the complete harness still exits 0 while printing the skip reason — proving the degraded-network path never red-lines verify. **SECURITY (ADR-029 / #650): the `FISHHAWK_REGISTRY_AUTH_URL` / `FISHHAWK_REGISTRY_URL` overrides exist for local skip-path testing only; the probe carries NO credentials beyond the anonymous, short-lived, pull-scoped Docker Hub token it fetches per-ref, so an override that redirects that token to another host discloses nothing sensitive.** **Two residuals, both deliberate.** (1) The `helm`/`curl`-absent AND registry-unreachable/rate-limited cases SKIP with a printed reason and exit 0 — the chart's image pins are UNGUARDED there, the same honest residual shape as the helm-absent skip. (2) SHARED DEPENDENCE (binding condition 4, #2913): r15b's sentinel and r15d's counterfactual both hinge on a live 404 for that one tag, so if Docker Hub ever PUBLISHES it, r15b skips and r15d skips WITH it — the counterfactual guard quietly disables itself. Named here rather than mitigated; a second never-published sentinel ref would be the fix if it ever fires |
| r16 | the GitHub App OFF posture (E69.3 / #2914): `values-local` ships the App off because a placeholder PEM cannot parse and fishhawkd parses it EAGERLY at boot, so a committed placeholder crashloops the pod. r16a asserts the rendered ConfigMap carries NEITHER `FISHHAWKD_GITHUB_APP_ID` NOR `FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE` (`assert_field_absent`, KEY position); r16b asserts the rendered Secret carries no dotted `github-app-private-key.pem` key AND no `BEGIN RSA PRIVATE KEY` / `DEV-PLACEHOLDER` body appears anywhere in the release (the placeholder is GONE, not relocated); r16c asserts the Deployment has no `github-app-private-key` volume and no mount at the PEM path; r16d is the POSITIVE anti-vacuity case — `values-local` PLUS the README's documented enable overrides renders BOTH env keys and the volume + mount, so r16a–c cannot be greened by a chart that dropped the App path entirely; r16e is CROSS-BOUNDARY — greps `backend/cmd/fishhawkd/` for the joint-requirement text (`both --github-app-id and --github-app-private-key-file required`) and the App-absent warn text (`webhook dispatch and GitHub-side actions will be disabled`), both copied VERBATIM from `serve.go`, so a `serve.go` change that makes the App mandatory reddens this gate instead of silently reinstating the crashloop |
| r17 | SELECTOR INTEGRITY (E69.5 / #2916): the allInOne fishhawkd Service + Deployment carry an `app.kubernetes.io/component: server` discriminator so they select ONLY the fishhawkd pod, not the postgres/rustfs/jaeger pods or the migrate/rustfs-bucket hook Job pods (all sharing the same bare `name`+`instance` labels). Four named assertions, ALL run in BOTH allInOne and split renders over a pod universe that INCLUDES the two Job pod templates (they satisfy today's buggy bare `svc/fishhawk` selector, so they are part of the shipped defect, not a hypothetical): r17a — every rendered Service selects EXACTLY ONE workload pod set (a pod satisfies a selector when every selector `key:value` is in the pod labels); r17b — `svc/fishhawk`'s selector is the FULL `{name,instance,component}` set (`server` allInOne, `api` split), a discriminator-only check would prove the discriminator not the selector; r17c — every Deployment's `spec.selector.matchLabels` identity set EQUALS its pod-template identity set (equality, not subset, so a dropped component reddens it), and the primary Deployment carries the full expected set; r17d — no pod set satisfies two DISTINCT Deployment selectors. A Job's OWN selector is controller-generated from a controller-uid and is never rendered by the chart, so Jobs enter r17a/r17d as candidate PODS only, never as an overlapping selector; the harness asserts the Job pods' component values (`migrate`, `rustfs-bucket`) by rendered output. Parsing is `awk`-only (no yq/PyYAML): `docs_of_kind` splits the render on `---` into per-kind documents, `identity_labels`/`identity_lines` extract the `app.kubernetes.io/{name,instance,component}` set at KEY position (dropping `helm.sh/chart`/`version`/`managed-by`/`pod-template-hash`, so a sibling label cannot perturb the set) for r17b/r17c/r17d, `all_labels` extracts the COMPLETE label set that r17a matches over (so a Service selector carrying an extra key absent from the pod — which would select zero pods — reddens r17a rather than being silently ignored, high/test_vacuity #2916), and `selector_matches` tests the subset relation. The COUNTERFACTUAL RECORD is the M0–M4 mutation-to-verdict matrix in the r17 header comment of `scripts/test-helm-render`: M0 control a/b/c/d GREEN; M1 (drop component from the Deployment selector) c+d RED; M2 (drop from the pod labels) a+c RED; M3 (drop from the Service selector arm) a+b RED — a reports the observed count `!= 1`, not a hardcoded six; M4 (role `server`→`api` in both selector+pod, Service still `server`) a RED plus the r17c full-expected-set pin RED (a condition-2 strengthening beyond the plan's pre-condition matrix). Every assertion is reddened by at least one mutation |
| r18 | RUSTFS DONE-MEANS + BOOTSTRAP-SCRIPT BEHAVIOUR (#3386). MinIO's images were deleted from Docker Hub, so the in-cluster store moved to `rustfs/rustfs` (`minio.*` → `rustfs.*`, chart 0.4.0) and the bucket-bootstrap hook Job was re-implemented on the AWS CLI; both are YAML + an inline shell script no compiler checks. r18a asserts from the rendered rustfs Deployment: `RUSTFS_ACCESS_KEY` / `RUSTFS_SECRET_KEY` env (without them the container falls back to built-in credentials and fishhawkd's static-cred client is refused), readinessProbe `path: /health` (rustfs answers 503 on `/`), and pod `fsGroup: 10001` (the image uid; an un-writable PVC mount fails readiness). r18b asserts the rustfs-bucket Job renders `amazon/aws-cli:2.44.8`, a `/bin/sh` command (a k8s `command` overrides the image's `aws` ENTRYPOINT), and a script carrying `set -e`, the `s3api list-buckets` readiness retry, `head-bucket`, `create-bucket`, and `addressing_style = path` (with a custom `--endpoint-url` the CLI would otherwise address `<bucket>.<service>:9000`, unresolvable in cluster DNS). r18c asserts no `minio/` image ref survives the values-local render, also fails on a nonzero extractor status or a missing `amazon/aws-cli:` or `rustfs/rustfs:` ref, and runs the offline `r18c-normal`, `r18c-minio`, `r18c-status`, `r18c-empty`, `r18c-no-aws`, and `r18c-no-rustfs` cases. r18d asserts the renamed dev-only guard fails closed (`profile=prod` + `rustfs.enabled` + default secretKey → non-zero naming `rustfs.secretKey`; an overridden key renders). **r18e is BEHAVIOURAL (approval condition 1 on #3386): a render assertion reads the command TEXT and cannot observe its exit status, so `_r18_job_script` EXTRACTS the script from the rendered Job and `_r18_run_script` RUNS it under a stubbed `aws` (injected head-bucket / create-bucket exit codes, an injected count of initially-failing list-buckets probes) plus a no-op `sleep`:** (a) bucket absent + create succeeds → exit 0, create attempted, the path-style config file written; (b) bucket exists → exit 0 and NO create attempted (a rerun is idempotent); (c) bucket absent + create FAILS → NON-ZERO exit with stderr naming the failure and no "ready" line — the case the pre-condition `head-bucket \|\| create-bucket; echo` script passed silently, masking a missing bucket behind a clean `helm install`; (d) two failing list-buckets probes → the retry loop runs three probes and exits 0. COUNTERFACTUALS (observed): deleting `set -e` + the `\|\| { …; exit 1; }` handler from `rustfs-bucket-job.yaml` reddens r18e-c (exit 0 via the trailing echo) and the `set -e` pin; deleting the guard clause in `_helpers.tpl` reddens r18d; dropping fsGroup / the secret env / the `/health` path reddens each r18a pin; renaming the Job pod component reddens r17 in both modes |
| r19 | CONFIG/SECRET CHECKSUM ANNOTATIONS (E69.71 / #3577). Every `FISHHAWKD_*` value reaches the container via `envFrom`, read ONCE at container start, so a values change touching only the ConfigMap or only the Secret left the Deployment manifest byte-identical — `helm upgrade` exited 0, `kubectl rollout status` reported success, and the pod kept serving the OLD configuration (the dangerous case being a credential rotation). The chart now hashes the rendered ConfigMap/Secret into the pod template via ONE `fishhawk.configChecksumAnnotations` define at FOUR call sites. r19a asserts the allInOne `fishhawk` Deployment AND the `fishhawk-migrate` hook Job each carry `checksum/config` + `checksum/secret` matching `^[0-9a-f]{64}$` (the hex SHAPE, so a template typo rendering an empty or error string is caught, not mere presence); r19b asserts the same for split mode's `-api` and `-worker` Deployments — together all four workloads, which is what goes red when three templates are wired and one is missed. **r19c is the DONE-MEANS case:** two renders differing only in `secrets.values.anthropicApiKey`, asserting `checksum/secret` DIFFERS while `checksum/config` is IDENTICAL — the exact property #3577 reports as missing, and what a comment-only touch of the four templates cannot satisfy. r19d is its mirror over `config.s3Region` (config moves, secret held identical); the PAIR is what proves each annotation tracks its OWN object, since a single annotation hashing both would pass r19c alone. r19e pins idempotence — identical inputs produce identical checksums, so the fix cannot degrade into restarting the pod on EVERY upgrade. r19f/r19g are the two named modes of the `chartManaged` guard (`existing`, `externalSecrets`): the render SUCCEEDS, `checksum/config` is present and 64-hex, and `checksum/secret` is ABSENT at YAML KEY position (`assert_field_absent`) — under those modes the chart does not own the Secret's contents, so a constant `sha256 ""` would falsely imply an out-of-band rotation is tracked. r19h lints the chartManaged and split renders. Parsing is STRUCTURAL (`pod_template_annotations` scopes to `spec.template` FIRST): the migrate Job carries an `annotations:` block at JOB-metadata level too (the `helm.sh/hook` keys), so a document-wide `grep -F checksum/config` over a multi-workload render is satisfied by ONE workload while another silently lost the annotation. COUNTERFACTUALS (observed, recorded as the C1/C2 matrix in the r19 header): C1 deleting the `checksum/config` line from the define → 8 FAILs (r19a, r19b, r19d, and the `checksum/config` hex arms of r19f/r19g); C2 deleting the `{{- if eq .Values.secrets.mode "chartManaged" }}` guard so `checksum/secret` is emitted unconditionally → r19f + r19g RED on `assert_field_absent`, the bad state seeded BY CONSTRUCTION since the non-chartManaged modes render no Secret at all |

Every failure case asserts BOTH a non-zero exit AND the expected
key/number in stderr, so a render failing for an unrelated reason cannot
green it; `assert_field_absent` matches at YAML KEY position, because the
rendered manifest carries comments that name the very fields being
asserted absent. For the same reason the wiring assertions parse
structurally (`yaml_block` / `envfrom_ref`) rather than grepping the whole
document: a rendered Deployment names the Secret in its PEM volume and in
comments, so a document-wide substring match can stay GREEN with the
container's `envFrom.secretRef` gone — the vacuity the structural form
removes.

Bash (no zsh guard) and awk/grep only (no yq, no PyYAML). It **SKIPS with
a printed reason and exits 0 when `helm` is absent from PATH** — the skip
lives inside the harness, not in `_verify_gate_harnesses`, so the loop
needs no helm-specific branch. The cost is honest: on a helm-less host the
chart is unguarded, the same residual the zsh guard already accepts for
`test-dev`, and preferable to red-lining verify with exit 127.

The CI half of this gate is OPERATOR-INSTALLED: `.github/workflows/**` is
in the implement stage's `forbidden_paths`, so the workflow ships as a
copy-pasteable, install-verbatim block in
`deploy/helm/fishhawk/README.md`, following `site/README.md`'s Pages
workflow pattern. Long-form chart contract: `deploy/helm/fishhawk/README.md`.

## Site Reference generation and drift gate (E12.4 / [#2264](https://github.com/kuhlman-labs/fishhawk/issues/2264))

`gen-site-reference` regenerates the four generated **Reference** pages of the
documentation site (`site/src/content/docs/reference/{workflow-spec,plan-schema,cli,api}.md`)
from the canonical sources — the workflow-spec and plan JSON Schemas under
`docs/spec/`, the OpenAPI document `docs/api/v0.openapi.yaml`, and the
`cli/internal/cmdinfo` command inventory. It is a thin wrapper over the
`fishhawk-docgen` binary in the `cli` module, which splices each rendering
between the page's `<!-- BEGIN/END GENERATED <id> -->` markers and leaves the
orientation prose outside the markers untouched. `gen-site-reference --check`
reports drift and writes nothing.

`test-site-reference` is the drift gate, wired into `scripts/test verify`'s
`_verify_gate_harnesses` loop. It hashes each committed page, regenerates the
pages IN PLACE, hashes them again, then RESTORES the committed bytes
unconditionally — so a generated region that has fallen out of date fails the
gate WITHOUT leaving the working tree mutated. It compares CONTENT HASHES, not
git status classes, so it behaves the same in a dirty tree, a fresh checkout, or
CI. It SKIPS with a printed reason and exits 0 when `go` (or a sha256 tool) is
absent from PATH — the harness owns that skip, the same residual the zsh and
helm guards accept, so a go-less host is not red-lined with exit 127. The
independent second path is the Go drift test `cli/internal/docgen/drift_test.go`,
which gates CI through the module test loop and fails LOUDLY (never skips) when
it cannot resolve the repo root or `site/` is absent.

## `is-run-agent`: the operator-only skill guard

`scripts/is-run-agent [DIR]` prints `operator` (exit 0) or
`run-agent: <reason>` (exit 10). The agent skills that stop services,
delete state, change operator tokens or publish under a person's name
(`.agents/skills/{teardown-local,dev-clean,sync-main,deploy-local,token-migrate,human-led-pr}`)
run it first and stop on a non-zero exit, because their confirmation steps
need a human and an unattended runner agent has none (#3938). It is the one
shared definition of a run agent, so a new runner agent tree is a one-line
change here, not an edit in every skill.

- **Marker signal (primary).** A non-empty `FISHHAWK_RUN_AGENT`, which the
  runner stamps on every agent it spawns (#3945, `runner/README.md` §
  "Run-agent marker"; `1` when the invocation has no run id, so any
  non-empty value counts). It is checked FIRST, so it also catches an agent
  that has cd'd out of its tree into an operator checkout. Both agent CLIs
  forward it from their env to their shell tool, where the skills run this
  script: verified for claude-code's Bash tool and for codex `exec` with the
  runner's flags on 2026-10-04 (#3947). Residual: an operator-set codex
  `shell_environment_policy` could filter it, hence the path fallback. The
  marker is cooperative, not adversarial: an agent can `env -u` it.
- **Path signal (fallback).** DIR's physical path (`pwd -P`) is matched
  against the runner's agent trees, each as an exact path component
  (`grep -E`), not a substring:
  `/fishhawk-worktrees/run-<id>` (lineage worktree),
  `/fishhawk-acceptance-tree-<uuid>-<uuid>` (acceptance merge-candidate
  tree: exactly the run and stage UUIDs the runner is invoked with, so
  neither an operator worktree like `fishhawk-acceptance-tree-fix` nor an
  operator copy like `<tree>-debug` is refused; `runner/cmd/fishhawk-runner`
  `TestIsRunAgentMatchesAcceptanceTreePath` renders the runner's real
  `acceptanceTreePath` and runs this script on it, so a rename of the Go
  format string fails a test),
  `/fishhawk-acceptance-<digits>` (the acceptance agent's own `os.MkdirTemp`
  workdir) and `/fishhawk-conflict-<rand>/tree` (conflict-resolution tree),
  each followed by `/` or end of path. A run tree's path prefixes every
  directory inside it, so a subdirectory matches too. The acceptance workdir
  is not a git checkout, so a skill (which locates this script via `git
  rev-parse`) cannot reach that pattern from there; it serves direct callers
  passing DIR. The fallback covers a runner binary older than the marker or
  a filtered env.
- **Env signal.** A non-empty `FISHHAWK_RUN_ID` (set by CI-hosted runners:
  GitLab CI, deploy triggers; empty is not a marker).
  `FISHHAWK_FORGE_WRITES=deny` is NOT a signal (dropped in #3947): it was an
  interim acceptance-agent marker until the runner stamped
  `FISHHAWK_RUN_AGENT`, and it means "forge writes disabled", which an
  operator may set for dev-mode testing.
- **Contract for callers.** Continue only on `operator` with exit 0. Any
  other result means stop and report the output, including a missing
  script (exit 127, a checkout that predates it). The skills invoke it as
  `top=$(git rev-parse --show-toplevel) && "$top/scripts/is-run-agent"`, so
  outside a repository checkout `git` fails (non-zero) instead of the shell
  running a stray `/scripts/is-run-agent`. The skills cite this section rather
  than restate it.

`scripts/test-is-run-agent` (in `scripts/test verify`'s gate harnesses)
pins each tree shape (including the acceptance workdir), a subdirectory of
a run tree, a non-git run-tree path, operator checkouts merely NAMED like
each shape (conflict, acceptance tree, acceptance workdir, a
`fishhawk-worktrees` child merely containing `run-`, a component merely
ending in `fishhawk-worktrees`), near misses on each acceptance anchor,
an operator `<tree>-debug` copy, the env cases (`FISHHAWK_RUN_ID`; that
`FISHHAWK_FORGE_WRITES=deny` is NOT a signal; that another value does not
mask a path signal), and the marker cases (a run-id value and the `1`
fallback in an operator checkout, an empty value, and the marker winning
inside a run tree): 28 cases. Every invocation scrubs `FISHHAWK_RUN_AGENT`,
so the harness is stable when run inside an agent's own shell.
Counterfactuals: deleting the conflict-tree pattern fails r3/r4, loosening
it to a prefix fails o3/o4, an unanchored acceptance-tree pattern fails o7,
a loose stage suffix fails o11, dropping the workdir pattern's end anchor
fails o9, removing the marker check fails m1/m2/m4, moving it after the path
checks fails m4, and restoring the deny signal fails e3. Both `scripts/is-run-agent` and the harness are in both implement
stages' `forbidden_paths`, so a run cannot merge a weakened guard. A skill that finds the script missing (a
checkout that predates it, exit 127) stops instead of proceeding.

## Review-prompt eval check (E55.4 / [#2245](https://github.com/kuhlman-labs/fishhawk/issues/2245))

`scripts/check-review-prompt-eval [--base <ref>] [--always]` is the
STANDING, path-triggered check that a change to the plan-review prompt
carries passing recorded arm-keyed catch-rate evidence: does the E55.3 /
#2244 review-conventions section dilute the plan reviewer's catch rate on
the plan-review-miss corpus (the two conventions arms), and does the
architect reviewer persona catch ADR conflicts without false alarms (the
E78.11 / #4313 architect arm)? When a trigger path changed since the merge
base with `--base` (default `origin/main`), it requires
`(cd backend && go run ./internal/agenteval/catchrategate)` to exit 0.
That command decides from the committed evidence record alone (no model
call, no network) and fails closed on an absent, malformed, stale,
under-powered or regressed record, or one whose per-trial sidecar
(`evidence.trials.json`) is absent, malformed, from another recording or
count-inconsistent with it; its fail-closed modes (the sixteen v1 modes plus
the arm-keyed ones), the per-arm pinned baseline, the v2 evidence schema and
the sidecar are in `backend/internal/agenteval/README.md` §
"Plan-review catch-rate gate". Recording the evidence is an operator step:
`docs/compliance/planreview-catchrate-evidence.md`.

**A baseline is pinned (first on 2026-10-10) and is re-pinned when the
instrument changes: while the record is stale, the check fails on EVERY
change that touches a trigger path**, including the branch that changed the
instrument. That is the design, not a defect. Since E78.11 / #4313 the gate
reads an arm-keyed `planreview-catchrate-evidence-v2` record and REFUSES the
committed legacy v1 pair, naming the #4313 re-pin recording (#4314 re-pinned
separately after it), so
the check fails on every trigger-path change until that recording lands.

### Trigger paths and the change set

| Trigger | Matches |
|---|---|
| `backend/internal/prompt/` | every path under it (the plan-review prompt itself) |
| `backend/internal/repodoc/` | every path under it (the conventions render path) |
| `backend/internal/personaprompt/` | every path under it (the production persona prompt builder the persona arms render through) |
| `backend/internal/agenteval/planreviewcatch.go` | that file only (conventions arms, catch rule v5, tolerance, floor) |
| `backend/internal/agenteval/planreviewevidence.go` | that file only (arm table, record, fingerprints, check) |
| `backend/internal/agenteval/planreviewpersona.go` | that file only (the architect arm: declaration, document fetcher, persona-case loader, classifier) |
| `backend/internal/agenteval/planreviewcalibrate.go` | that file only (the calibration dry run) |
| `backend/internal/agenteval/planreviewrescore.go` | that file only (the offline re-score) |
| `backend/internal/agenteval/catchrategate/` | every path under it (the gate command) |
| `backend/internal/agenteval/testdata/planreview-miss-corpus/` | every path under it (the conventions arms' corpus) |
| `backend/internal/agenteval/testdata/planreview-persona-corpus/` | every path under it (the persona arms' corpus) |
| `backend/internal/agenteval/testdata/planreview-catchrate/` | every path under it (the conventions fixture, `evidence.json`, its trial sidecar `evidence.trials.json`) |
| `docs/review/architect-remit.md` | that file only (the architect remit, rendered into every architect-arm prompt) |
| `backend/internal/agenteval/implementreviewsecurity.go` | that file only (the security arms, E80.17 / #4314: declaration, case and markers loader, render, classifier, runner) |
| `docs/review/security-remit.md` | that file only (the security remit, rendered into every security-arm prompt) |
| `docs/review/security-conventions.md` | that file only (the security convention, rendered into every `security`-arm prompt; the source of the portability markers) |

A trigger ending in `/` is a directory at a component boundary
(`backend/internal/prompts/x.go` does not match `backend/internal/prompt/`);
any other trigger is an exact path (`planreviewcatch_test.go` and
`planreviewcatch.go.orig` do not match). The change set is
`git diff --name-only --no-renames -z <merge-base>` (merge base to the WORK
TREE: committed, staged, unstaged and deleted paths all count; renames are
split so a move OUT of a trigger path still triggers) plus
`git ls-files --others --exclude-standard -z` (untracked files).
NUL-separated, so a path git would C-quote cannot slip past the match. The
repository is the one containing the current directory
(`git rev-parse --show-toplevel`), not the script's own.

`--always` runs the gate without consulting the change set (it needs no
base ref).

### Exit codes: 2 is never a skip

| Exit | Meaning |
|---|---|
| 0 | no trigger path changed (printed reason naming the merge base), or the gate passed |
| 1 | a trigger path changed (or `--always`) and the gate failed: any non-zero exit of `go run`, which reports a program's own exit status as 1 |
| 2 | the check could NOT decide: a usage error, not inside a git work tree, an unresolvable base ref, no merge base, a failed tracked or untracked enumeration, a failed temp file, no `backend/` module, or `go` absent from PATH when triggered |

On exit 1 the gate's stderr, captured and re-emitted after the gate exits
while its stdout streams, is followed by a FAIL line that, for a STALE
refusal, names the stale arms and the `FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=`
selector that re-records only them (every other arm carried forward,
`docs/compliance/planreview-catchrate-evidence.md` § "Re-record one arm";
#5566), and otherwise names the run-book.

Every precondition fails CLOSED. That deliberately differs from the
patch-coverage gate's fail-open preconditions (§ "Fail-open contract"): a
check that cannot tell whether the prompt changed must not report that it
did not. A shallow CI clone with no merge base therefore exits 2, which is
why the job below sets `fetch-depth: 0`.

### Why it runs OUTSIDE `scripts/test verify`

The evidence can only be produced by the LIVE all-arm measurement, which
needs a model credential and network. The runner's gate env denies the key
(`gateEnvDeny` in `runner/cmd/fishhawk-runner/gateenv.go`) and the
container gate path has no network, so an implement agent cannot refresh a
stale record; wiring the check into verify would red-line every agent that
touches a trigger path for a step only an operator can take. Only its
hermetic harness, `scripts/test-review-prompt-eval`, runs in verify
(`_verify_gate_harnesses`), proving the control still works.

### Decision-record tripwire (`_verify_decision_record_tripwire`, ADR-113 D4 / [#4639](https://github.com/kuhlman-labs/fishhawk/issues/4639))

The architect arm renders its decision record from the committed FROZEN tree
`backend/internal/agenteval/testdata/planreview-catchrate/decision-record/`
(`docs/adr/index.json` plus every record an architect corpus case selects),
so an unrelated ADR landing leaves its fingerprint, and the evidence record,
current. `scripts/test verify` holds that tree to the live `docs/adr` with
`_verify_decision_record_tripwire`, right after `_verify_adr_records` and
before the `--no-tests` return. It runs
`(cd backend && go run ./internal/agenteval/catchrategate --decision-record-tripwire)`,
which assembles each case's decision record over both trees and compares a
selection digest of every rendered-block input
(`backend/internal/agenteval/README.md` § "Frozen decision-record tree
(ADR-113 D4)"). A difference exits 1 naming the case, each differing ADR and
the differing half, and the remedy: re-freeze with
`catchrategate --freeze-decision-record`, confirm the tripwire is green, then
re-record the architect arm
(`docs/compliance/planreview-catchrate-evidence.md` § "Tripwire red").

Contrast "Why it runs OUTSIDE `scripts/test verify`" above: the tripwire
needs no model, no credential, no network and no Docker, so it runs IN verify
(and under `--no-tests` and `--in-gate-image`), and an implement agent can
clear it by re-freezing. Re-pinning the arm stays an operator step, which is
why the tripwire reddens drift early rather than waiting for the evidence
check to read STALE.

Skip key: only an ABSENT `backend/internal/agenteval/catchrategate` package
directory skips, with a printed reason. That is the fixture ROOT of
`test-patch-coverage`, `test-verify-scope`, `test-in-gate-image` and
`test-check-pipefail-grep`, none of which needs an edit. A directory without
`main.go` FAILS (`refusing to skip`), and a missing `go` fails as a non-zero
`go run`, so a deleted or unbuildable gate is never read as a skip. Its
`backend/internal/basedelta` row (`realLegTable`) declares the Go test inputs
plus `docs/adr/**`; the frozen tree and the corpus are package data under
`backend/internal/agenteval`.

### Residuals, stated

- **Standing only once the CI job is installed.** `.github/workflows/**` is
  in the implement stages' `forbidden_paths`, so the job below ships as a
  block for an operator to install. Until then the check is run by hand.
- **The trigger list is not the whole prompt dependency graph.**
  `prompt.Build` imports `backend/internal/plan` (and
  `backend/internal/securityscan`); a change there that alters the rendered
  plan-review prompt does not trigger the check. The record's per-arm
  fingerprints cover the rendered arm prompts, so the next triggered run, or
  `--always`, fails that record as stale, naming the arm. `docs/adr/` is not
  a trigger either, but an ADR landing no longer moves the architect arm: it
  renders the committed FROZEN decision-record tree under the
  `testdata/planreview-catchrate/` trigger, not the live
  `docs/adr/index.json` (ADR-113 D4 / #4639). A landing that changes a record
  a corpus case selects is reported in-loop by the decision-record tripwire
  below, whose remedy is re-freeze, then re-pin the architect arm.
- **The matcher's Go source is not fingerprinted.** A `ClassifyCatch` change
  without a `catchRuleVersion` bump leaves the record fresh;
  `planreviewcatch.go` is a trigger path, so the gate still runs on it.

### Operator-installed CI job

Add this job under `jobs:` in `.github/workflows/ci.yml`. It runs on every
pull request and is a fast no-op when no trigger path changed. List
`review-prompt-eval` in `ci-pass.needs` to make it required once the pinned
record is current: while it is stale it fails every PR touching a trigger
path by design, so install it un-required (advisory) first if you want it
visible sooner. The base ref goes through `env:`, not an inline
`${{ }}` in `run:`, so no expression is interpolated into the shell.

```yaml
  review-prompt-eval:
    name: Review-prompt eval (catch-rate evidence)
    if: ${{ github.event_name == 'pull_request' }}
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
        with:
          # The check diffs against the merge base with the PR base branch;
          # a shallow clone has no merge base and the check exits 2.
          fetch-depth: 0

      - uses: actions/setup-go@v7
        with:
          go-version: '1.27'
          cache: true
          cache-dependency-path: '**/go.sum'

      - name: Require recorded arm-keyed evidence for a review-prompt change
        env:
          BASE_REF: ${{ github.base_ref }}
        run: scripts/check-review-prompt-eval --base "origin/$BASE_REF"
```

### Testing

`scripts/test-review-prompt-eval` drives the REAL script against temp git
fixture repos under a PATH made only of symlinks to the tools the script
runs (`bash`, `git`, `mktemp`, `rm`) plus, where a case wants one, a stub
`go` that records its cwd and argv, writes `$STUB_GO_STDOUT` /
`$STUB_GO_STDERR` when set and exits as told. No network, no
Docker, no model, never the real `go`; `origin/main` is seeded with
`git update-ref`, not a push into a bare repo, so no detached
`git maintenance` child outlives a fixture (docs/agents/testing.md, #3503). 73
assertions: c1 no trigger → 0, gate not run; c2 committed trigger change +
passing gate → 0, gate run from `backend/` as
`run ./internal/agenteval/catchrategate`; c3 failing gate → 1 naming the
run-book; c4 untracked trigger file triggers; c5 unresolvable `--base` → 2;
c6 trigger change with `go` absent → exactly 2; c7 `--always` with no
trigger runs the gate; c8 not a git repo → 2; c9 a non-trigger agenteval
sibling (`injection.go`) → 0; c10 each of the thirteen trigger families,
changed alone, triggers; c11 eleven near misses (directory boundaries
`prompts/` and `personaprompts/`, test files, `.orig` files of the
architect remit, the security remit and the security convention,
`catchrategate.go`, a `planreview-persona-corpus.md` sibling) do not; c12 an unstaged edit, c13 a deletion
and c14 a move out of a trigger path trigger; c15 a C-quotable path (an
embedded tab) under a trigger dir triggers; c16 a base with no shared
history → 2; c17/c18 a failing `git diff` / `git ls-files` → 2; c19 each of
the two temp files failing → 2; c20 no `backend/` → 2; c21–c24 usage
(unknown flag, `--base` with no ref, a flag-shaped base → 2; `--help` → 0);
c25 the `--base=<ref>` form; c26 run from a subdirectory; c27 the verify
WIRING (the real `_verify_gate_harnesses`, sourced lib-only against a
fixture ROOT whose only harness is a failing stub of this one, runs it and
fails); c28 a new persona-corpus case, committed or untracked, triggers; c29
an architect-remit edit triggers, and a failing gate then fails the check
naming the run-book; c30 (#4314) an edit to `implementreviewsecurity.go`,
the security remit or the security convention triggers (and a failing gate
fails the check), as does a new security-corpus case, while c11's near misses
include `implementreviewsecurity_test.go` and `.orig` siblings of both
security documents. The failure text (#5566): s1 a failing gate whose stderr
names `STALE arm(s) architect:` and its selector → 1, relaying the gate's
line and printing the script's FAIL line with the selector and the run-book
section; s1b several stale arms with a pair-closed selector; s1c a
selector-shaped line BEFORE the STALE list is not the one named; s2 a
non-STALE failure and s2b a STALE list with no selector → the generic line,
no `re-record only`; s3 run WITHOUT merging the streams, a passing gate's
stdout stays on the script's stdout and its stderr on the script's stderr.
The decision-record tripwire leg (ADR-113 D4 / #4639), with `scripts/test`
sourced lib-only under the same stub `go`: c31 the catchrategate directory
absent → 0 with the skip reason, `go` never run; c32 `main.go` present → the
stub runs once from `$ROOT/backend` as
`run ./internal/agenteval/catchrategate --decision-record-tripwire` and the
leg returns 0; c33 a stub exiting 1 fails the leg under `set -e`; c34 the REAL
`cmd_verify --no-tests`, every other leg and test loop stubbed, a
harness-owned `FISHHAWK_VERIFY_LOCK_PATH` and OWNER unset, runs the stub
between the ADR gate and the pin check and never reaches the test loop; c35
the directory present without `main.go` → non-zero, `refusing to skip`, `go`
never run.

Counterfactuals (each run by mutating a branch BODY, never deleting a
referenced declaration): every exit-2 guard replaced with a fall-through to
"not triggered" or `true` turns its case RED (c5, c6, c8, c16, c17, c18,
c19 ×2, c20, c21–c23); dropping the trailing-slash boundary reddens c11's
directory near misses, a prefix file match reddens `.orig`, dropping
`--no-renames` reddens c14, dropping the untracked listing reddens c4,
newline enumeration reddens c15, ignoring `--always` reddens c7, swallowing
the gate's exit reddens c3, and removing `test-review-prompt-eval` from the
`_verify_gate_harnesses` list reddens c27, and removing the six E78.11 /
#4313 persona trigger entries reddens their c10 rows, c28 and c29. Disabling
the STALE branch reddens s1, s1b and s1c, matching the selector over the
whole stderr reddens s1c, dropping the selector requirement reddens s2b,
dropping the stderr re-emit reddens s1 and s3, and opening fd 3 INSIDE the
command substitution (which captures the gate's stdout too) reddens s3.
Deleting the `_verify_decision_record_tripwire` call from `cmd_verify`
reddens c34 and `TestVerifyLegsCoveredByDeclaration` (a stale table entry);
replacing the directory check with `false` reddens c31, the `main.go` check
with `false` reddens c35, and appending `|| true` to the `go run` line
reddens c33. The mktemp and flag-shaped-base
guards stay exit 2 under deletion (a downstream redirect or ref-resolution
failure also exits 2), so c19 and c23 assert the guard's own message.

## Workflow verification (`scripts/verify-change`)

The frontend's pnpm 12 offline install uses both the image's package store and
public registry metadata cache. Publication-time checks remain enabled. Keep
`frontend/pnpm-workspace.yaml` in the gate-image build inputs, and preserve a
single-document pnpm lockfile so GitHub dependency alerts remain available.


The repository's feature, hotfix and routine implement stages execute `scripts/verify-change`, which runs `scripts/check-frontend` when the merge-base-to-worktree diff or untracked paths touch `frontend/`, the wrapper/check script, the gate image, frontend CI, or a file in `frontend/outside-inputs.txt`. Deletions and both rename sides count; NUL-delimited paths preserve whitespace/newlines. An unavailable base or failed path inventory widens to frontend checking. The base defaults to `origin/main`; `FISHHAWK_DIFF_BASE` is the existing development-only override. Scoped Go verification never narrows the frontend leg.

`frontend/outside-inputs.txt` lists the files outside `frontend/` that its checks read. The `ts` filter in `.github/workflows/ci.yml` repeats the list, and `scripts/test-ci-workflows.py` fails when the two differ. A frontend test that reads an unlisted file of this repository with the usual `node:fs` functions gets an error, and so does an import that Vite loads (`frontend/outside-inputs.ts`). The guard doesn't see everything: the header of the list names its limits and what must be added by hand (#6774).

The wrapper then invokes `scripts/test verify`, forwarding arguments and the runner's scoped-package/lock environment. Frontend failures stop before that invocation. A verify lock refusal remains exit 73; no retry/poll is added. Missing frontend tools or an unavailable container offline store return 75 (infrastructure, not a code verdict). `scripts/test verify` alone remains the Go/schema/harness gate; `--in-gate-image` retains its existing Docker-free-leg behavior.

`scripts/check-frontend` matches CI: frozen dependency installation, then `format:check`, `lint`, `typecheck`, `test`, `build`. The pnpm version must equal `frontend/package.json`'s `packageManager`. Install scripts are disabled; the explicitly invoked checks execute the candidate scripts. On a host, installation may use the registry. With `FISHHAWK_GATE_CONTAINER=1`, it uses only a writable temporary copy of `/opt/fishhawk-pnpm-store`, installed at image build time from the frontend lockfile. A candidate requiring uncached dependencies needs a gate-image rebuild from that candidate before the gate can judge it; there is no network fallback in the container. See `deploy/gate-image/README.md`.

`scripts/test-verify-change` drives the real wrapper through disposable git histories, including deletion/rename/untracked paths, unknown bases, failure ordering and exit-code propagation. It runs in `_verify_gate_harnesses`. `frontend/**` is now a verdict-wide input in the live declaration and its committed example, because a frontend base change can invalidate the broader workflow verification result (ADR-124).

## Agent context gate (#4886)

`scripts/check-agent-context` validates repository-owned prompt entrypoints,
task-guide inline local file links and the canonical/mirror skill directories.
It uses Python 3.9+ standard library only. `scripts/test-agent-context` exercises
isolated clean/over-budget/missing-file/broken-link/invalid-import/skill-mirror
fixtures. Verify runs both the harness and the real checkout check before the
no-tests return. A missing/nonexecutable checker skips with a diagnostic for
minimal wrapper fixture trees; a normal checkout must ship both executables.

Budgets, navigation syntax/limitations, source ownership and migration/scenario
coverage live in [docs/agents/README.md](../docs/agents/README.md). Changing a link
target's existence can change the result; the basedelta table and matching live/
example declarations therefore enumerate the checked guides, linked targets
and skill surfaces as global inputs. These changes require re-verification;
unlinked documentation retains its existing classification. Add new route
targets to the leg inputs and both declarations together.
