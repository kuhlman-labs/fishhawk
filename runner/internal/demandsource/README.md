# demandsource — where a repository demand value came from

Long-form contract for `runner/internal/demandsource`. Anchor issue:
**[#5996](https://github.com/kuhlman-labs/fishhawk/issues/5996)** (ADR-161 D6
steps 1-2).

## The problem

ADR-161 moves repository demand (what a repository asks a stage to do) off
host-global `FISHHAWK_*` variables and into the workflow spec. During each
migration the old variable stays as a fallback. The runner must report which
source it applied, so a reviewer can tell a spec value from a host value, and
it must say once per variable that a deprecated host variable was used.

## Sources

`Recorder.Resolve(Input)` classifies one field into the closed vocabulary:

| Source | Meaning |
|---|---|
| `spec` | The spec declared the field and this runner honoured it. `Level` is `stage` or `workflow`. |
| `host_fallback` | The spec was silent, or this runner cannot honour it, and the host variable was non-empty after `strings.TrimSpace`. `Variable` names it; the value is never recorded. |
| `default` | Neither the spec nor the host variable supplied a value. |

Precedence when `CanHonour` is true: stage-declared, workflow-declared, a
non-empty host variable, the default.

`CanHonour` false (ADR-160 D4: this runner cannot apply the spec field) skips
the spec. For a field the spec **declares**, that is a refusal unless the
call site opted in:

- `Demand.AllowUnhonoredFallback` false (the default): `Resolve` returns
  `ErrDeclaredFieldUnhonoured` and records and logs nothing. A requirement field
  (ADR-161 D2 item 3) cannot silently run on the host value or the default; the
  caller fails the stage.
- `Demand.AllowUnhonoredFallback` true: the field resolves `host_fallback` or
  `default` with `DeclaredUnhonored` set. Only a field with a decided fallback
  sets it, such as `FISHHAWK_GATE_IMAGE` under ADR-063's unhonoured-declaration
  fallback in `local` / `self-hosted`.

A spec-silent field on a runner that cannot honour it is not a refusal: nothing
was declared.

## The log line

A `host_fallback` resolution with `CanHonour` true writes one JSON line to the
runner's log sink, once per variable per `Recorder` (one `Recorder` per stage
process):

```json
{"event":"config_deprecated_source","variable":"FISHHAWK_GATE_IMAGE","field":"stages[].gate_container","source":"host_fallback"}
```

It names the variable and the field and never the value. It is a log line,
never an audit category. A runner that cannot honour the field does not log
(ADR-161 D6 step 2): the operator cannot act on it by editing the spec.

## Values

`Resolution.HostValue()` returns the trimmed host value a `host_fallback`
classification checked, so the call site applies exactly that value rather than
re-reading the environment. Recorded copies (`Resolutions()`) carry it empty,
so it never reaches `gate_evidence`.

## Recording

`Resolutions()` returns one entry per field, the latest resolution winning, in
first-resolved order. The runner passes them to `composeGateEvidence` as the
runner-owned `runnerDemandSources` record, which becomes
`gate_evidence.demand_sources` (capped at 32). See `runner/README.md`
§ "Demand sources".

A malformed `Demand` returns `ErrMalformedDemand` and records nothing: the field
must be 1 to 200 bytes of `[a-z0-9_.[]]`, and the variable must match
`^FISHHAWK_[A-Z0-9_]+$` (a `FISHHAWKD_` name belongs to fishhawkd). A nil
`*Recorder` resolves through `os.Getenv` without recording or logging.

## The registry

`backend/internal/configsource` is the single registry of deprecated
variables and their replacement spec fields. The runner module cannot import
it, so each migration's call site names its `Field` and `Variable` in a
`Demand` that must match its registry entry. Drift is not compile-checked, but
it is visible: the backend records the runner's reported field and synthesizes
`unreported` for the registry's field, so a mismatched migration shows two
entries in its own end-to-end test.

The first production call site is `resolveScopedPrepass` in
`runner/cmd/fishhawk-runner/verifyscope.go`
([#6000](https://github.com/kuhlman-labs/fishhawk/issues/6000)): its `Demand`
names `stages[].executor.verify.scoped_prepass` and
`FISHHAWK_GATE_SCOPED_PREPASS`, pinned to the registry entry through
`testdata/wire/scoped_prepass_demand.json`. It sets `StageDeclared` when the
served value is non-empty and `CanHonour` only when it is a member this runner
knows, so an unknown member is `ErrDeclaredFieldUnhonoured` (the field does
not set `AllowUnhonoredFallback`) and the runner refuses the stage. It resolves
only on verify-gated implement stages. Each other D6 migration (#5998-#6003)
adds its own call site beside its registry entry.

## Tests

`demandsource_test.go`: spec precedence at each level with the host variable
set, host fallback logging once with no value in the log or the record, the
default for unset and whitespace values, the `CanHonour` log gate and spec skip,
the `AllowUnhonoredFallback` refusal, malformed demands, one entry per field,
once per variable, and the nil recorder.
