# Fishhawk specs

Machine-readable schemas and reference docs for the v0 surfaces that span the runner, the backend, and customer repos. The workflow and plan schemas freeze at Day 21 of the v0 build (`MVP_SPEC.md` §8) — never break in place; bump to a new version (`workflow-v1`, `standard_v2`, `operator-role-v1`...) and keep the old schema readable.

## Files

| Spec | Reference doc | JSON Schema | Example(s) |
|---|---|---|---|
| Workflow spec v0 (`.fishhawk/workflows.yaml`) | [`workflow-v0.md`](workflow-v0.md) | [`workflow-v0.schema.json`](workflow-v0.schema.json) | [`examples/workflow-v0-feature-change.yaml`](examples/workflow-v0-feature-change.yaml), [`examples/workflow-v0-routine-change.yaml`](examples/workflow-v0-routine-change.yaml) |
| Workflow spec v1 (`.fishhawk/workflows.yaml`, ADR-046) | [`workflow-v1.md`](workflow-v1.md) | [`workflow-v1.schema.json`](workflow-v1.schema.json) | [`examples/workflow-v1-acceptance.yaml`](examples/workflow-v1-acceptance.yaml) (feature_change with a v1.3 acceptance stage — the verbatim operator companion-commit stanza); base grammar in [`workflow-v0.md`](workflow-v0.md) |
| Workflow spec v2 (`.fishhawk/workflows.yaml`, ADR-067) | [`workflow-v2.md`](workflow-v2.md) — the **complete standalone** reference for major 2 (E52.9 / #2221); no earlier major is needed to look up a v2 field | [`workflow-v2.schema.json`](workflow-v2.schema.json) | [`examples/workflow-v2-backlog-grooming.yaml`](examples/workflow-v2-backlog-grooming.yaml) (the SHIPPED backlog-grooming declaration: a NON-code-change workflow on the plan/implement/review types — propose → gate → apply, producing no diff (E52.7 / #2219), carrying the non-diff `applies_to: {trigger: […]}` routing form, `autonomy: low` plus the four-class grooming action matrix, and a forge-neutral `approvals` gate per gated stage (E54.4 / #2236); read from disk and asserted by `TestShippedGroomingExample_*`), [`examples/workflow-v2-milestone-scoping.yaml`](examples/workflow-v2-milestone-scoping.yaml) (the illustrative milestone-scoping grooming variant declaring the non-delegable `milestone` action class at `mode: report`; E54.9 / #2309), [`examples/workflow-v2-upkeep-scan.yaml`](examples/workflow-v2-upkeep-scan.yaml) (the upkeep-scan declaration: a single plan-typed stage producing `upkeep_report`, with the server filing approved findings on captain approval, no diff and no charter, on a weekly `schedule`; E79.2 / #3726 — runnable once an operator authors an `upkeep_scan` workflow in their repo's `.fishhawk/workflows.yaml` (nothing enables it by default); read from disk and asserted by `TestShippedUpkeepScanExample_*` and the CLI `TestRunValidate_UpkeepScanExample_NoCharter_OK`), [`examples/workflow-v2-user-report-scan.yaml`](examples/workflow-v2-user-report-scan.yaml) (the user-report-scan declaration: ONE plan-typed propose stage producing `comms_report` behind a captain approval gate, no egress, no apply stage, no diff, on a weekly `schedule`; E81.5 / #3775 — NOT runnable until #4015–#4017 land, so do not register it yet; read from disk and asserted by `TestShippedUserReportScanExample_*` and the CLI `TestRunValidate_UserReportScanExample_NoCharter_OK`), [`examples/workflow-v2-release-acceptance.yaml`](examples/workflow-v2-release-acceptance.yaml) (the post-deploy acceptance release: a staging-only delegating `deploy` stage, then an `acceptance` stage consuming its `deployment` artifact longhand with an `egress` allowance for the deployed host; E35.1 / #1598, ADR-053 — the stanza the operator hand-applies to the live `release` workflow; read from disk and asserted by `TestReleaseAcceptanceExample_Parses` and the CLI `TestRunValidate_ReleaseAcceptanceExample_OK`), [`examples/workflow-v2-hotfix-change.yaml`](examples/workflow-v2-hotfix-change.yaml) (the incident hotfix preset: `feature_change`'s plan → implement → preview acceptance → human review at emergency cadence, with an enforced `limit_usd` on every stage, `max_files_changed: 15`, a `20m` `max_stage_runtime`, `applies_to.trigger: [diff]` for alert-started runs, and `autonomy: medium` with explicit gated `approve` / `waive` / `merge` plus the nine-event `page_human_on`; E35.5 / #1602, ADR-053 — the stanza an operator copies into `.fishhawk/workflows.yaml`; read from disk and asserted by `TestHotfixChangeExample_*`, the server seam tests `TestStartAlertRun_ShippedHotfixChangePresetAdmitted` and `TestGetRun_HotfixChangePreset_DelegationKeepsMergeHuman`, and the CLI `TestRunValidate_HotfixChangeExample_OK`), [`examples/workflow-v2-reuse.yaml`](examples/workflow-v2-reuse.yaml) + its generated resolved form [`examples/workflow-v2-reuse.resolved.json`](examples/workflow-v2-reuse.resolved.json) (`defaults` / `extends`; E52.4 / #2216) |
| workflow-v1 → workflow-v2 migration (`fishhawk migrate-spec`, E52.8 / #2220) | [`workflow-migration.md`](workflow-migration.md) | — (translates between the v1 and v2 schemas above) | golden fixture pair in `cli/internal/spec/testdata/migrate/` |
| Plan artifact `standard_v1` | [`plan-standard-v1.md`](plan-standard-v1.md) | [`plan-standard-v1.schema.json`](plan-standard-v1.schema.json) | [`examples/plan-standard-v1-example.json`](examples/plan-standard-v1-example.json) |
| Clarification request artifact (`standard_v1` sibling) | [`clarification-request-v1.md`](clarification-request-v1.md) | [`clarification-request-v1.schema.json`](clarification-request-v1.schema.json) | inline in [`clarification-request-v1.md`](clarification-request-v1.md#example) |
| Grooming report artifact (plan-stage sibling, ADR-065 §3) | [`grooming-report-v1.md`](grooming-report-v1.md) | [`grooming-report-v1.schema.json`](grooming-report-v1.schema.json) | [`examples/grooming-report-v1-example.json`](examples/grooming-report-v1-example.json), [`examples/grooming-report-v1-milestone-example.json`](examples/grooming-report-v1-milestone-example.json) (the optional `milestone_scope` variant — a scoped, sequenced release milestone with the calls it declined to make, E54.9 / #2309) |
| Upkeep report artifact (plan-stage sibling, E79 / #3921) | [`upkeep-report-v1.md`](upkeep-report-v1.md) | [`upkeep-report-v1.schema.json`](upkeep-report-v1.schema.json) | [`examples/upkeep-report-v1-example.json`](examples/upkeep-report-v1-example.json) (one finding per source: a flake citing two runs, a toolchain drift across two files, a deprecation), [`examples/upkeep-report-v1-advisory-example.json`](examples/upkeep-report-v1-advisory-example.json) (the `advisory` source, #3750: a govulncheck `called` high finding with its call path, a govulncheck `imported` low finding, a pnpm_audit `unanalyzed` medium finding with `fixed_version: null`, and a `source_degrades` entry naming a source that could not run; kept SEPARATE so the three-finding example stays byte-identical) |
| Comms report artifact (plan-stage sibling, E81.5 / #4015) | [`comms-report-v1.md`](comms-report-v1.md) | [`comms-report-v1.schema.json`](comms-report-v1.schema.json) | [`examples/comms-report-v1-example.json`](examples/comms-report-v1-example.json) (one draft clustering two issue reports under rubric `U1`, one `n_drift` entry against non-goal `N2`, one `not_drafted` question). The schema covers SHAPE only: the semantic rules (`plan.CheckCommsReportSemantics`) and the ingest's gather-anchored checks are not run by `check-jsonschema` |
| Crew message (`crew-message-v1`, ADR-081 rule 1) — a standalone contract, NOT a plan `ArtifactKind` | [`crew-message-v1.md`](crew-message-v1.md) | [`crew-message-v1.schema.json`](crew-message-v1.schema.json) | one valid fixture per type in `backend/internal/crewmessage/testdata/valid/`; inline example in [`crew-message-v1.md`](crew-message-v1.md#example) |
| Captain request raise body (`captain-request-v1`, ADR-159 D1) — a standalone contract with NO embedded mirror | [`captain-request-v1.md`](captain-request-v1.md) | [`captain-request-v1.schema.json`](captain-request-v1.schema.json) | `backend/internal/captainrequest/testdata/raise-decision.json`, `raise-action.json` |
| ADR topic map (`adr-topics-v1`, ADR-120 D2) beside the declared index, no embedded mirror | [`adr-topics-v1.md`](adr-topics-v1.md) | [`adr-topics-v1.schema.json`](adr-topics-v1.schema.json) | [Inline example](adr-topics-v1.md#example) |
| Offline ADR clause declarations (`adr-clauses-v1`, ADR-120 A2), no embedded mirror | [`adr-clauses-v1.md`](adr-clauses-v1.md) | [`adr-clauses-v1.schema.json`](adr-clauses-v1.schema.json) | [Synthetic index](examples/adr-clauses-v1/index.json) and [four declarations](examples/adr-clauses-v1/clauses/) |
| Offline ADR clause approval bytes (ADR-170), no embedded mirror | [`adr-clause-approval-v1.md`](adr-clause-approval-v1.md) | — | [Statement](adr-clause-approval-v1.md#statement) and [manifest vectors](adr-clause-approval-v1.md#manifest) |
| ADR ratification statement v2 (ADR-113 as amended by ADR-169), no embedded mirror | [`adr-ratification-statement-v2.md`](adr-ratification-statement-v2.md) | — | [Ordinary](adr-ratification-statement-v2.md#ordinary) and [editorial](adr-ratification-statement-v2.md#editorial) |
| Manual ADR consolidations (ADR-120 D4 as amended by ADR-171) | [`adr-consolidations-v1.md`](adr-consolidations-v1.md) | — | [`examples/adr-consolidations-v1.json`](examples/adr-consolidations-v1.json) |
| Operator role spec v0 (shipped default + `.fishhawk/operator.yaml` overlay, ADR-040) | [`operator-role.md`](operator-role.md) | [`operator-role.schema.json`](operator-role.schema.json), [`operator-role-overlay.schema.json`](operator-role-overlay.schema.json) | [`operator-role-default.yaml`](operator-role-default.yaml) (shipped default — a product artifact, synced like the schemas), [`examples/operator-role-overlay-example.yaml`](examples/operator-role-overlay-example.yaml) |
| Watch role spec v0 (the officer of the watch's shipped playbook, no overlay, ADR-151) | [`watch-role.md`](watch-role.md) | [`watch-role.schema.json`](watch-role.schema.json) | [`watch-role-default.yaml`](watch-role-default.yaml) (shipped default — a product artifact, synced like the schemas) |

All schemas are JSON Schema Draft 2020-12.

## Validating locally

Standalone JSON Schema checks only the syntax of workflow-v2 `forge_checks.wait`.
Use `fishhawk validate` for the backend's representability and inclusive
1m–24h bounds. The `--emit-resolved` pipeline below skips that product check.

```sh
# install once
brew install check-jsonschema

# validate the schemas themselves against the JSON Schema meta-schema
check-jsonschema --check-metaschema docs/spec/*.schema.json

# validate examples. A workflow file is validated against the major it
# DECLARES — routing is per-document, not per-repo. This repo's own
# .fishhawk/workflows.yaml is listed under the v2 command below because the
# operator migration to workflow-v2 has landed (see workflow-migration.md);
# if it is ever migrated again, it moves to the command for the new major.
check-jsonschema --schemafile docs/spec/workflow-v0.schema.json \
    docs/spec/examples/workflow-v0-feature-change.yaml \
    docs/spec/examples/workflow-v0-routine-change.yaml

check-jsonschema --schemafile docs/spec/workflow-v1.schema.json \
    docs/spec/examples/workflow-v1-acceptance.yaml

# Plain v2 examples need no reuse resolution. The live spec extends stages.
check-jsonschema --schemafile docs/spec/workflow-v2.schema.json \
    docs/spec/examples/workflow-v2-backlog-grooming.yaml \
    docs/spec/examples/workflow-v2-milestone-scoping.yaml \
    docs/spec/examples/workflow-v2-upkeep-scan.yaml \
    docs/spec/examples/workflow-v2-user-report-scan.yaml \
    docs/spec/examples/workflow-v2-release-acceptance.yaml \
    docs/spec/examples/workflow-v2-hotfix-change.yaml

# NOT examples/workflow-v2-reuse.yaml: v2 `defaults` / `extends` are resolved
# BEFORE schema validation, so the schema only ever sees the RESOLVED document
# (workflow-v2.md § "Where errors point"). A raw check-jsonschema run rejects
# the unresolved source — a stage inheriting its executor reads as missing one.
# Use `fishhawk validate` (which resolves reuse first) for a reuse-bearing spec.
#
# To keep check-jsonschema in the loop anyway, pipe it the RESOLVED document
# (E52.22 / #2351). --emit-resolved writes the resolved YAML to stdout and
# nothing else; --default-filetype yaml is required because check-jsonschema
# assumes JSON on stdin. Emit RESOLVES without VALIDATING, so exit 0 from the
# left half means 'resolvable', not 'valid' — the schema verdict is the right
# half's. The emitted form drops comments, key order and anchors: never write
# it back over the source.
fishhawk validate .fishhawk/workflows.yaml
fishhawk validate docs/spec/examples/workflow-v2-reuse.yaml
fishhawk validate --emit-resolved .fishhawk/workflows.yaml | check-jsonschema --schemafile docs/spec/workflow-v2.schema.json \
        --default-filetype yaml -

check-jsonschema --schemafile docs/spec/plan-standard-v1.schema.json \
    docs/spec/examples/plan-standard-v1-example.json

check-jsonschema --schemafile docs/spec/grooming-report-v1.schema.json \
    docs/spec/examples/grooming-report-v1-example.json \
    docs/spec/examples/grooming-report-v1-milestone-example.json

check-jsonschema --schemafile docs/spec/upkeep-report-v1.schema.json \
    docs/spec/examples/upkeep-report-v1-example.json \
    docs/spec/examples/upkeep-report-v1-advisory-example.json

check-jsonschema --schemafile docs/spec/comms-report-v1.schema.json \
    docs/spec/examples/comms-report-v1-example.json

# A crew message carries no docs/spec/examples/ file: its fixture corpus lives
# beside the Go validator that later E77 children reuse. NOTE this command
# checks the SCHEMA layer only — ARCHITECTURE §6 invariant #8 (no message is
# addressed to an implement stage) and the response_required rule are enforced
# ONLY by backend/internal/crewmessage.Validate, so a `check-jsonschema` pass is
# not a valid crew message. See crew-message-v1.md § Invariants.
check-jsonschema --schemafile docs/spec/crew-message-v1.schema.json \
    backend/internal/crewmessage/testdata/valid/consult.json \
    backend/internal/crewmessage/testdata/valid/finding.json \
    backend/internal/crewmessage/testdata/valid/work_request.json \
    backend/internal/crewmessage/testdata/valid/notice.json \
    backend/internal/crewmessage/testdata/valid/escalation.json

# A captain request raise body has no embedded mirror; the Go validator
# (backend/internal/captainrequest.ParseRaise) is the runtime enforcement and
# its schema_test.go pins this file. This command checks the SCHEMA layer only:
# most text rules, the detail line bound, the seat_label reserved words and
# exactly-one-recommended are Go-only. See captain-request-v1.md § Text rules.
check-jsonschema --schemafile docs/spec/captain-request-v1.schema.json \
    backend/internal/captainrequest/testdata/raise-decision.json \
    backend/internal/captainrequest/testdata/raise-action.json

# Check the offline declarations against the canonical schema, then test
# strict decoding, local ownership, path matching, fixtures, routing and the approval byte vectors.
check-jsonschema --check-metaschema docs/spec/adr-clauses-v1.schema.json
check-jsonschema --schemafile docs/spec/adr-clauses-v1.schema.json docs/spec/examples/adr-clauses-v1/clauses/*.json
scripts/test single -count=1 -run '^Test(DeclarationSchema|SchemaRouting|ExampleFiles|DeclarationShape|DeclarationScope|StatementBytes|ManifestBytes|DigestUses)$' ./backend/internal/adrclause/

check-jsonschema --schemafile docs/spec/operator-role.schema.json \
    docs/spec/operator-role-default.yaml

check-jsonschema --schemafile docs/spec/operator-role-overlay.schema.json \
    docs/spec/examples/operator-role-overlay-example.yaml

check-jsonschema --schemafile docs/spec/watch-role.schema.json \
    docs/spec/watch-role-default.yaml
```

The Go-based validators that ship in the runner and backend (E1.3 / #18, E1.5 / #20) are the canonical enforcement point; this CLI is for local sanity-checks and review.

## Versioning

- The schema's filename pins the version (`workflow-v0.schema.json`, `plan-standard-v1.schema.json`).
- Inside each schema, the `$id` URL also pins the version.
- `version` (workflow spec), `plan_version` (plan artifact), and `spec_version` (operator role) are required, single-value enums.
- Breaking changes go to a new file (`workflow-v1.schema.json`, `plan-standard-v2.schema.json`). The validators carry every version forever so old audit log entries stay readable.
- **Coexistence is live for the workflow spec across three majors (ADR-046 / #1381; ADR-067 / #2213).** `workflow-v0.schema.json`, `workflow-v1.schema.json`, and `workflow-v2.schema.json` coexist; the backend and CLI validators compile all three at init and route a spec by its `version` major (`0.x` → v0, `1.x` → v1, `2.x` → v2), failing closed on an unrecognized major (`≥ 3`). v1 began as a structural copy of v0 and then added the deploy/acceptance surfaces; **v2 BEGAN as a structural copy of v1** — validation-identical grammar, only descriptions, `$id`, `title`, and the `version` property differing — with the version enum collapsed to the single token `"2"` (no minor chain; field acceptance is by schema declaration, ADR-067 scope item 4); the E52 children have since diverged it into a schema of its own, so the interim copy-fidelity check is **retired** (#2320) and each deliberate delta is recorded in the appendix of [`workflow-v2.md`](workflow-v2.md) and in `backend/internal/spec/README.md`. Since E52.9 (#2221), [`workflow-v2.md`](workflow-v2.md) is a **complete standalone reference** — v0 and v1 are no longer the reader's path to a v2 field. `/healthz` advertises the `workflow-v0`, `workflow-v1`, and `workflow-v2` embedded-schema hashes.
- **v0 and v1 are FROZEN majors, not removed, and no removal is planned.** Both are pinned by content digest in `backend/internal/spec` (`TestFrozenMajorsV0AndV1AreImmutable`) so an edit to a shipped major fails a test rather than only a convention. Their schemas stay embedded, compiled, routed and validated forever: every audit-log run and every already-committed spec keeps working with no action. A **new** spec on v0 or v1 is still **accepted** — nothing rejects a `0.x` / `1.x` document — but is **discouraged**: `fishhawk init` emits v2 presets, the reuse / legibility / autonomy work exists only at v2, and [`workflow-migration.md`](workflow-migration.md) (`fishhawk migrate-spec`) translates an existing v1 document with an approval-eligibility report. No removal date is set.

Additive, non-breaking changes within a major version are permitted (e.g., adding an optional field) — but these are still rare and require a corresponding update to the validator's tests.

## See also

- `docs/MVP_SPEC.md` §4.1–§4.3 — the primitives, the canonical example, and the plan-artifact requirements.
- `docs/ARCHITECTURE.md` §4 — workflow run lifecycle, where these artifacts flow.
- `CLAUDE.md` — the canonical-references list that points future agents here.
