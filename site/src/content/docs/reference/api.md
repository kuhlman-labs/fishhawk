---
title: API
description: The v0 REST API, generated per-operation from the OpenAPI document.
---

`fishhawkd` serves a versioned REST API under `/v0`. Runs, stages, plans,
approvals, scope amendments, and the audit log are all reachable through it —
the CLI, the Web UI, and the MCP server are three clients of this one surface.

The source of truth is
[`docs/api/v0.openapi.yaml`](https://github.com/kuhlman-labs/fishhawk/blob/main/docs/api/v0.openapi.yaml);
the human companion is
[`docs/api/v0.md`](https://github.com/kuhlman-labs/fishhawk/blob/main/docs/api/v0.md).

`GET /healthz` and `GET /readyz` need no credential. `/healthz` is liveness:
it reports the build's commit and its embedded schema hashes and never touches
the database. `/readyz` is readiness: it pings the database and answers 503
when the database is unreachable or not configured. Other operations have their
own authentication requirements. The runner signs the exact `mcp-token`
request body with the run key. Only a fresh bearer bound to the current
implement attempt can report a [plan defect](https://github.com/kuhlman-labs/fishhawk/blob/main/docs/api/v0.md#implement-plan-defects).
One committed report fills the stage's only slot across retries, even if
the response is lost.

A daemon with a dev-only surface mounted (`--dev-fixtures` /
`--dev-stub-forge`, the shape `scripts/dev preview` runs) advertises
`dev_mode: true` on `/healthz`; such a daemon
refuses the host-dispatch spawn marker for every caller (403
`host_dispatch_refused_dev_mode`, before the credential check) and stamps
`forge_writes: deny` on every prompt response, so no runner it could dispatch
pushes a branch or opens a pull request on the real forge.

Two runner-facing report bodies share one endpoint each and are discriminated
by an `outcome` field the table below does not spell out: the pull-request
report (`POST /v0/runs/{run_id}/pull-request`) accepts the implement stage's
success, failure, child-push, fix-up, park and conflict-resolution shapes, the
verify-only merge-candidate result (`merge_candidate_verified`), plus the
acceptance runner's scenario-corpus reports (`acceptance_scenarios_pushed`,
`acceptance_scenario_retirement_dropped`, `acceptance_scenarios_not_pushed`),
and the acceptance verdict (`POST
/v0/runs/{run_id}/acceptance`) may carry a runner-injected `replay` object
alongside the agent's rows. The shape of each is in the companion
[`docs/api/v0.md`](https://github.com/kuhlman-labs/fishhawk/blob/main/docs/api/v0.md).

The merge verb (`POST /v0/runs/{run_id}/merge`) verifies the merge candidate,
not the branch (ADR-090). On a GitHub run it refuses a pull request whose head
does not contain the current base tip (409 `merge_base_behind`) and, when the
workflow declares a verify command, a head Fishhawk wrote (a base advance, a
conflict-resolution push, a fan-in integration), or an operator-vouched commit
that brings in new base commits, that has no passing verify for exactly that
commit (409 `merge_candidate_unverified` or
`merge_candidate_verify_failed`). A forge or audit read error there fails
closed (502 `merge_candidate_check_failed`). Each refusal names the verb that
clears it; the error-code table in the companion document has the details.

On GitHub, a merge pinned to the verified head is one synchronous merge at
that head and never queues an auto-merge, so a later push cannot land a head
nobody approved. A call made before GitHub reports the pull request
merge-ready merges nothing and answers 409 `merge_checks_pending` with reason
`not_merge_ready`, naming the state and whether waiting can clear it.

Before that check, the merge verb refuses while another run in the same
repository has a conflict-resolution pass live whose planned files include a
path this pull request changes (409 `overlapping_implement_in_flight`): merging
would move the base under that pass and leave its resolution stale. A pass is
live while its implement stage is dispatched or running and its trigger is not
yet consumed; if that state cannot be determined, the stage counts as live. An
ordinary implement, a fix-up and a verify-only merge-candidate pass do not
block, and neither does the run's own decomposition lineage. An overlap made
only of documentation (paths under `docs/` or ending in `.md`) does not block
either: the other run meets it as a rebase conflict instead. One shared code
path still blocks, and the refusal then lists every shared path. When a live
conflict-resolution pass exists elsewhere and the overlap cannot be decided (a
truncated forge compare, a run whose scope does not resolve, a GitLab run whose
changed paths cannot be read), the verb refuses 409 `overlap_undetermined`; a
read failure is 502 `overlap_check_failed`.
To a caller holding `read:audit`, the refusal names the blocking run and
stage; otherwise it gives counts. To merge anyway, send
`allow_overlap: true` with an `overlap_reason`: the override is recorded on the
audit chain as `merge_overlap_overridden` before any merge verdict, and a
failed record refuses the merge (503 `overlap_override_unrecorded`).

The merge verb also refuses 409 `blocking_concern_open` while a high-severity
concern, or a concern raised by the first officer, is open on the run. For a
decomposed run it first copies any such concern still open on a finished slice
onto the run, so a late slice review is not missed. The refusal names the
concerns; waive one with a reason, defer it, or route a fix-up, then merge
again. Nothing new is recorded by the refused call, and a merge an earlier call
already queued is not withdrawn. The delegated merge holds on the same
concerns. A merge made directly on the forge is not held.

Verify-only passes for a base advance or a conflict resolution are serialized
per repository base ref (ADR-092): one pass is live per base, and every other
waits in a held queue without a runner slot until the line frees. While a
run's pass is held, the merge verb answers 409 `merge_candidate_held` before
the behind check, naming the run's place in the queue and the run holding the
line; admission is automatic, so the next step is a status read.
`GET /v0/runs/{run_id}` and the gate view carry the run's queue entry as
`merge_candidate_queue` (state, position, the live run and the anchored head).

A pull request that is level with its base still does not merge inline while
another run owns that base: a live or held merge-queue entry, an unresolved
landing reservation, or another run's merge that has not yet been observed
merged or closed (ADR-152). A run's own queue entry counts only when it
carries no merge intent (ADR-152 Amendment A2). The merge
verb then queues the run at the tail with merge intent and answers 202 with
`base_owned: true`, recording no merge verdict and calling the forge for
nothing. A run that cannot join the line answers 409 `merge_queue_owns_base`
with nothing recorded, and so does a run whose base Fishhawk could not
resolve. If another run takes the base between the ownership read and the
merge claim, the 409 carries `backstop: true`; nothing is written to the
forge, and calling the merge verb again queues the run, unless Fishhawk could
not resolve the run's base: then a retry is refused the same way until no
base of the repository is owned. A run whose own earlier merge has an
uncertain outcome on another base answers 409 `merge_occupancy_uncertain`
until its pull request is observed merged or closed. A failed ownership
read refuses with 503 `merge_queue_unreadable`. Without `read:audit`, these
answers give counts in place of the other runs' ids. The delegated merge and
the `auto_merge` stage do not take this check yet.

A merge outside Fishhawk is not blocked, but it is recorded (ADR-152 D4).
When a GitHub push advances a base that the queue owns, or a base with an
operator merge window in effect, and the advance is not a queue landing,
Fishhawk records it once per base and tip. The record names the pull request
(or the pushed commit), the actor the forge reports and an attribution:
`fishhawk` when a Fishhawk dispatch or settlement exists for the pull request,
`external` when the forge names another actor, and `unknown` when the
evidence is missing or unreadable, never `external`. A window's own pull
request also carries the window id. `GET /v0/repos/{owner}/{name}/merge-queue`
shows each base's newest ten records as `external_advances`, and its
`occupancies`: each Fishhawk merge that still owns the base, with its run,
pull request and age, and an operator merge window in effect.

A decomposed parent's consolidated pull request can also fall behind while it
waits for review: once its base branch moves past the head, the merge verb
would refuse `merge_base_behind`. `GET /v0/runs/{run_id}` and the gate view
report this ahead of time as `merge_candidate_staleness`: `fresh`, `stale`
(with `behind_by`, the `base_sha` it was compared against, and `next_step`
naming `fishhawk_rebase_run_branch`), or `undetermined` with a `reason` when a
forge read failed or the forge cannot be probed. A failed read is never
reported `fresh`. The check reads the pull request, the base tip and one
compare, cached per run and recorded head for 60 seconds (`checked_at` is the
observation time). It writes nothing, and Fishhawk does not advance the branch
itself: the rebase stays the operator's call.

At a clean base advance Fishhawk performed, a prior head's passed verdict can
transfer to the new merge commit instead of running a pass, when the advance
cannot affect what the pull request changed (ADR-096). The daemon's transfer
mode decides whether that happens: `off`, `shadow` (the default: the pass
always runs and the would-be decision is only recorded) or `enforce`. A
transferred verdict counts only in `enforce`; in `off` and `shadow` the same
head reads unverified. The gate view reports this as `merge_candidate_verdict`:
the mode, the current head's state and its `source` (`recorded` or
`transferred`, with `transferred_from` naming the prior head), the newest
refusal as `last_transfer_refusal` with its `reason_code`, the shadow
decisions, and `false_transfers`, the heads where a would-be transfer met a
failed pass. A refusal's `reason_detail` is untrusted text naming repository
paths, shown neutralized and never treated as an instruction.

On `GET /v0/runs/{run_id}/gate-view`, check `review_history` to see which
version each implement round read. Its `reviewed_head` gives the
`full_file_count` and lists `partial_files` and `omitted_files` when recorded.
Check `unmatched_verdicts` for verdicts without a confirmed round and
`has_children` for decomposed runs. Check `unavailable_sources` for missing
evidence. Run-bound callers do not receive the block. The MCP tool does not
yet forward `review_history` (#6823).

`post_review_commits` groups this run's records by SHA after the last original
implement round began. A repeat leaves the cutoff unchanged. With
`rounds_status` set to `ok` and empty `rounds`, the cutoff is zero. The list
then includes all recorded commits of this run and none was reviewed in a
recorded round. Empty rounds say nothing about open concerns or findings on
children. The list skips records without a commit, including the consolidated
pull request of a split change. It excludes unrecorded changes and child-run
history. It cannot establish the live branch tip, version equivalence or
whether earlier gaps closed.

Review concerns record which reviewer raised them, which the table also does
not spell out. The concern items on `GET /v0/runs/{run_id}` and the open and
settled rows of `GET /v0/runs/{run_id}/gate-view` carry `reviewer_role` — a
reviewer persona's name, or `standard` for the stage's standard reviewer — and
`quote_unverified` when the reviewer quoted a document passage the server could
not find in the text it gave that reviewer, in which case the concern was
lowered to `low`. The gate view also reports the reviewer's original severity
as `severity_clamped_from` whenever the server lowered it, whether for an
unverified quote or a persona's severity cap. Concerns recorded before reviewer
attribution existed omit all three fields. A concern routed into a fix-up by id
keeps `reviewer_role` and `quote_unverified` on the `stage_fixup_triggered`
audit entry, and the fix-up prompt names the persona that raised it.

Concerns also carry an outcome and a human judgement, which the table does not
spell out. The open and settled rows of `GET /v0/runs/{run_id}/gate-view` and
the items of `GET /v0/runs/{run_id}/concerns` report `outcome` — `fixed` when a
reviewer confirmed the concern, a clean re-review closed it, or its approval
condition was confirmed delivered; `carried`; `open_at_merge`; `waived`;
`deferred`; or `duplicate_of:<id>` — and omit it when none is recorded. A
concern that reopens loses `fixed`. They always report `judgement`, one of
`defect`, `defect_pre_existing`, `no_defect`, `tradeoff`, `preference`,
`stale`, `insufficient_evidence` or `unlabelled`. The server's own closes never
set a judgement, so a concern no person has judged reads `unlabelled`, and a
judgement a person recorded earlier survives them. A duplicate reports the
judgement of the concern at the end of its `duplicate_of` chain within the same
run, naming it in `judgement_inherited_from`; a chain that leaves the run,
points nowhere or loops reads `unlabelled`. Neither field is shown to a
reviewer.

A run's `trigger_source` can also be `scheduled`, which the table does not
spell out either. Only the scheduler inside `fishhawkd` (off unless the daemon
runs with `--enable-scheduler`) creates such a run, for a workflow that
declares a `schedule`. `POST /v0/runs` refuses `scheduled` with 400
`trigger_source_reserved`. `GET /v0/schedules?repo=owner/name` reports, for
each scheduled workflow, its cron, the current due window, the next due time
and the last outcome. When the scheduler is off it answers `enabled: false`
rather than an error.

`POST /v0/runs` refuses a new backlog-grooming run with 409
`grooming_run_parked` while an earlier run of the same repo and workflow is
still open with a stage awaiting approval at its groom or confirm gate. The
refusal names the parked run in `details.parked_run_id`. To clear it, decide
the groom gate, approve the confirm gate with `fishhawk approve-review-gate`,
or cancel the parked run, then start the groom again. A scheduled grooming
window refused this way shows as a refused outcome on `GET /v0/schedules`. The
check is not atomic, so two simultaneous starts can both pass it.

A run's `trigger_source` can also be `alert`. Only the alert ingress
(`POST /v0/triggers/alert`) creates such a run, and only for an alert source
configured with `auto_start: true`; the setting defaults to `false`. The
ingress authenticates each source by an HMAC signature over the timestamp and
body, not by a bearer token. It files one incident issue per alert
fingerprint and comments on that issue for each repeat. An `alert` run is
always anchored on the issue the ingress filed, and `applies_to` routes it as
the `diff` trigger form. `POST /v0/runs` refuses `alert` with 400
`trigger_source_reserved`.

The stage prompt responses (`GET /v0/stages/{stage_id}/prompt` and its
`prompt-render` twin) carry a `gate_container` object when the run's
workflow-v2 spec declares one, which the table does not spell out either. It
holds exactly one source, `image` or `dockerfile` plus `context`, and a
`source` of `stage` or `workflow` naming the level that declared it. The
server picks the stage's own block over the workflow's and resolves the stage
by its position among stages of the same type, so two implement stages can
run their gates in different images. The runner applies its image policy,
pull and build to that declaration. The object is absent when nothing is
declared.

The same two responses carry a `slice_gate` object on the implement stage of
a decomposition child, unless the stage is a fix-up or a merge-candidate
verify pass. It is the run's declared `verdict_transfer` block, reduced to
two lists. `full_gate_paths` holds the workflow spec path, `global_surface`,
`doc_check_inputs` and `opaque_paths`; a change matching one of them makes
the child run the full verify gate. `inert_paths` holds the declared inert
patterns. When the block is missing, malformed, has no `global_surface`
entry or the spec does not parse, the object instead holds only
`unavailable_reason` (`surface_undeclared`, `invalid_surface:<entry>`,
`surface_incomplete` or `surface_unreadable`). The runner uses the lists to
verify a child slice over the packages its change can reach; the parent's
merge-candidate pass still verifies everything. Without the object the
runner runs the full gate.

On an acceptance stage whose workflow declares its own provisioner command
(`target.provision`), the same two responses carry an `acceptance_provision`
object: `argv`, the optional `teardown_argv`, `timeout_secs` and
`ready_timeout_secs`, and the run's `repo`. The server serves it only when
the run's repository is listed in fishhawkd's
`--acceptance-spec-provisioner-repos`
(`FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`), compared without regard to
case. Unset lists no repository, and there is no wildcard. The signed
`GET /v0/stages/{stage_id}/prompt` refuses such a stage before it builds a
prompt and fails the stage. A runner that does not advertise
`spec-provisioner` gets 409 `spec_provisioner_capability_missing`; rebuild
the runner, or turn on `FISHHAWK_RUNNER_SPEC_PROVISIONERS`. A runner fetching
for an unlisted repository gets 409 `acceptance_provisioner_not_enabled`; add
the repository and restart fishhawkd. Either way, retry the stage. The
capability check comes first. `prompt-render` is never refused: there, a
missing object means the repository is not listed. The stage reads
(`GET /v0/stages/{stage_id}` and `GET /v0/runs/{run_id}/stages`) report the
same answer ahead of dispatch as `acceptance_provision_entitlement`,
`enabled` or `not_enabled`. It is absent on every other stage.

The host-dispatch spawn marker
(`POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch`) also holds a stage
that sits behind a deploy, which the table does not spell out. A `pending`
or `awaiting_host_dispatch` stage sequenced after a `deploy` stage that has
not succeeded (still awaiting approval, in flight, failed or cancelled) is
refused with 409 `dispatch_not_admissible`, `details.reason`
`deploy_not_succeeded` and the deploy stage's id and state, and the stage
keeps its state. It is the same
rule the server applies when it advances a run on its own: a post-deploy
acceptance stage runs only once every earlier deploy stage succeeded.

The marker likewise refuses a `pending` or `awaiting_host_dispatch` stage
sequenced after a stage that failed: 409 `dispatch_not_admissible` with
`details.reason` `earlier_stage_failed` and the failed stage's id, type and
failure category, and the stage keeps its state. A category-C
(infrastructure) failure of an acceptance stage, or of an implement stage on
its first execution, leaves the run `running` so the failed stage can be
retried; retry or cancel the failed stage before dispatching anything after
it. A failed deploy stage ahead answers `deploy_not_succeeded` instead.

A `plan` stage holds the stages after it as well. While it has not succeeded,
its approval included, the marker refuses them with 409
`dispatch_not_admissible`, `details.reason` `plan_not_succeeded` and the plan
stage's id and state. Finish the plan stage and its approval first.

An unfinished `implement` stage holds the stages after it in the same way, with
`details.reason` `implement_not_finished` and that stage's id and state. The held
stage keeps its state and is dispatched as usual once the implement stage has finished.

The same marker can also hold new dispatches while the host is short of
memory, which the table does not spell out either. The hold is off by
default and interim (the planned adaptive concurrency controller replaces
it): `fishhawkd serve --enable-ops-monitor --ops-monitor-dispatch-hold` on a
local deployment turns it on. The hold is keyed to the host whose memory was
measured: `--ops-monitor-host-label`, or the server's own host label when the
flag is unset. While the ops monitor reads critical memory pressure, a
`pending` or `awaiting_host_dispatch` stage is refused if the marker's `host`
is that label or is absent. A marker for another host is admitted, and if no
measured label can be resolved every marker is refused. The refusal is 409
`host_memory_pressure` with `details.reason`, `details.retry`, `details.host`
and `details.request_host`, and the stage keeps its state. A stage that is already `dispatched` keeps its idempotent
200, and nothing in flight is stopped. Re-dispatch once the condition
clears.

The marker also admits each stage into its concurrency groups, and the table
does not spell out the host's share of that either. Every host-dispatched
stage holds one slot of the host capacity group `host:<host>:capacity`. That
covers a plan, an implement, an acceptance, a merge-candidate verify pass, an
agent review and any other agent-run stage. An implement also holds
`local-implement:<host>`, and a verify pass `local-verify:<host>`. The
server sets the capacity limit, not the request. It uses a valid
`host_capacity` from the host dispatcher's fresh heartbeat for the run's
account and the marker's `host`, else fishhawkd's `--default-host-capacity`
(`FISHHAWKD_DEFAULT_HOST_CAPACITY`), else 3. A dispatcher can also declare
`host_implement_limit`, which caps `local-implement:<host>` at the lower of
the workflow's value and the declared one; with no fresh declaration,
fishhawkd's `--default-host-implement-limit` (`FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT`)
is the host value instead. Neither raises the workflow's value. The optional body field `capacity`
(1 to 64, which the MCP server sends from `FISHHAWK_HOST_CAPACITY`) is still
checked, but it does not size admission. When it differs from the governing
value, the 200 carries `capacity_warning` and the queued 409 carries
`details.capacity_warning`, each naming `request_capacity`,
`governing_capacity` and `source` (`declaration`, `fishhawkd_default` or
`default`). An earlier queued stage
reserves a capacity slot only while every other group of its set would
admit it now (ADR-094 A4); a stage queued only on another group reserves
nothing. Later stages queue only when holders plus those reservations reach
the limit. At capacity 3 with implement limit 2, two running implements and
any number of queued implements leave one capacity slot for a plan,
acceptance or verify pass. A
queued stage gets 409 `concurrency_slot_queued` and keeps its state. A
`capacity` outside 1 to 64, or one that is not an integer, gets 400
`validation_failed` with `details.field` `capacity`. A workflow stage's
`concurrency` declaration adds groups to these defaults and never removes
them, and it cannot declare `{group: capacity, scope: host}`. Upgrade
fishhawkd before setting `FISHHAWK_HOST_CAPACITY`: an older daemon refuses
the field with 400.

## Run lineage visibility

A run's `parent_run_id` and `decomposed_from` are returned only when you
could read the linked run directly. Otherwise the id is left out and
`parent_run_id_redacted` or `decomposed_from_redacted` is `true`; treat
either flag as a present link. With a hidden decomposition parent,
`slice_depends_on`, `lineage_complete` and a `dispatch_budget`
`override_run_id` naming that parent are also withheld. The list returns
the same rows as before and projects each row's links.

`GET /v0/runs/{run_id}/audit` (without `chain=true`) and `GET /v0/audit`
apply the same rule inside audit payloads when they are read. A hidden id
under a lineage key becomes the `<key>_redacted: true` marker (for
example `parent_run_id_redacted`), and an id inside other text that is not
a run the caller can read becomes `[redacted run]`. Hidden ids are
redacted per entry, whatever the page or filter. A visible run id found in
text is kept only while the response's bounded lookup budget lasts; after
that it also reads `[redacted run]`. If the entry's run or
its ancestry cannot be read, or the payload cannot be decoded, the payload
is replaced by
`{"redacted": true, "reason": "lineage_unverifiable"}`. A projected
payload no longer matches its `entry_hash`: verify hashes with
`chain=true` or the JSON `GET /v0/audit/export`. The CSV export truncates
payloads and is not hash-complete.

## Generated operation reference

<!-- BEGIN GENERATED api -->

_Generated from the canonical sources by `scripts/gen-site-reference`; do not edit between the markers. Description-only edits to a source are not diffed — the delta tables below compare shape (type, requiredness, enum members, default)._

> **See also:** [Driving a run](/fishhawk/operating/driving-a-run/) — the operator loop these reference surfaces serve. This page is the field reference, not a restatement of that guide.

## Operations

The v0 REST API exposes **214 operations** across the paths below, generated from [`docs/api/v0.openapi.yaml`](https://github.com/kuhlman-labs/fishhawk/blob/main/docs/api/v0.openapi.yaml). That document is the source of truth; this table is its published rendering.

| Method | Path | Summary |
|---|---|---|
| `POST` | `/mcp` | MCP streamable-HTTP endpoint (client-to-server messages) |
| `GET` | `/mcp` | MCP standalone event stream (not offered) |
| `DELETE` | `/mcp` | MCP session termination (not offered) |
| `GET` | `/.well-known/oauth-authorization-server` | OAuth 2.1 authorization-server metadata (RFC 8414) |
| `GET` | `/.well-known/oauth-protected-resource` | RFC 9728 protected-resource metadata (bare well-known path) |
| `GET` | `/.well-known/oauth-protected-resource/{resource_path}` | RFC 9728 protected-resource metadata (RFC 9728 §3.1 path-suffixed) |
| `GET` | `/v0/oauth/authorize` | OAuth 2.1 authorization endpoint (consent) |
| `POST` | `/v0/oauth/authorize` | OAuth 2.1 authorization endpoint (consent decision) |
| `POST` | `/v0/oauth/token` | OAuth 2.1 token endpoint |
| `GET` | `/healthz` | Liveness probe |
| `GET` | `/readyz` | Readiness probe |
| `GET` | `/v0/auth/github/login` | Begin GitHub OAuth sign-in |
| `GET` | `/v0/auth/github/callback` | GitHub OAuth callback |
| `GET` | `/v0/auth/gitlab/login` | Begin GitLab OAuth sign-in |
| `GET` | `/v0/auth/gitlab/callback` | GitLab OAuth callback |
| `GET` | `/access-denied` | Membership-gate denial page |
| `GET` | `/v0/auth/github/manifest-flow-start` | Begin GitHub App manifest registration |
| `GET` | `/v0/auth/github/manifest-callback` | Receive GitHub App manifest-flow callback |
| `GET` | `/v0/auth/me` | Current user |
| `POST` | `/v0/auth/logout` | Sign out |
| `GET` | `/v0/onboarding/readiness` | First-run readiness for a repository |
| `GET` | `/v0/onboarding/start` | Cell entry point for a directory-routed caller |
| `GET` | `/v0/tokens` | List API tokens for the current user |
| `POST` | `/v0/tokens` | Mint a scoped child token excluding adr:ratify |
| `GET` | `/v0/tokens/login` | OAuth token-login discovery |
| `POST` | `/v0/tokens/login` | Use device login to mint an ordinary token or a separate forge-bound adr:ratify token |
| `DELETE` | `/v0/tokens/{token_id}` | Revoke an API token |
| `GET` | `/v0/runs` | List workflow runs |
| `POST` | `/v0/runs` | Create a workflow run |
| `GET` | `/v0/runs/{run_id}` | Get a run and its unsettled implement fix-ups |
| `POST` | `/v0/runs/{run_id}/cancel` | Cancel a run |
| `POST` | `/v0/runs/{run_id}/consolidate` | Run the decomposed-parent fan-in (E24.2) on demand |
| `POST` | `/v0/runs/{run_id}/integrate-wave` | Non-settling per-wave fan-in of a decomposed parent (E24.X / |
| `POST` | `/v0/runs/{run_id}/recover` | Recover a category-B-failed run against its approved plan |
| `POST` | `/v0/runs/{run_id}/redrive` | Re-drive a failed decomposition child run |
| `POST` | `/v0/runs/{run_id}/revive` | Revive a terminal-failed run (one-verb batch re-park) |
| `POST` | `/v0/runs/{run_id}/reset-branch` | Force-reset a run branch off a foreign on-top commit |
| `POST` | `/v0/runs/{run_id}/rebase-branch` | Advance the run branch onto its base and report fix-ups observed before rebase |
| `POST` | `/v0/runs/{run_id}/vouch-commit` | Vouch a foreign commit as run-authored lineage |
| `POST` | `/v0/runs/{run_id}/publish-pull-request` | Publish a person's own branch as the app's pull request |
| `POST` | `/v0/runs/{run_id}/retrigger-ci` | Re-run a run PR's failed CI at the current head |
| `POST` | `/v0/runs/{run_id}/merge` | Record a merge verdict and dispatch the forge merge, with fix-up guidance before PR approval |
| `POST` | `/v0/runs/{run_id}/grooming-dispositions` | Record per-entry grooming dispositions (operator-only) |
| `GET` | `/v0/runs/{run_id}/grooming-dispositions` | Read back the recorded grooming dispositions for a run |
| `POST` | `/v0/runs/{run_id}/upkeep-dispositions` | Record per-finding upkeep dispositions (captain-only) |
| `GET` | `/v0/runs/{run_id}/upkeep-dispositions` | Read back the recorded upkeep dispositions for a run |
| `POST` | `/v0/runs/{run_id}/comms-dispositions` | Record per-draft comms dispositions (captain-only) |
| `GET` | `/v0/runs/{run_id}/comms-dispositions` | Read the comms dispositions view for a run |
| `POST` | `/v0/runs/{run_id}/acceptance-arbitration` | Record the operator arbitration that discharges a paged acceptance triage |
| `POST` | `/v0/runs/{run_id}/auto-drive` | Drive the run's parked gate under ADR-040 delegation |
| `POST` | `/v0/runs/{run_id}/auto-drive/acts` | Record a driver stage dispatch (record-before-dispatch) |
| `GET` | `/v0/runs/{run_id}/stages` | List stages for a run |
| `GET` | `/v0/runs/{run_id}/stages/{stage_id}` | Read one stage by its (run, stage) handle, with optional terminal-wait long-poll |
| `POST` | `/v0/runs/{run_id}/reviews/reconcile` | Terminate a review round orphaned by a fishhawkd restart |
| `POST` | `/v0/runs/{run_id}/reviews/rerun` | Re-run a verdict-less implement-review round, or start a decomposed parent's first one |
| `POST` | `/v0/runs/{run_id}/stages/{stage_id}/reap-failure` | Report a runner failure so a stranded 'dispatched' or 'running' stage fails |
| `POST` | `/v0/runs/{run_id}/stages/{stage_id}/host-dispatch` | Admit a local launch only when the marker returns transitioned=true |
| `POST` | `/v0/runs/{run_id}/stages/{stage_id}/progress` | Record a stage's mid-execution progress heartbeat |
| `GET` | `/v0/runs/{run_id}/audit` | List audit entries for a run |
| `GET` | `/v0/runs/{run_id}/gate-view` | Read review rounds, file coverage, recorded commits, run-wide fix-ups and merge readiness |
| `GET` | `/v0/runs/{run_id}/scope-overlap` | Live cross-run scope overlap for a run |
| `GET` | `/v0/runs/{run_id}/campaign-pending-amendments` | Pending scope amendments on every run of this run's campaign |
| `GET` | `/v0/runs/{run_id}/budget` | Current periodic-budget status for a run's workflow |
| `GET` | `/v0/runs/{run_id}/cache-efficiency` | Per-run prompt-cache efficiency metric |
| `POST` | `/v0/runs/{run_id}/external-usage` | Attribute one external model turn to a PR adoption run |
| `GET` | `/v0/runs/{run_id}/cost` | Per-run estimated cost with per-stage and per-merged-PR rollup |
| `GET` | `/v0/runs/{run_id}/latency` | Per-run gate-latency (wait-on-human) rollup |
| `GET` | `/v0/runs/{run_id}/diagnostics` | Product-facts-only diagnostic bundle for a run |
| `POST` | `/v0/runs/{run_id}/product-reports` | File a deduped, audited upstream product report for a run |
| `GET` | `/v0/runs/{run_id}/status-comment` | Get rendered sticky-comment body and stored GitHub comment ID |
| `POST` | `/v0/runs/{run_id}/status-comment` | Record the GitHub comment ID after posting the sticky comment |
| `GET` | `/v0/audit` | Search the cross-chain audit log (watch all-stop page history requires read:audit and excludes run-bound callers and watch seats) |
| `GET` | `/v0/attention` | List parked decisions, captain requests and crew escalations |
| `GET` | `/v0/work` | Work in progress and recently shipped |
| `GET` | `/v0/restart-blockers` | Work a daemon restart would orphan right now |
| `GET` | `/v0/digest` | "Since you last looked" digest for one repository |
| `POST` | `/v0/digest/mark-read` | Advance the caller's digest read watermark |
| `POST` | `/v0/host-dispatchers/heartbeat` | Record a host dispatcher's per-tick heartbeat |
| `GET` | `/v0/host-dispatchers/{host}/capacity` | Host group limits and implement ceiling for the caller's account |
| `GET` | `/v0/handover-brief` | Handover brief for one repository |
| `GET` | `/v0/schedules` | Scheduled workflows and their due windows for one repository |
| `POST` | `/v0/triggers/alert` | HMAC-authenticated alert ingress — file (or comment on) an incident issue |
| `GET` | `/v0/captain` | Get the current captain and recent seat history for a repository |
| `POST` | `/v0/captain/offer` | Offer the captain seat to a named successor |
| `POST` | `/v0/captain/withdraw` | Withdraw a pending handover offer |
| `POST` | `/v0/captain/accept` | Accept a pending handover offer |
| `POST` | `/v0/captain/relinquish` | Relinquish the captain seat |
| `POST` | `/v0/captain/claim` | Claim a vacant captain seat |
| `POST` | `/v0/captain-requests` | Raise a captain request |
| `GET` | `/v0/captain-requests` | List captain requests and crew escalation references |
| `GET` | `/v0/captain-requests/{id}` | Read one captain request, optionally waiting for it to close |
| `POST` | `/v0/captain-requests/{id}/answer` | Answer a captain request |
| `POST` | `/v0/captain-requests/{id}/withdraw` | Withdraw a captain request (the raiser) |
| `POST` | `/v0/captain-requests/{id}/dismiss` | Dismiss a captain request (a human) |
| `POST` | `/v0/crew-messages` | Send a crew message |
| `GET` | `/v0/crew-messages` | List crew messages by recipient or by anchor |
| `GET` | `/v0/crew-messages/{sequence}` | Read one crew message in prompt-rendered form |
| `POST` | `/v0/crew-messages/{sequence}/respond` | Answer a crew message (refused over HTTP) |
| `POST` | `/v0/crew-messages/{sequence}/escalation-decision` | The captain's decision on a crew escalation |
| `POST` | `/v0/crew-messages/{sequence}/convert-to-concern` | The captain converts a crew finding into a review concern |
| `POST` | `/v0/first-officer-seats` | Attach a first-officer seat to a campaign or run |
| `GET` | `/v0/first-officer-seats` | Read an anchor's first-officer seat |
| `POST` | `/v0/first-officer-seats/retire` | Retire (detach) an anchor's first-officer seat |
| `POST` | `/v0/watch-seats` | Attach the officer-of-the-watch seat to a repository |
| `GET` | `/v0/watch-seats` | Read a repository's live officer-of-the-watch seat |
| `POST` | `/v0/watch-seats/retire` | Retire a repository's officer-of-the-watch seat |
| `POST` | `/v0/specialist-jobs` | Request a specialist job |
| `GET` | `/v0/specialist-jobs/{job_id}` | Read one specialist job |
| `POST` | `/v0/specialist-jobs/{job_id}/admission` | Admit, heartbeat or take over a specialist job |
| `POST` | `/v0/specialist-jobs/{job_id}/result` | Ship a specialist job's completion |
| `GET` | `/v0/audit/export` | Compliance export in the verifier's Export v1 wire shape |
| `GET` | `/v0/audit/export.csv` | Flat CSV rendering of the compliance export for spreadsheet workflows |
| `GET` | `/v0/reports/agent-changes` | Canned compliance report of all agent changes in a date range (JSON) |
| `GET` | `/v0/reports/agent-changes.md` | Canned compliance report of all agent changes (human-readable markdown) |
| `GET` | `/v0/releases/notes/preview` | Preview evidence-derived release notes for a ref range |
| `POST` | `/v0/releases/notes` | Persist evidence-derived release notes as an artifact |
| `POST` | `/v0/releases/cut` | Record the operator's ratified release-version decision |
| `POST` | `/v0/releases/publish` | Publish persisted release notes to a GitHub Release |
| `GET` | `/v0/campaigns` | List campaigns |
| `POST` | `/v0/campaigns` | Create a campaign from an epic ref |
| `POST` | `/v0/campaigns/preview` | Preview a campaign without creating it |
| `GET` | `/v0/campaigns/{campaign_id}` | Get a campaign |
| `GET` | `/v0/campaigns/{campaign_id}/items` | List a campaign's items |
| `POST` | `/v0/campaigns/{campaign_id}/items` | Append issues to an existing campaign |
| `POST` | `/v0/campaigns/{campaign_id}/hotfix` | Add an urgent issue to a campaign as an expedited item |
| `POST` | `/v0/campaigns/{campaign_id}/drop-dependencies` | Release named held depends_on edges from a not-yet-started item |
| `GET` | `/v0/campaigns/{campaign_id}/status` | Get a campaign's rollup status + next action |
| `POST` | `/v0/campaigns/{campaign_id}/runs` | Start a run for an eligible campaign item |
| `POST` | `/v0/campaigns/{campaign_id}/resume` | Resume a paused campaign |
| `POST` | `/v0/campaigns/{campaign_id}/cancel` | Cancel a campaign |
| `POST` | `/v0/work-items` | File a work item via the repo's work-management conventions |
| `POST` | `/v0/work-items/preview` | Preview a work-item filing — conventions plus intake signals, nothing filed |
| `POST` | `/v0/refinement/sessions` | Draft an epic/children preview from a brief, optionally for a target repo |
| `GET` | `/v0/refinement/sessions/{session_id}` | Get a refinement session's preview + approval state |
| `PATCH` | `/v0/refinement/sessions/{session_id}/draft` | Edit a refinement draft (agent amendment or direct field edit) |
| `POST` | `/v0/refinement/sessions/{session_id}/decision` | Approve or reject the latest refinement draft revision |
| `POST` | `/v0/refinement/sessions/{session_id}/file` | File an approved refinement draft into tracker items |
| `GET` | `/v0/calibration` | Get runtime calibration statistics |
| `GET` | `/v0/precedent` | Query prior decisions of the same kind (precedent) |
| `GET` | `/v0/repos/{owner}/{name}/throughput` | Get a repository's throughput rollup |
| `GET` | `/v0/repos/{owner}/{name}/health` | Get a repository's health rollup |
| `GET` | `/v0/repos/{owner}/{name}/economics` | Get a repository's economics rollup |
| `GET` | `/v0/repos/{owner}/{name}/posture` | Get a repository's workflow posture |
| `GET` | `/v0/repos/{owner}/{name}/delegation` | Get a repository's per-workflow delegation posture |
| `GET` | `/v0/repos/{owner}/{name}/delegation/confirmation` | Which workflows' delegation the captain has confirmed since the latest handover |
| `POST` | `/v0/repos/{owner}/{name}/delegation/confirm` | The sitting captain confirms one workflow's delegation exactly as shown |
| `POST` | `/v0/repos/{owner}/{name}/delegation/lower` | The sitting captain proposes a strictly lower delegation for one workflow |
| `GET` | `/v0/repos/{owner}/{name}/merge-queue` | Get a repository's per-base merge queue |
| `POST` | `/v0/repos/{owner}/{name}/merge-windows` | Open an operator merge window for a run-less pull request |
| `POST` | `/v0/repos/{owner}/{name}/merge-windows/{window_id}/release` | Release an operator merge window |
| `GET` | `/v0/repos/{owner}/{name}/watch-status` | Get a repository's watch status |
| `GET` | `/v0/repos/{owner}/{name}/watch-events` | Read a repository's watch events after a cursor |
| `GET` | `/v0/acceptance-triage/stats` | Get acceptance-triage statistics |
| `GET` | `/v0/stages/{stage_id}` | Get a stage |
| `GET` | `/v0/stages/{stage_id}/artifacts` | List artifacts for a stage |
| `GET` | `/v0/stages/{stage_id}/prompt` | Fetch the constructed prompt for a stage |
| `HEAD` | `/v0/stages/{stage_id}/prompt-render` | Check child PR handoff support for one dispatch |
| `GET` | `/v0/stages/{stage_id}/prompt-render` | Fetch the constructed prompt for a stage (SPA-readable) |
| `GET` | `/v0/stages/{stage_id}/trace` | Stream the redacted trace bundle for a stage |
| `GET` | `/v0/stages/{stage_id}/checks` | Latest state per blocking check on a stage |
| `POST` | `/v0/stages/{stage_id}/approvals` | Approve or reject the gate on a stage |
| `POST` | `/v0/stages/{stage_id}/clarification` | Answer a plan stage parked at awaiting_input |
| `POST` | `/v0/stages/{stage_id}/revise` | Re-plan a plan stage in place against a binding operator constraint |
| `POST` | `/v0/stages/{stage_id}/retry` | Retry a failed stage or reopen an eligible acceptance stage |
| `POST` | `/v0/stages/{stage_id}/acceptance-admission` | Pre-spawn acceptance short-circuit admission |
| `POST` | `/v0/stages/{stage_id}/fixup` | Route a bounded implement fix-up or first-round fan-in repair |
| `POST` | `/v0/runs/{run_id}/merge-queue/promote` | Promote a held merge-queue entry or explain why it must wait |
| `POST` | `/v0/runs/{run_id}/merge-queue/withdraw` | Withdraw the merge intent of a yielded merge-queue entry |
| `POST` | `/v0/runs/{run_id}/dispatch-hold` | Set (optionally until named runs or PRs merge) or clear an operator dispatch hold on a run |
| `GET` | `/v0/all-stop` | Read repository all stops and release rules, including watch stops |
| `POST` | `/v0/all-stop/engage` | Engage a repository all stop with bounded expiry for watch seats |
| `POST` | `/v0/all-stop/release` | Release a repository all stop with charter lease checks for watch owners |
| `POST` | `/v0/runs/{run_id}/split-filing/resume` | Resume a stopped split-proposal child filing |
| `POST` | `/v0/stages/{stage_id}/concurrency/promote` | Promote a queued waiter to the front of its concurrency group |
| `POST` | `/v0/concerns/{concern_id}/waive` | Waive an open concern with an audited reason and report affected fix-ups |
| `POST` | `/v0/concerns/{concern_id}/waive-proposal` | Propose a server-check waiver for human confirmation and report affected fix-ups |
| `POST` | `/v0/concerns/{concern_id}/waive-proposal/confirm` | Confirm a waiver and report affected fix-ups (Web UI session only) |
| `POST` | `/v0/concerns/{concern_id}/waive-proposal/reject` | Reject a waiver proposal and report affected fix-ups (Web UI session only) |
| `GET` | `/v0/runs/{run_id}/concerns` | List stored concerns for a run and optionally its decomposition children |
| `POST` | `/v0/runs/{run_id}/concerns/waive` | Waive open concerns with one audited reason and identify live fix-up matches |
| `POST` | `/v0/runs/{run_id}/concerns/resolve` | Resolve routed concerns as addressed on the operator's evidence (human-only) |
| `POST` | `/v0/runs/{run_id}/escapes` | Record an escaped defect, or close a pending one with a human attestation |
| `POST` | `/v0/runs/{run_id}/divergence/{sequence}/answer` | Answer a divergence question — one-off, or a change of doctrine |
| `POST` | `/v0/concerns/{concern_id}/defer` | Defer an open review concern into a follow-up work item |
| `POST` | `/v0/concerns/{concern_id}/label` | Relabel a concern's judgement, or mark it a duplicate of an earlier concern |
| `GET` | `/v0/artifacts/{artifact_id}` | Get an artifact |
| `POST` | `/v0/runs/{run_id}/signing-key` | Issue a per-run Ed25519 signing key |
| `POST` | `/v0/runs/{run_id}/trace` | Upload a signed trace bundle |
| `POST` | `/v0/runs/{run_id}/plan` | Upload a plan-stage artifact with advisory watch clearance for new plans |
| `POST` | `/v0/runs/{run_id}/pull-request` | Report a pull request, child push or other stage outcome |
| `POST` | `/v0/runs/{run_id}/deployment` | Record a deployment artifact for a deploy stage |
| `POST` | `/v0/runs/{run_id}/acceptance` | Record an acceptance-evidence artifact for an acceptance stage |
| `POST` | `/v0/runs/{run_id}/acceptance/transcript` | Record an acceptance transcript artifact for an acceptance stage |
| `POST` | `/v0/runs/{run_id}/deployment/rollback` | Re-dispatch a delegating deploy's rollback path |
| `POST` | `/v0/runs/{run_id}/installation-token` | Mint a GitHub App installation token for the run's repo |
| `POST` | `/v0/runs/{run_id}/mcp-token` | Issue an MCP token after checking run ownership and signature |
| `POST` | `/v0/runs/{run_id}/plan-defects` | Report an approved plan defect from the current implement attempt |
| `POST` | `/v0/runs/{run_id}/scope-amendments` | Request a mid-stage scope amendment with advisory watch clearance |
| `GET` | `/v0/runs/{run_id}/scope-amendments` | List a run's scope amendments |
| `POST` | `/v0/runs/{run_id}/scope-amendments/{amendment_id}/decision` | Approve or deny a scope amendment (operator) |
| `POST` | `/v0/runs/{run_id}/scope-completeness/decision` | Exempt, amend or fail a parked scope-completeness shortfall (operator) |
| `POST` | `/v0/runs/{run_id}/reconcile-merge` | Supersede the stages a merge left parked and complete the run (operator) |
| `POST` | `/v0/runs/{run_id}/record-merge-observation` | Read the run's pull request off the forge and record a merge observation (operator) |
| `POST` | `/webhooks/github` | GitHub App webhook receiver |
| `POST` | `/webhooks/gitlab` | GitLab webhook receiver |
| `GET` | `/v0/dev/fixtures` | List the seeded fixture scenarios (dev only) |
| `POST` | `/v0/dev/fixtures` | Materialize a seeded fixture scenario (dev only) |
| `POST` | `/v0/dev/sign` | Sign a raw body with a run's Ed25519 private key (dev only) |
| `GET` | `/v0/dev/forge` | Snapshot the in-process stub forge (dev only) |
| `DELETE` | `/v0/dev/forge` | Reset the in-process stub forge (dev only) |
| `GET` | `/v0/dev/forge/issues` | Read one stub forge issue (dev only) |
| `POST` | `/v0/dev/forge/issues` | Seed one stub forge issue (dev only) |
| `POST` | `/v0/dev/forge/pulls` | Seed one stub forge pull / merge request (dev only) |
| `POST` | `/v0/dev/forge/deliveries` | Sign and dispatch a webhook delivery in-process (dev only) |

<!-- END GENERATED api -->
