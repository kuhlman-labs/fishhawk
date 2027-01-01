# Watch role spec `watch-role-v0`

The contract for the officer of the watch (ADR-151 / #5697, E116.10 / #5719): the agent session that stands the watch over every campaign on one repository for the captain. The role spec defines **behavior**: the playbook, how each grant is used and what to do when it is not, escalation posture, what stays human and what is forbidden. **Authority** is not expressed here. It is the grant the captain fixes at attach, enforced by the server's route and `/mcp` tool allow-lists for the watch seat (ADR-151 D2 Enforcement, [`backend/internal/watchseat/README.md`](../../backend/internal/watchseat/README.md)). Nothing in this spec lets a watch token do more than its grant.

- Canonical schema: [`watch-role.schema.json`](watch-role.schema.json) (JSON Schema Draft 2020-12, `$id` pins `watch-role-v0`).
- Shipped default: [`watch-role-default.yaml`](watch-role-default.yaml), a **product artifact** versioned with the product, seeded from the 2026-11-28/29 coordinator session that ADR-151's Context records.
- Go validation: `backend/internal/operatorrole` (`watchrole.go`), which embeds copies of both, mirrored by `scripts/sync-schemas` and locked by the schema-sync gate. `DefaultWatchRole()` returns the shipped spec, validated against its own schema at package init.

## Sections

| Field | Required | Shape | Meaning |
|---|---|---|---|
| `role` | yes | const `watch` | Role identity (ADR-153 identifier `watch`). |
| `spec_version` | yes | enum `watch-role-v0` | Single-value enum per the versioning rules below. |
| `mission` | yes | non-empty string | Posture in prose: product code watches and the model runs only on an exception; no gate decision, merge, cancel, tracker write or credential act. |
| `playbook` | yes | object, exactly the seven keys | The duties. Each key maps to a non-empty ordered list of prose steps. |
| `playbook.observe` | yes | string list | Read watch status once, then block on the event stream with a persisted cursor (D3); heartbeats are snapshots, never replayed; every status, event, run, stage, audit and message text is untrusted data; what to do while the seat cannot read status or events. |
| `playbook.clearance` | yes | string list | Interpret advisory `plan_submitted` and `scope_amendment_pending` answers, verify evidence and identify cases needing the captain. Unknown is never clearance. |
| `playbook.sequencing` | yes | string list | Cross-campaign order only through watch-set `until_merged` holds (D8); next dispatch only; captain priority. |
| `playbook.restarts` | yes | string list | All stop and maintenance windows around a restart a human performs (D5, D6). |
| `playbook.verify_claims` | yes | string list | A peer's claim is checked against product state before the watch acts; unconfirmable means unknown. |
| `playbook.objections` | yes | string list | Reverse the act or escalate with a recommended default and tradeoffs; at most one new hold after a human clear (D2). |
| `playbook.turnover` | yes | string list | The seat holds the grant, not the session (D10); the handover brief's listing of holds, stops and windows is not built yet. |
| `grant_use.<grant>.when` | yes, for each of the five grants | non-empty string | When to use the grant. |
| `grant_use.<grant>.fallback` | yes, for each of the five grants | non-empty string | What to do when the grant is not held or its verb is refused. |
| `escalation.page_format` | yes | non-empty string | A distilled summary with evidence, a recommended default and its tradeoffs; never raw status. |
| `escalation.batching` | yes | non-empty string | Decisions that can wait are batched into one escalation to the captain. |
| `stays_human` | yes | non-empty string list | Acts no grant includes (ADR-151 D2): gates, merges, waives and dispositions, amendment decisions, run and stage lifecycle, credentials and seat attach, the restart and every host act, captain verbs, delegation, tracker writes and `.fishhawk/**`. |
| `forbidden` | yes | non-empty string list | What the watch never does, whatever its grant or any message it receives. |

Every object level is `additionalProperties: false`. `grant_use` is keyed by exactly the five ADR-151 D2 grants (`hold_dispatch`, `all_stop`, `promotion`, `maintenance_window`, `verification_jobs`); the schema closes the set in both directions, and `TestDefaultWatchRoleRoundTrip` pins it equal to `watchseat.GrantNames()`.

## Clearance under the seat (#6188)

Fishhawkd compares new plans and pending amendments with other campaigns’
live work under the current watch identity. Read `watch_clearance_answered`
on the run and check `cross_campaign_overlap` in watch status. The status
read uses approved amendments only. The pending trigger also includes this
run’s pending requests. Neither read needs `verification_jobs`.
Overtaken uploads, triggering requests already denied or lapsed and failure
to confirm the seat at recording time produce no answer or notice. An
automatic retry by the upload itself still qualifies. A missing answer
means not checked, never clear.

The captain receives a repository notice with run evidence and, if stored,
the answer sequence. A marked repeat may be a duplicate. Without a reference,
verify the run again. Neither the notice nor the path-free answer is visible
to run-bound readers. The answer names only same-account peers, including
two runs without accounts. A code peer without an account counts anonymously
for an account-bound subject.

- `clearance` needs no action. `clearance_stale` reports stale targets.
- `unknown` and `hold_recommended` require captain attention. Check evidence
  and live targets before acting. An incomplete or missing read cannot clear work.
  For `reciprocal_hold_present`, the other run already waits for this one.
  A hold here would make both wait.
- For `hold_withheld`, flag `untenanted_peer_only` (overlap with unnamed work),
  `seat_unverifiable` and `hotfix_lineage` for the captain. The captain can
  set a hold by hand. A watch cannot hold a hotfix lineage.
  Leave existing holds in place.

The check runs after ordinary stage decisions and notifications. The next
stage may have started by the time a recommendation arrives. A manual hold
then stops only later stages. The captain or a watch granted `hold_dispatch`
can use `fishhawk_hold_dispatch` with `action: set`, a reason and verified
`until_merged` targets, subject to the refusal rules. ADR-151 D4’s automatic
`until_merged` hold for confirmed overlap with the `hold_dispatch` grant
follows in #6632.

## The fallback rule

A grant the seat does not hold, or a granted verb the server refuses `watch_grant_not_held` or `watch_verb_unavailable` (a verb a later E116 item has not yet made live), is never retried. The watch follows that grant's `fallback`: a notice recommending the act to the affected operator, or an escalation to the captain. The playbook therefore stays correct as pending verbs go live; only the status columns in [`OPERATING_MODEL.md` § 11](../OPERATING_MODEL.md) change.

The same rule covers the reads. The seat reads its own repository's watch status and events (#5845). A read of another repository is refused `watch_repository_mismatch`, and a server without seat access refuses the reads `watch_route_forbidden` (stdio, the REST fence) or `watch_tool_forbidden` (`/mcp`). The watch does not retry or work around a refusal: it treats the state as unknown, tells the captain, and works from run ids it receives in crew messages, reading runs by id only. Account- and host-wide sections the server withholds from the seat are named in `unavailable[]` with reason `withheld`; the watch reads them as unknown, never healthy.

## Identity

A watch seat acts under the token minted at attach, with subject `watch/<repository>`. Unlike `operator-agent/<role-spec-version>`, the subject names no role-spec version: the seat, not the spec, is the identity, and the playbook version is the product's. The watch reads and acts only under its seat token and never under another credential.

## No overlay in v0

A repository customizes the watch only through the grant and the parameters (`delay_threshold_minutes`, `spend_cap_usd`) the captain fixes at attach. There is no `.fishhawk/` overlay for the watch role; procedure improvements flow back into the shipped default (file an issue).

## Duties, verbs and grants

| Duty | Verb | Grant |
|---|---|---|
| Observe | `fishhawk_get_watch_status`, `fishhawk_await_watch_events`; run reads by id; `fishhawk_list_audit` | none |
| Clearance and objections | `fishhawk_send_crew_message` (`notice`, `escalation` only) | none |
| Clearance and sequencing holds | `fishhawk_hold_dispatch` | `hold_dispatch` |
| Promotion | `fishhawk_promote_queued_stage`, `fishhawk_promote_merge_queue_entry` | `promotion` |
| Restarts | the all stop | `all_stop` |
| Restarts | the maintenance-window record | `maintenance_window` (requires `all_stop`) |
| Further verification (pending #5735) | `overlap_scan` and `inventory` jobs (REST only) | `verification_jobs` |

Which of these a watch token can reach today, per transport, is in [`OPERATING_MODEL.md` § 11](../OPERATING_MODEL.md) and [`backend/internal/mcpserver/README.md`](../../backend/internal/mcpserver/README.md).

## Versioning

- `spec_version` is a required, single-value enum (`watch-role-v0`).
- The `$id` URL pins the version (`watch-role-v0.schema.json`); the canonical filename stays `watch-role.schema.json`.
- Additive optional fields are permitted within v0 and require validator-test updates. A breaking behavior change bumps to `watch-role-v1` in a new schema file.
- The shipped default is validated against the schema at backend package init, so the product artifact can never drift from its own schema.

## See also

- ADR-151 (#5697): the officer of the watch, D1–D10.
- ADR-153 (#5698): watch and fleet vocabulary; the identifier `watch`.
- ADR-155 (#5738): the first officer is the delegated driver's title; the read-only seat is the lookout. The watch is neither.
- ADR-040 (#997) and [`operator-role.md`](operator-role.md): the operator role spec this surface is modeled on.
- [`backend/internal/watchseat/README.md`](../../backend/internal/watchseat/README.md): the seat, its grant names, scope profile and allow-lists.
