# Verification contracts

Use `verify-gate` for execution and `diagnose-red` for an unexplained failure.
[scripts/README.md](../../scripts/README.md) owns gate ordering, flags,
preconditions and failure semantics; [testing rules](testing.md) cover fixtures.

## Gates and scope

The runner's verify gate for this repository's implement stages runs
`scripts/verify-change`: path-aware frontend checks followed by the full
Go/schema gate. See scripts/README § Workflow
verification for offline dependencies and infrastructure exit 75.

- `scripts/test` runs `go test -race` in every registered module; `coverage`
  also checks aggregate coverage. `verify` adds lint, document/schema gates and
  gate harnesses before tests, folding patch coverage into that same test loop.
  `verify --no-tests` omits tests and patch coverage. Do not report it as full verify.
- Full verify is required before push/open PR from an operator checkout or
  shell, and in a run stage with no configured runner gate; inside a run with
  one, see [Run-context rule](#run-context-rule). Scoped verify restricts only the
  test loop, skips patch coverage with a reason, and widens to full on unknown
  packages. The runner performs full verification of the passing SHA; its
  outside-only failure absorption is narrowly defined in
  [runner documentation](../../runner/README.md), not a general skip license.
  A decomposition child's implement gate is the exception: it runs the scoped
  slice gate, and the parent's fan-in merge-candidate pass is the full verify.
- The per-repository lock is shared across worktrees and isolated runner clones.
  A shell refusal (exit 73) is final for that invocation. Do not poll or retry;
  use `scripts/test single` for focused work. Runner wait/displacement rules are
  implemented by the wrapper; do not imitate them in a shell.
- Tests aggregate every failing module rather than stopping at the first one.
  Report all failed modules/tests, distinguish build failures and skips, and
  preserve diagnostics. A failing full loop does not establish patch coverage.
- Aggregate coverage is at least 80% across modules, excluding generated `/db/`.
  Patch coverage is at least 85% of changed statements with a five-statement
  floor; untracked Go files count. Its pre-test snapshot prevents tree rewrites
  from converting a real failure into a skip. Never use dev bypass knobs to
  claim a passing gate. See scripts/README for precondition versus integrity failures.
- CI gates patch coverage too, on pull requests (`Go (coverage gate)`, #5827),
  with the same threshold, floor, exclusion and snapshot, against the PR base
  SHA. It is stricter than local verify in two ways. It fails closed where local
  verify skips: no usable base, or Go changes with no profiles. And it credits
  per package, because the legs use no `-coverpkg`, so a sibling package's
  test does not count. A CI pass implies a local pass; the reverse does not hold.

### Run-context rule

This is the canonical statement of how a Fishhawk run agent verifies its change
(#5148). The runner stamps `FISHHAWK_RUN_AGENT` on every agent it spawns
(`RunAgentEnvVar` in `runner/internal/agent/agent.go`); `scripts/is-run-agent`
checks it (scripts/README § `is-run-agent`). The marker is not
`FISHHAWK_RUN_ID`. It only selects the agent's verification workflow and never
substitutes for the gate.

When the implement prompt states that the stage has a configured runner verify
gate (`executor.verify.command`), the run agent runs focused `scripts/test
single` plus a scoped `scripts/test verify --packages ...` only. It does not run
`scripts/verify-change` or a full `scripts/test verify`, even when a plan step
names one. The runner's gate runs the configured command on the finished change
under its own budget; on red it fails the stage or routes a bounded verify-fix
iteration (runner/cmd/fishhawk-runner/README.md § Committed-tree verify-fix
loop). When the prompt says no gate is configured, or outside a run (an operator
checkout or shell), the full verify before push/open PR still applies.

## Toolchain and execution environment

Run `scripts/check-gate-image --host` for the host lint-toolchain precondition;
read the current pins from `deploy/gate-image/Dockerfile`. The exact lint version,
its build Go major/minor and standalone gofmt must match the checker. A mismatch
is environmental: prefer the pinned toolchain on PATH or `--in-gate-image`.
`go env -w GOTOOLCHAIN=...` changes global configuration and switches `go`, not
standalone gofmt. Do not make that persistent change without authorization.

`--in-gate-image` gives CI parity to Docker-free legs, not full runner isolation.
Its override is `FISHHAWK_TEST_GATE_IMAGE`; `FISHHAWK_GATE_IMAGE` configures
spawned runners instead. Rebuild the operator's local gate image after Dockerfile
or pin changes, and after frontend dependency-manifest changes. Use the named
frontend build context documented in the image README. A runner build with `--network=none` cannot build this networked
Dockerfile; see [gate-image documentation](../../deploy/gate-image/README.md).

On unexplained red, check host load first, then tools, Docker and reproducibility
on the base. Red on clean main alone does not prove an environmental cause.
Do not clear shared caches or remove live testcontainers as speculative fixes.

## Changing the verification machinery

Register every new verify leg/harness and its inputs in
`backend/internal/basedelta/verifylegs_test.go`; ensure the live repository
`verdict_transfer` declaration covers its inputs. The declaration is
operator-authored. See scripts/README § Leg registration and
[basedelta](../../backend/internal/basedelta/README.md).

Pin tools downloaded and executed by CI/release run steps to immutable versions
or tags, including shell installers and npx packages. GitHub Actions major refs
are the exception, managed by Dependabot. Keep CI/tool documentation/gate-image
pins consistent; search skills for repeated facts and update them together.
`scripts/check-skill-facts` checks repeated skill literals offline (#3943).
Local/runner verify warns on drift so an implement stage can hand protected-file
repairs to the operator; required CI runs the strict check. Missing/malformed
canonical inputs fail both modes. Resolve warnings in the same operator PR
before CI passes; do not retry an implement stage on a forbidden skill file.

Helm render tests skip when helm is absent; report that gap. Registry probes
have their own reachability/sentinel skip conditions. Review-prompt evidence is
an additional path-triggered check outside verify; see
[change checklists](change-checklists.md).

## Required GitHub Actions validation

[scripts/README.md](../../scripts/README.md) § "Required GitHub Actions validation"
owns the full contract (#4885). Pin hosted runners to `ubuntu-24.04` /
`ubuntu-24.04-arm`; upgrade deliberately, never through `ubuntu-latest`.

`CI Pass` depends on always-on `repository-checks` (`verify --no-tests`,
recorded review-prompt evidence, workflow lint/contracts), the filtered Go
matrix/coverage (aggregate and, on pull requests, patch), frontend/OpenAPI/site
builds, and reusable Helm/Terraform/
gate-image checks. Filters must include embedded schemas, migrations, fixtures
and canonical inputs, not just source extensions. Keep new validation jobs in
`ci-pass.needs` and update `scripts/test-ci-workflows.py`. The four ADR-157 leaf
jobs check out the PR head SHA, not the merge ref. Renaming one strands the
forge-check declaration (scripts/README § "ADR-157 head checkout").

Main image publishing runs only after that gate for the same push, with
serialized, freshness-checked promotion. Gate images publish the tested
archives without rebuilding. Production environment settings are live GitHub
configuration and must satisfy `infra/terraform/README.md` before apply;
YAML comments are not protection rules.
