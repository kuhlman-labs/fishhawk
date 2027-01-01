# configsource

The single registry of deprecated configuration variables and the
workflow-spec fields that replace them (ADR-161 D6 steps 1-2,
[#5996](https://github.com/kuhlman-labs/fishhawk/issues/5996)). Leaf package:
it imports only `backend/internal/run` for the stage-kind set.

## Contract

An `Entry` is `{Variable, Field, Process, StageKinds}`:

- `Variable` matches `^FISHHAWKD?_[A-Z0-9_]+$`. A `runner` entry starts with
  `FISHHAWK_`; a `fishhawkd` entry starts with `FISHHAWKD_`.
- `Field` is the replacing spec path, non-empty, over `[a-z0-9_.[\]]`.
- `Process` is `runner` (read from the runner's environment, per stage kind)
  or `fishhawkd` (read from the daemon's environment, outside any stage).
- `StageKinds` are `run.StageType` values. A runner entry names at least one;
  a fishhawkd entry names none.

`NewRegistry(entries...)` validates fail-closed: one invalid entry fails the
whole registry. Variables are unique, and runner fields are unique. It copies
each entry before validating it, and every accessor returns copies, so the
registry is immutable after validation. `Entries()` is sorted by variable;
`Lookup(variable)` and `RunnerEntriesFor(stageKind)` read it. A nil
`*Registry` is empty. `ValidVariable` and `ValidField` expose the two
charsets for the ingest to reuse.

`Default()` returns the shipped table, validated once, and panics on an
invalid entry. `TestDefaultRegistry_Validates` pins the table at test time, so
an invalid entry never reaches fishhawkd start.

## Shipped entries

| Variable | Field | Process | Stage kinds | Issue |
|---|---|---|---|---|
| `FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS` | `stages[].replay.max_scenarios` | `runner` | `acceptance` | [#6001](https://github.com/kuhlman-labs/fishhawk/issues/6001) |
| `FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS` | `stages[].replay.time_cap` | `runner` | `acceptance` | [#6001](https://github.com/kuhlman-labs/fishhawk/issues/6001) |
| `FISHHAWK_GATE_SCOPED_PREPASS` | `stages[].executor.verify.scoped_prepass` | `runner` | `implement` | [#6000](https://github.com/kuhlman-labs/fishhawk/issues/6000) |

`FISHHAWK_GATE_SCOPED_PREPASS` is the first shipped entry. The runner's
`scopedPrepassDemand` (`runner/cmd/fishhawk-runner/verifyscope.go`) names the
same field and variable, and both sides are pinned to the shared fixture
`testdata/wire/scoped_prepass_demand.json` (`TestDefaultRegistry_ScopedPrepassEntry`
here). The runner resolves the field only on a verify-gated implement stage.
A gate-less implement stage (no verify command) therefore reports no source,
and the backend records `unreported` for it. That `unreported` is EXPECTED
for a gate-less implement stage and does not mean an older runner
(`TestRecordDemandSources_ShippedScopedPrepassEntry` in `backend/internal/server`).

Acceptance resolves both replay caps even without a verify gate. A raw
trace records both sources in one `demand_sources_recorded` row. Only
missing fields are synthesized as `unreported`, including both fields for
an older sender without evidence. Recording sources gives no verification
or coverage credit. `TestDefaultRegistry_AcceptanceReplay` checks the
mappings against `testdata/wire/acceptance_replay_validation.json`.

## Adding an entry (D6 migrations #5998-#6003)

Add one entry per deprecated variable to `shipped` in `configsource.go`
in the PR that moves its consumer onto the spec field. A runner migration
also adds a `runner/internal/demandsource` call site whose
`Demand{Field, Variable}` names the same field and variable.
The runner module cannot import this package, so the compiler cannot
check that match. A mismatch is visible in the migration's own end-to-end test:
the backend records the runner's reported field and synthesizes `unreported`
for the registry's field.

## Demand-source vocabulary

A runner reports each registered field's source as `spec` (with level `stage`
or `workflow`), `host_fallback` (naming the variable, never its value) or
`default`. The backend records `unreported` for a registered runner field the
runner did not report for an applicable stage kind or reported outside that
set, and never records it as honoured. A missing report usually means an
older runner, but not always: a field the runner resolves only on some stages
of that kind (see Shipped entries) also reads `unreported` on the others. The
constants `SourceSpec`, `SourceHostFallback`, `SourceDefault`,
`SourceUnreported`, `LevelStage` and `LevelWorkflow` name them.

## config_deprecated_source

`EventDeprecatedSource` (`config_deprecated_source`) is a LOG event, never an
audit category. `DeprecationLog` is fishhawkd's logger:
`NewDeprecationLog(reg, logger).HostFallback(variable)` emits one WARN record
per registered fishhawkd variable per process, with only the `variable`,
`field` and `source=host_fallback` attributes. Its API accepts no value. An
unregistered or runner-process variable logs nothing and returns false. The
runner writes the same event as a JSON line to its log sink
(`runner/internal/demandsource`), and only when it can honour the field.

## Readers

- `fishhawk_doctor`'s `deprecated_config` rung (`backend/internal/mcpserver`,
  `onboard.go` `newDeprecatedConfigRung`) lists the registered variables the
  MCP process's own environment sets, by name only.
- fishhawkd's migrations call `DeprecationLog.HostFallback`.
- The trace ingest synthesizes `unreported` from `RunnerEntriesFor`.
