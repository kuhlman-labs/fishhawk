# Push notifications

Outbound push when a run parks at a decision (#2292). Optional, operator-configured, advisory. No `FISHHAWKD_NOTIFY_*` variable set → no sink, no dispatcher, no push channel; behaviour is identical to a build without the feature.

Code: `backend/internal/pushnotify` (payload, sinks, dispatcher — long-form contract in its `README.md`), `backend/internal/issuecomment/push.go` (trigger, claim, outcome rows), wiring in `backend/cmd/fishhawkd/serve.go` + `backend/internal/server/server.go`.

## Trigger

- The trigger is the SAME audit-chain page-class projection as the issue-comment pings (`issuecomment.pageClassEvents`): `plan_awaiting_approval`, `plan_review_rejected`, `implement_review_rejected`, `scope_amendment`, `clarification_request`, `campaign_gate_paged`, `acceptance_triage`, `ci_failure`, `ci_retry_exhausted`, `crew_escalation_sent`, `crew_escalation_exhausted`, `acceptance_awaiting_operator_dispatch`, `failed_stage_stalled`, `child_dispatch_stalled`, `driver_act_awaiting_operator_dispatch`, `merge_base_overdue` (ADR-152 D2, #4832; written only with `--enable-stall-watch`), `dispatch_hold_until_merged_unsatisfiable`.
- Fires on the Router's `NotifyStatusUpdateForRun` and `NotifyPageClassForRun` (the #1786 immediate hook), for EVERY run — CLI- and PR-triggered runs too, not only issue-anchored ones. The `issue` block is omitted for a non-issue-anchored run.
- A reviewer reject the operator has already arbitrated is claimed but not sent (same `pageEventResolved` rule as pings). So is a stall page (#5497) whose episode has ended, or whose run or decomposition parent puts its remedy out of reach, a driver-act page (#5562) whose stage has left that park episode or whose run is terminal, and a `merge_base_overdue` page whose occupancy has ended (a later `merge_base_occupancy_ended` row naming the same `occupied_since`; the run's state alone never resolves it), and an until_merged page (#4762) whose dispatch hold episode has ended (a `run_dispatch_hold_cleared` row stamped for its set sequence, or a legacy clear after it): `firePushes` passes its loaded stages and run row, and the parent row when the page reads it, to `pageEventResolved`.
- Gate latency is context, not the trigger: folded from `issuecomment.BuildRunEconomics` (`latency.AggregateGateLatency`). No latency-threshold escalation in v0 (#2293).
- Bounded volume: one push per (run, source_sequence) per sink set. Budget alerts do not push.
- One trigger is RUN-LESS: a root crew escalation anchored on a repository and addressed to the captain (#5769) pages the sitting captain through `PushChannel.PageRepository`, not the page-class projection. See [Run-less events](#run-less-events).

## Payload (`schema_version` 1)

Webhook body, and the data every sink renders. Canonical example (pinned against `pushnotify.Event` by `TestDocumentedPayloadMatchesEventStruct`):

<!-- BEGIN canonical-payload -->
```json
{
  "schema_version": 1,
  "event": "plan_awaiting_approval",
  "source_sequence": 1187,
  "run_id": "c1c9cd3e-b44c-4dfe-9062-8530aaeff8df",
  "run_short_id": "c1c9cd3e",
  "repo": "acme/widgets",
  "issue": {"number": 42, "url": "https://github.com/acme/widgets/issues/42"},
  "workflow_id": "feature_change",
  "stage": {"type": "plan", "state": "awaiting_approval"},
  "decision": "A plan is ready and awaiting your review",
  "verdicts": [{"reviewer_model": "model-a", "verdict": "approve"}],
  "gate_latency": {"total_wait_on_human_seconds": 480, "gates": [{"gate": "plan_approval", "wait_seconds": 480}]},
  "links": {"run": "https://fishhawk.example.com/runs/c1c9cd3e-b44c-4dfe-9062-8530aaeff8df", "issue": "https://github.com/acme/widgets/issues/42", "pull_request": "https://github.com/acme/widgets/pull/43"},
  "occurred_at": "2026-09-28T12:10:00Z"
}
```
<!-- END canonical-payload -->

| Field | Notes |
|---|---|
| `schema_version` | `1`. Additive fields keep the version; a removed or re-typed field bumps it. Consumers must ignore unknown fields. |
| `event` | Page-class kind token (list above). |
| `source_sequence` | Originating audit entry's sequence. Dedup key; with `run_id` forms the delivery id. |
| `run_id` / `run_short_id` | Full UUID / first 8 chars. Empty (`""`) for a run-less event. |
| `repo` | `owner/name`. |
| `captain` | Captain subject a run-less escalation page addresses (e.g. `github:octocat`). Omitted for a run event. |
| `issue` | Omitted for a non-issue-anchored run. `url` set for GitHub-family runs only. |
| `workflow_id` | Omitted when empty. |
| `stage` | The stage the source audit entry names; omitted when it names none. |
| `decision` | One-line human-readable ask. |
| `verdicts` | Reviewer verdicts of the event's review round; `[]` for non-review events. |
| `gate_latency` | Whole seconds. `gates` is `[]` when no gate interval exists. |
| `links` | `run` omitted when `FISHHAWKD_EXTERNAL_URL` is unset (#1787); `issue` / `pull_request` omitted when absent. |
| `occurred_at` | RFC 3339 UTC timestamp of the source audit entry. |

## Webhook wire contract

`POST` with headers:

| Header | Value |
|---|---|
| `Content-Type` | `application/json` |
| `User-Agent` | `fishhawk/<version>` |
| `X-Fishhawk-Event` | `event` |
| `X-Fishhawk-Delivery` | `<run_id>:<source_sequence>` for a run event; `global:<source_sequence>` for a run-less event. Use it to dedup on the receiver. |
| `X-Fishhawk-Signature-256` | `sha256=<lowercase hex HMAC-SHA256(secret, exact request body)>` |

Verify: recompute HMAC-SHA256 over the raw body bytes with the shared secret, hex-encode, prefix `sha256=`, compare in constant time — the same construction `backend/internal/webhook/webhook.go` verifies for inbound GitHub deliveries. Any 2xx is success; 3xx is not followed (reported as failure).

Slack receives a rendered incoming-webhook message instead (text fallback `<decision> on <repo>#<issue> - waiting 8m - <link>` plus blocks), unsigned — the incoming-webhook URL is the credential. Email is plain text (`pushnotify.RenderEmail`).

## Run-less events

A root crew escalation anchored on a repository and addressed to the captain (ADR-151 D10, #5769) pages the sitting captain with a RUN-LESS event. The HTTP send and a successful hold-delay escalation page through the same server function. A threaded reply, including a responder's reply, never pages. Neither do `issue_ref` and `decision_record_id` anchors.

- `event` is `crew_escalation_sent`; `source_sequence` is the escalation's `crew_message_sent` sequence.
- `run_id` and `run_short_id` are `""`; `issue`, `stage`, `workflow_id` and every `links` entry are omitted; `verdicts` and `gate_latency.gates` are `[]`. `captain` names the sitting captain; `repo` names the repository; `decision` is `Crew escalation to the captain` (renderers append `on <repo>`, so the repository appears once).
- `X-Fishhawk-Delivery` is `global:<source_sequence>`. The audit sequence is a global BIGSERIAL, so the id is unique across chains. It is unique per SEND, not per escalation: a hold-delay escalation whose outcome append fails is re-sent by the claim-lease retry under a new `source_sequence`, so it re-pages with a new delivery id.
- Receivers keyed on `run_id` must tolerate an empty one. The routing-only account id is never serialized, so signatures over run events are unchanged.
- The `push_notification_sent` claim and any `push_notification_failed` row chain on the escalation account's GLOBAL chain (RunID nil) and add `repository` (the claim also adds `captain_subject`). A failed claim sends nothing. A full queue records `push_notification_failed` (`sink: "*"`, `queue_full`) and the server records `crew_escalation_page` outcome `queue_full` citing the committed claim sequence.
- The server records one `crew_escalation_page` row per page AFTER the push channel returns: `paged` (claim committed and enqueued), `claim_failed`, `queue_full`, `vacant`, `unavailable` or `no_channel`. Outcome is `paged` whenever at least one push sink is configured and the claim and enqueue succeed; `no_channel` is recorded only when no push sink is configured. A configured sink whose push channel confirms no sink and reports no error records `claim_failed` (reason `page_unconfirmed`), never `no_channel`. The GitHub comment channel has no repository thread and pages nothing, so a GitHub-only deployment records `no_channel`.
- The page runs detached from the send, under a context free of the caller's cancellation and bounded by a 30-second budget; the outcome append has its own budget. A client that disconnects after the escalation commits does not suppress the page. A global-chain append stalled on the account's lock pins neither the HTTP send nor the hold sweep: it is released at the deadline, and a released claim records `claim_failed`.
- If the `crew_escalation_page` append fails after a committed claim, the page stands and the `push_notification_sent` claim row with the same `source_sequence` is the authoritative record. The server logs a WARN naming the `source_sequence` and the lost outcome; keep that WARN alertable. Nothing retries, because a retry would double-page.
- A burst of escalation pages is not coalesced per repository: each send is one page and shares the dispatcher's bounded queue with run events (per-repository coalescing: #6206).

Sinks are operator-owned, deployment-scoped destinations, and a run-less page carries the captain subject and the repository to EVERY configured sink (Captain D80 A). Residual: sinks are operator-owned and deployment-scoped; per-captain routing is a follow-up (#6205). Confidentiality: the captain's subject and the escalated repository's name reach every configured sink, including a shared team Slack channel or a distribution list. An operator who must not disclose them to that audience removes the shared sink until #6205 routes per captain.

## Operator configuration

| Variable | Sink | Notes |
|---|---|---|
| `FISHHAWKD_NOTIFY_WEBHOOK_URL` | webhook | `https`, or `http` to a loopback host only. |
| `FISHHAWKD_NOTIFY_WEBHOOK_SECRET` | webhook | REQUIRED with the URL. There is no unsigned mode. |
| `FISHHAWKD_NOTIFY_SLACK_WEBHOOK_URL` | slack | Incoming-webhook URL (a bearer credential). Same scheme rule. |
| `FISHHAWKD_NOTIFY_EMAIL_SMTP_ADDR` | email | `host:port`. |
| `FISHHAWKD_NOTIFY_EMAIL_FROM` | email | Required when any email var is set. |
| `FISHHAWKD_NOTIFY_EMAIL_TO` | email | Comma-separated; required when any email var is set. |
| `FISHHAWKD_NOTIFY_EMAIL_USERNAME` / `_PASSWORD` | email | Optional; both or neither. AUTH is refused over an unencrypted connection. |
| `FISHHAWKD_NOTIFY_EMAIL_STARTTLS` | email | Default on. |

- A half- or mis-configured sink (e.g. a webhook URL without a secret) FAILS fishhawkd startup. Every configuration error names the ENV VAR and the problem, never the value.
- Startup logs one INFO naming the configured sink KINDS only. `/healthz` `push_sinks` lists the kinds (`[]` when none) — never a URL, address, recipient or secret.

## Delivery model (asynchronous)

- Request path: under a per-run in-process lock, read the chain → drop claimed sequences → append the `push_notification_sent` CLAIM row → `Enqueue` (non-blocking). No network I/O on the request path; the notifier always returns nil. A run-less page claims on the global chain without the run lock and returns a typed result (`ErrRepositoryPageClaimFailed` / `ErrRepositoryPageQueueFull`).
- A failed claim append sends nothing (fail toward silence, WARN).
- Dispatcher: fixed queue (256), worker pool (2) started at boot. Each sink `Deliver` runs in its own goroutine under a detached context with a 10s per-sink timeout; a sink ignoring its context is abandoned at the timeout (counted, bounded by the sink's own transport deadline). Sinks are isolated.
- Queue full → the event is dropped with a WARN and a `push_notification_failed` row (`sink: "*"`, `error: "queue_full"`).
- Shutdown drains the queue under one overall deadline and never waits on an abandoned delivery.
- No retry. At-most-once.

## Audit categories

| Category | Written | Payload |
|---|---|---|
| `push_notification_sent` | Request path, BEFORE enqueue (the claim) | `source_sequence`, `event`, `sinks` (target kinds); `suppressed: "resolved"` for a stale reject claimed without sending; run-less: `repository`, `captain_subject` |
| `push_notification_failed` | Worker, per failed sink; or request path on queue-full | `source_sequence`, `event`, `sink`, `error` (sanitized: sink, host, classified reason), `timed_out`; run-less: `repository` |

Run events chain both on the run. Run-less (repository page) rows chain on the account's global chain, and GET /v0/audit withholds them from run-bound (`mcp:run:`) readers and from callers lacking `read:audit`, and the ones that belong to no account from a caller signed in to one. Neither category is anchor-timeline activity. Delivery errors never carry a URL path, query, userinfo, secret or SMTP password — only `push sink "<kind>": <host>: <reason>` (`timeout`, `connection refused`, `dns`, `tls`, `http status N`, …).

## Residuals

- Dedup is the in-process claim lock plus the durable claim row. Two fishhawkd replicas on one database could each claim the same sequence (follow-up: a unique constraint on `(run_id, source_sequence)`).
- A crash between the claim append and delivery drops that event; the claim is committed, so a restart does not retry it. Deliberate: a notification storm is worse than a missed push.
- No latency SLO is asserted; delivery is enqueued at the page-class append itself with workers already parked on the queue.
- Run-less pages: sinks are operator-owned and deployment-scoped; per-captain routing is a follow-up (#6205). Every configured sink receives the captain subject and repository (see [Run-less events](#run-less-events) for the confidentiality note). A burst of escalation pages has no per-repository coalescing (#6206).
