# Issue-comment surfaces

Inventory of every comment Fishhawk posts to a triggering issue — on GitHub
through the App client, and on every other forge family through
`forge.IssueOperations` (E45.52 / #3481; see "Routing" below for which
surfaces are forge-routed and which remain GitHub-only). The
`backend/internal/issuecomment` package owns all of these; this doc is the
quick map of *what's live* so future work doesn't have to grep-reconstruct
it.

## Active surfaces

| Surface | Audit category | Audit kind | Caller (production) | First posted | Edits in place? |
|---|---|---|---|---|---|
| Living anchor | `status_comment_posted` | `status_update` | `Dispatcher.Handle` (run create); `Server.notifyStatusUpdate` (every stage transition); `Server.notifyPlanReady` (plan-stage terminal) | run dispatch | Yes — one comment per run, every transition rebuilds + edits the same comment id |
| PR status comment | `pr_status_comment_posted` | `pr_status_update` | `Server.notifyStatusUpdate` via `issuecomment.Notifier.NotifyStatusUpdateForRun` (folded in after the anchor edit) | PR first observed / `pull_request_url` stamped | Yes — one comment per PR, rebuilt on every transition + edited in place (identical body skips the edit) |
| Agent-review PR review | `pr_review_posted` | _(source `implement_reviewed`)_ | `Notifier.maybePostAgentReviewPRReviews` via `NotifyStatusUpdateForRun` (folded in after the anchor edit) | each decoded `implement_reviewed` row with a nonempty verdict on a PR-owning GitHub run EXCEPT one whose review round a later stage retry superseded (#3593) | No — a NEW advisory COMMENT-type PR review per eligible verdict (deduped on the source `implement_reviewed` audit `Sequence`); a post-fixup re-review round posts a new review; a retry-superseded verdict is skipped and writes no row |
| Page-class ping | `anchor_ping_posted` | _(payload `event`)_ | `Notifier.firePings` from `NotifyStatusUpdateForRun` AND the pings-only immediate `NotifyPageClassForRun` invoked at each batched append site (#1786) | first crossing of a page-class event (plan gate awaiting human approval, advisory reviewer reject, must_page_human, clarification request / awaiting_input park, CI failure, acceptance triage paged, campaign gate hand-off, crew escalation sent, crew escalation round-bound exhausted, fix-up re-open awaiting an operator dispatch, a dispatch hold `until_merged` target that can no longer merge) | No — a one-line NEW comment per source event (deduped on the source audit `Sequence`) linking back to the anchor, addressed to the repo's captain when `Deps.Captain` is wired (#3766); an already-resolved reviewer-reject, acceptance-dispatch or `until_merged` page is recorded-and-skipped |
| CI-failure retry | `issue_commented` | `ci_retry` | `Dispatcher.handleCIFailureRetry` (#279) | retry dispatch | No (per-attempt dedup; new attempts post new comments) |
| Budget alert (advisory) | `issue_commented` | `budget_alert` | `Server.checkBudgetAlerts` → `NotifyBudgetAlert` (#688, #1371) | crossing of an advisory periodic-budget ladder rung — `warn` / `over` / `ack_required` (≥2x) / `page` (≥3x) | No (per-`(period_start, tier)` dedup; each tier posts once per calendar period) |
| Slash-command reply | _(none — no dedup row)_ | _(none)_ | `Server.HandleApprovalCommand` via `replyApproval` | each `/fishhawk approve` or `/fishhawk reject` command — including the ADR-123 D4 refusal reply on a workflow-v2 gate (#4755), on a v0/v1 approval gate not on the legacy `approvers` path (`cause: approvals_predicate_gate`, #5300), or on an unverifiable gate, which names the supported channels (MCP, CLI, web UI) and records nothing | No (every command gets its own reply) |
| Split parent acceptance-carrier (#2057) | _(none at the comment; the sibling `split_children_filed` completion marker is the durable dedup record)_ | _(none)_ | `Server.fileSplitProposalChildren` (plan-gate approve of a `split_proposal`-bearing plan) | on completion of split-child filing (all N children durably filed) | No (best-effort; the completion marker is persisted BEFORE this comment, so once it is durable a re-approval no-ops at the `priorCompletion` gate and never re-posts — the one residual is a re-post if the completion-marker append itself fails after the comment posts) |
| Split filing refusal (#2412) | _(none at the comment; the sibling `split_filing_refused` marker is the durable dedup record)_ | _(none)_ | `Server.fileSplitProposalChildren` → `refuseSplitFilingOverCapPhase` (plan-gate approve of a `split_proposal` whose phase is over the implement cap) | on refusal to file any children (a phase declares more files than the resolved `max_files_changed` cap) | No (best-effort; the `split_filing_refused` marker is persisted BEFORE this comment, so once it is durable a re-approval of the still-over-cap proposal no-ops at the prior-refusal gate and never re-posts) |
| Split parent close (#2062) | _(none at the comment; the parent thread's own stamped `fishhawk-split-parent-close` marker is the dedup record)_ | _(none)_ | `Server.handleContractChildClosed` (`issues.closed` on a filed split's contract child) | when the contract child closes as landed (any `state_reason` except `not_planned` / `duplicate`) | No (best-effort; the comment is posted BEFORE the close and deduped by re-reading the parent thread for the `fishhawk-split-parent-close` marker, so a redelivery finds the marker and posts nothing — the residual is a duplicate under two GENUINELY CONCURRENT deliveries, deliberately accepted over a lock) |
| Partial-delivery remaining scope (E83.52 / #4085) | `partial_delivery_remaining_scope_posted` (run chain; the dedup record) | _(none)_ | `Server.postPartialDeliveryRemainingScope` (`server/partial_delivery_merge.go`), called on BOTH merged arms of `resolveReviewStageOnMerge` — never on closed-without-merge | merge of a run that carries a triggering issue and whose approved plan declares `delivery: partial` | No (one comment on the triggering issue per run, forge-neutral; deduped on a prior `partial_delivery_remaining_scope_posted` row, appended only AFTER a successful post so a failed post is retried on redelivery — the residuals are a duplicate under two GENUINELY CONCURRENT deliveries or an append failure after a successful post) |
| Run rejected (misconfigured) | _(none at notifier; global-chain `run_rejected_misconfigured` on the dispatcher)_ | _(none)_ | `Dispatcher.Handle` reviewer-misconfigured guard (#599) | dispatch refusal (agent-gated plan stage, no reviewer wired) | No (each refusal posts its own comment) |
| Run not applicable (applies_to) | _(none at notifier; global-chain `run_rejected_applies_to` on the dispatcher)_ | _(none)_ | `Dispatcher.refusedByAppliesTo` applies_to admission gate (E53.10 / #2361) | dispatch refusal (workflow's `applies_to` labels/trigger not satisfied) | No (each refusal posts its own comment) |
| Alert incident issue (E35.4 / #1601) | _(none at notifier; global-chain `alert_incident_filed` written by the ingress)_ | _(none)_ | `Server.handleAlertTrigger` (`POST /v0/triggers/alert`) → `applyAndFileWorkItem` | first verified alert for a `(source, repo, fingerprint)`: a NEW issue in the alert source's configured repo, not a run thread | No (one issue per fingerprint, deduped by the `alert_incidents` ledger; the body carries the `alert-incident` idempotency marker, which names a duplicate filed under a lost claim) |
| Alert occurrence comment (E35.4 / #1601) | _(none at notifier; global-chain `alert_incident_occurrence` written by the ingress)_ | _(none)_ | `Server.handleAlertTrigger` → `githubclient.CreateIssueComment` | each repeat verified alert for a fingerprint whose incident issue is already filed | No (a NEW comment per repeat alert; an exact resend is refused by the replay nonce first; a failed post answers 502 and releases the nonce, so the retry re-posts) |
| Ops monitor condition comment (E85.1 / #4142) | _(none at notifier; global-chain `ops_probe_failed` written by the ops monitor, which is also the dedup record)_ | _(none)_ | `opsmonitor.Ticker.Tick` → `opsmonitor.IssueCommentNotifier` → `githubclient.CreateIssueComment` | a probe result turns `failing` for a `(condition, subject)` with no emission inside the quiet window; posted on the operator-configured `--ops-monitor-notify-issue` (`owner/name#N`, must be access-controlled — it names pids, run ids and host metrics), not a run thread. Deliberately bypasses `issuecomment.Channel`/`Router` (ADR-015): a host condition has no run; Slack parity for ops conditions needs a follow-up | No (a NEW comment per emission; repeats suppressed for the quiet window by in-memory state plus the audit lookup; the body carries a hidden `fishhawk-ops-monitor:v1` marker) |

Notes:
- **Run-link degradation when `FISHHAWKD_EXTERNAL_URL` is unset (#1787).** Every
  surface renders its run link(s) from the configured base URL. When that base
  URL is UNSET (the empty string — the dogfood/dev posture, which leaves it
  unset rather than pointing it at an operator-host-local address like
  `http://localhost:5173` that would post dead, internal-topology-leaking links
  on GitHub), every renderer degrades: a run reference becomes a plain,
  link-less backticked short-id, a footer/attribution "view run" link is omitted
  entirely (along with its middot separator, so no dangling `·` is left before a
  surviving GitHub link), and the oversize-comment truncation marker drops its
  `view full plan` / relative `/runs/…` tail. A CONFIGURED base URL (even one
  that happens to be localhost) still renders the absolute link — the contract is
  "omit when unset", and the dogfood fix is to leave the URL unset. The single
  decision point is `runlink.go` (`runShortLink` / `viewRunLink` / `runURLFor`),
  reused by every affected surface:
  - **Living anchor** — header short-id (`runShortLink`) and footer "View run →"
    link (`viewRunLink`, joined to the PR link with a non-empty-parts middot).
  - **Sticky status comment** — header short-id and footer "View run →" link
    (joined to the PR link).
  - **Sticky PR status comment (E42.1)** — header short-id and footer "View
    run →" link (joined to the Issue-thread link).
  - **Agent-review PR review (E42.2)** — the attribution line's `view run →`
    link, dropped so the line reads `_Advisory review by `<model>`._`.
  - **Page-class pings** — the `[View the run →](…)` suffix, dropped so the ping
    is the bare one-line message.
  - **CI-failure retry** — both the parent-run and child-run references
    (`runShortLink`).
  - **Budget alert** — the run reference (`runShortLink`).
  Because unsetting the base URL degrades links rather than suppressing comments,
  `issuecomment.New` NO LONGER bails on an empty `ExternalURL` (it constructs
  whenever GitHub / Runs / Audit are wired) — so the dogfood loop with an unset
  base URL still posts link-less comments. The nil-notifier dividing line moved
  from "no base URL" to "no GitHub client".
  - **Runner-owned PR body audit-log URL is OUT OF SCOPE.** The audit-log link in
    the runner's PR body footer is rendered runner-side (`prTitleAndBody`), NOT
    by this package, so this backend-side change does not touch it. It may still
    render a localhost literal under the dogfood posture until a separate
    runner-side follow-up addresses it. (The orchestrator's consolidated-PR body
    footer already degrades an unset base URL to a relative `/v0/runs/<id>/audit`
    path — no localhost literal, PR #1775 — and is deliberately left unchanged.)
- **The living anchor (#1054) subsumes the old plan-on-issue full/summary
  comments.** There is now ONE comment per run (the `status_comment_posted`
  surface), rebuilt from the run's audit chain on every transition by
  `RenderAnchorBody` and edited in place. It shows the header, next action,
  stages, collapsed timeline, inline review summaries and current plan. The
  plan summary stays visible. Superseded plans remain collapsed with the
  operator's rejection reason. `NotifyPlanReady` routes to the same rebuild. The
  deleted paths (`notifyFullPlan` / `renderFullPlanBody` / `renderPlanBody`
  and the `plan` / `plan_full` / `plan_updated` posting) are gone;
  `KindPlanFull` / `KindPlanUpdated` are retained only as recognized
  historical kinds the reaction poller may still read on legacy runs.
  The current plan's section also renders, under the model recommendation, one
  italic line `_New architectural decision: <decision_summary> — <rationale>
  (related ADRs: <ids | none cited>). The captain decides whether it needs an
  ADR._` when the plan declares `new_architectural_decision` (E78.4 / #3748,
  `anchor_template.go::renderCurrentPlan`, copied into `AnchorPlanView` by
  `notifier.go::loadAnchorPlans`). The line renders only for a well-formed
  declaration (`plan.NewArchitecturalDecision.Declared()`); planner-authored
  text is flattened to one line and bounded like the model-recommendation
  rationale, and like the plan summary it does not neutralize `@`-mentions.
  Superseded plans and `status_template.go` are unchanged. This is a rendered
  line inside an existing section, not a new surface: no Notifier method or
  audit kind is added.
  The current plan's section also renders, directly under the `**Plan**` header
  and above the summary, one bold line `**Partial delivery** — this run delivers
  only part of this issue; merging it is not meant to close the issue.
  _Remaining scope: <remaining_scope>_` when the plan declares `delivery:
  partial` (E83.52 / #4085, `anchor_template.go::renderCurrentPlan`, copied into
  `AnchorPlanView.PartialDelivery` / `RemainingScope` by
  `notifier.go::loadAnchorPlans` through `plan.(*Plan).IsPartialDelivery`). The
  remaining scope is flattened and word-bounded to 300 bytes, a blank one
  renders `not stated`, and no `@`-mention is rendered. It is worded as INTENT,
  not a guarantee: the ship-time closing-reference guard is GitHub-only and a
  later PR-body edit is not re-checked (see the partial-delivery activity kinds
  below). A full or absent delivery and every superseded plan render
  byte-identically. A rendered line inside an existing section, not a new
  surface.
- **Plan content lives in the artifact store, not the audit chain.** The
  anchor loads the current + superseded plans via the optional
  `Deps.Artifacts` (`PlanArtifactLister`) — the latest plan artifact (by
  `CreatedAt`) across the run's plan stages is current, earlier ones are
  superseded. When the lister is not wired the anchor degrades gracefully and
  omits the plan sections, rendering everything else. Each superseded plan is
  annotated with its rejection reason, derived by aligning the run's plan-gate
  reject decisions (`approval_submitted` with decision `reject`, ascending by
  `Sequence`) to the superseded plan artifacts oldest-first.
- **Whether the plan projects at all is gated by the plan stage's declared
  `persistence` (E45.41 / #3346).** `spec.IssueEchoPolicyFor` resolves the
  run's cached `WorkflowSpec` into `{Declared, UpdateOnChange}` from the plan
  stage's `originating_issue`/`rendered_comment` entries (`fishhawk_audit_log`
  is unconditional and never gates this). Declared+`update_on_change:true`
  renders today's tracking projection above; declared with the flag omitted
  pins the FIRST plan artifact one-shot and notes the unpublished revision
  count; no `originating_issue` entry at all suppresses the plan section to a
  one-line run-page pointer. A nil/unparseable cached spec or a workflow id
  absent from it FAILS OPEN to the tracking projection with a warn log — a run
  is only minted from a validated spec, so these are legacy rows or
  corruption, and hiding the review surface on that edge is worse than an
  un-honoured declaration. The resolution is forge-neutral: since E45.52 /
  #3481 a GitLab-triggered run (InstallationID nil, `installation_ref`
  `gitlab:<project_id>`) receives the same anchor through
  `forge.IssueOperations`, edited in place when the forge implements
  `forge.IssueCommentEditor` (the GitLab adapter does) — see "Routing" below.
- **Public review summaries (#6607).** For every role and category, the
  GitHub and GitLab issue anchors show role, model when known, verdict and
  finding counts. The GitHub PR status uses the same implement line. Neither
  sticky surface has reviewer details. Advisory GitHub PR reviews use the same
  verdict and count rules. GitLab has no PR status or MR review relay here.
  Reviewer prose, categories, notes, patches and evidence stay out of all
  three bodies, including hidden Markdown.
  - This is a partial step toward ADR-126 D3. For security findings every
    public projection must render only the class and the public issue link.
    Severity counts for security findings do not yet meet D3. #4772 closes
    that gap.
  - The final recorded `approve`, `approve_with_concerns` and `reject` values
    render literally. Other strings render as `unknown`. Count every finding
    once, even without a category. Show nonzero buckets in `high`, `medium`,
    `low`, `unknown` order and omit the suffix for zero findings. Missing,
    null, empty and unrecognized severities share the unknown bucket.
  - Empty input, JSON null and any error decoding the stage's typed payload
    drop the entire row, including attribution. A decoded object with a missing,
    null or empty verdict still appears on the applicable sticky surfaces,
    e.g. `**Implement review** — Security Reviewer (m0): unknown (1 high · 1 unknown)`.
    Only a nonempty recorded verdict qualifies for an advisory PR review,
    including an unfamiliar string displayed as `unknown`.
  - Rebuilds apply these rules to historical rows in audit sequence order.
    They neither rewrite audit payloads nor scrub previously posted reviews.
    Authorized audit and gate-view reads, MCP reads and review prompts keep
    their existing data and access rules. Run links remain optional as above.
- **Reviewer-verdict isolation (binding condition 1).** The anchor counts
  only the verdicts of the MOST-RECENT review dispatch per stage: it floors
  verdict counting at the latest `*_review_started` audit `Sequence` (the
  dispatch boundary, mirroring `decodeReviewVerdicts`' `sinceSeq` floor in
  `fishhawk-mcp/review.go`), so a stale prior-round verdict never reads as the
  current round's state.
- **Base-rebase re-invoke supplemental verdict (ADR-042 / #1250).** On a
  base-rebase re-invoke ship the backend dispatches an ADDITIONAL, bounded
  `implement_reviewed` verdict (`origin=base_rebase_reinvoke`) judging the
  extra scope exemptions the re-invoke honored after the first review. It is
  ADDITIVE, not a replacement: `runSupplementalReinvokeReview` deliberately
  does NOT emit a fresh `implement_review_started`, so the verdict-counting
  floor above stays at the first review's dispatch and the supplemental verdict
  counts ABOVE it — the anchor surfaces the first review's N verdict(s) PLUS
  the supplemental one(s) in the same round (an honest higher count the
  additive floor logic already handles, no anchor code change). This is a
  VERDICT surface (an additional `implement_reviewed` row, rendered by the
  existing anchor/`get_run_status` machinery), NOT a new issue-comment kind;
  the `origin`/`head_sha` provenance fields are retained for idempotency dedup,
  not for a new rendering surface in this slice.
- **Gate-decision timeline projection (#1070).** The anchor timeline renders
  each `approval_submitted` row as a first-class gate-decision entry instead
  of a bare activity line: the approver identity (#1053), a precise decision
  phrase distinguishing approve / approve-with-conditions / reject, and an
  explicit "(over N advisory reject(s))" marker when the operator approved
  over plan reviewer rejects in the same round. `advisoryRejectCountBefore`
  counts these independently even when concerns fail to decode. An approval
  carrying binding conditions also includes the
  verbatim conditions text (`approval_submitted` payload `comment`) in a
  nested collapsed `<details>`. Reject decisions carry no override marker.
- **Anchor timeline class curation (E42.6 / #1789).** The anchor timeline is
  curated by event CLASS, not pure recency, so an eventful run's audited gate
  decisions and stage terminals are never silently dropped by the 12-row cap.
  `selectAnchorTimeline` (`anchor_template.go`) partitions the recognized rows
  into a **retained** class — gate decisions, `plan_generated`, stage/outcome
  terminals, `fixup_pushed`, `concern_waived` / `concern_deferred`,
  `concern_resolved_with_evidence` (#4086),
  `scope_amendment_decided`, `acceptance_scenario_retirement_dropped` (#3392)
  — and an **informational** class
  (`informationalTimelineCategories`: `run_dispatched`, `acceptance_dispatched`,
  `deployment_dispatched`, `model_resolved`). `acceptance_dispatched` has TWO
  emit sites since E64.53 / #3174 (see below); both render identically here —
  the timeline keys on the CATEGORY, not the writer. Under the cap it fills the slots
  with retained rows first and only backfills the remaining slots with the
  most-recent informational rows, so informational rows are the FIRST dropped.
  The 12-row cap ALWAYS wins: when retained rows alone exceed it the oldest
  retained rows are trimmed and no informational row is shown. The existing
  most-recent-first (by audit `Sequence`) render order is preserved. This
  curates the ANCHOR timeline only; the sticky status comment keeps pure-recency
  selection over its 3 slots. Both use `renderActivityLine` for concern
  decisions. Waivers, deferrals and resolutions show only the event, optional
  severity and the applicable issue number or short ID. An absent severity
  omits the tag. A supplied null, empty or unknown value renders `(unknown)`.
  A decode error drops all metadata and leaves the fixed event phrase.
  Reasons, categories and evidence stay off both timelines for these events.
  Scope-amendment reasons and plan approval conditions remain visible.
- **Per-change economics block (#1702).** The anchor renders a compact
  `**Economics**` section just above the footer: the total cost with the
  per-stage breakdown (`agent` / `plan_review` / `implement_review`), the
  end-to-end wall clock, the wait-on-human total with its per-gate breakdown
  (plan approval, implement review → dispatch, checks green → merge), and the
  cache net savings. Every figure is DERIVED at rebuild time from the run's
  existing audit data — the `cost_recorded` ledger (`cost.AggregateRunCost` /
  `cost.AggregateCacheEfficiency`) and the audit-chain timestamps
  (`latency.AggregateGateLatency`) — via `issuecomment.BuildRunEconomics` +
  `RenderEconomicsBlock`, so the block adds no new write and no new gate. It is
  a rendered SECTION of the living anchor, not a new comment surface, and it is
  omitted entirely when the run carries no economics signal (no cost, no gate
  interval, no cache activity). **The same block is stamped into the PR body
  when a merge is observed** (`Server.resolveReviewStageOnMerge` →
  `githubclient.EditPullRequest`), spliced between `<!-- fishhawk:economics -->`
  markers so a re-observed merge replaces rather than duplicates the section;
  the stamp is best-effort and never blocks the merge-gate resolution.
- **Gate precedent section (E75.4 / #3732, ADR-082 decision (c)).** While a
  human gate is open, the anchor renders a `#### Precedent at this gate`
  section just above the economics block: the gate's decision class, the modal
  outcome and its share, one citation line per cited prior decision (its
  chain sequence, outcome and score total; at most 3), and a
  `fishhawk_precedent` pointer. It is distilled (`notifier.go::distilAnchorPrecedent`) from the
  NEWEST decodable `precedent_surfaced` entry on the run's chain, and renders
  ONLY while that entry's stage is still `awaiting_approval` /
  `awaiting_scope_decision` — once the captain decides, the section disappears
  instead of lingering as stale context. The entry carries citations only (no
  reason prose, ADR-082 rule 1), so neither does the section. It is
  DISPLAY-ONLY (never authority, never a gate input) and never an agent input:
  the anchor is Fishhawk-authored, so `writeIssueComments`' `[bot]` filter keeps
  it out of every later prompt, pinned by
  `prompt_test.go::TestPrecedentNeverRendersIntoAnAgentPrompt`. Because the
  entry is recorded at READ time (a captain-facing surface reads the open
  gate), the section appears on the anchor's NEXT rebuild, not at the instant
  the gate opens.
- **Body cap.** The anchor body is capped at `MaxIssueCommentBodyBytes`
  (65,536) by a degradation ladder that drops the **gate precedent section
  first** (display-only; the full ranked set is one `fishhawk_precedent` call
  away), then the **economics block** (display-only, derived), then the
  timeline, then superseded plans, always preserving the header, the current
  plan summary, and the dashboard deep-link. Pinned by
  `TestAssembleAnchor_LadderOrder` and `TestAnchorLadder_DropsPrecedentFirst`.
- **Sticky PR status comment (E42.1 / #1784).** The PR-locus sibling of the
  living anchor: ONE system-owned comment per PR, edited in place, projecting
  the subset a human deciding the merge needs on the PR page itself — a
  merge-scoped "what now" line, the current round's inline `implement` review
  summaries (role, model, verdict and counts via `renderStageReviews`), the
  acceptance outcome with a **per-criterion table** (id, pass/fail/skip, basis)
  + validated target URL + head SHA (see the head-line rule below) + triage
  disposition, the diff-secrets suppression section (below), and fix-up history
  (one line per `fixup_pushed` pass). It carries **NO plan / scope / approach
  dump** — that material is issue-locus and stays on the anchor. Rendered by the
  pure `RenderPRStatusBody` (`pr_status_template.go`) and maintained by a
  best-effort `maybeUpdatePRStatusComment` folded into
  `NotifyStatusUpdateForRun` AFTER the anchor edit, so every existing rebuild
  hook maintains it with no new call site and no `Channel`-interface change.
  Discipline:
  - **Owns-PR only.** Skipped unless the run has a non-empty `pull_request_url`
    AND an installation id (identical to the `stampEconomicsIntoPRBody` guard),
    so it is maintained only for runs that own the PR.
  - **Fail-open.** Every skip and every GitHub / artifact-load / audit error is
    swallowed to `nil` — a PR-comment failure never unwinds a transition or
    blocks the page-class pings.
  - **Dedup / identical-body skip.** The comment id + a body hash are persisted
    on a `pr_status_comment_posted` audit row (following the
    `status_comment_posted` precedent — NO new DB column). A rebuild whose
    freshly rendered body hashes identically to the last row skips the GitHub
    edit (mirroring the economics-stamp no-op-on-redelivery posture). An
    operator-deleted comment (`ErrNotFound` on edit) is re-created.
  - **Per-criterion table source.** The table is loaded from the
    `KindAcceptance` artifact body via `ListForStage` — the per-criterion
    VERDICT detail (result, observed, expected) is NOT in the
    `acceptance_outcome_recorded` audit payload, which carries the aggregate
    tallies + `target_url` + `head_sha` and, since E72.5 / #3329, only the
    bounded `transcript` summary block (`{id, outcome, request_count,
    failing_request}` per transcript row — not the verdict's observed/expected
    prose). When the artifact is unretrievable the table degrades to the tally
    line.
  - **Head line (#4846).** When the outcome payload carries `head_sha`, the
    head line says what the verdict did with that head, decided in
    `renderPRAcceptanceMeta` (`acceptanceHeadValidated`).
    ``- Validated head: `<short>` `` renders only when a validator decided
    criteria against the head: outcome `accepted` or `rejected`, or `undecidable` with at least one
    decided criterion (`criteria_passed + criteria_failed >= 1`). Every other
    outcome renders ``- Covers head: `<short>` (not validated)``:
    `not_validated`, `undecidable` with no decided criterion,
    `skipped_out_of_scope`, and an empty or unknown outcome. A decomposed
    parent's short-circuit verdict (`not_validated`) now carries `head_sha`,
    the consolidated head whose fan-in verify released the hold, so it names
    the head it covers without certifying it. An absent `head_sha` renders
    neither line. Pinned by `TestRenderPRStatusBody_AcceptanceHeadLine`.
  - **Diff secrets suppressed (#5230, ADR-084 A2).**
    `renderPRDiffSecretsSuppressed` decodes every `diff_secrets_detected`
    payload tolerantly into the shared `diffsecrets.SuppressionSummary` (an
    undecodable or pre-#5230 entry contributes nothing) and folds the union by
    (path, pattern, by, rule id, fingerprint, check key), taking lines from the
    NEWEST entry. The **Diff secrets suppressed** section shows the totals
    (allowlist entries vs fixture markers), one line per rule as
    `SafeRuleID(id)` plus the 8-hex short fingerprint with its hit count, the
    allowlist status with the admission commit's short SHA and the rejected
    rule count, then the marker-suppressed locations
    ``- `path:lines` (pattern) - scope `<id>` `` (capped at 10, then
    `- and N more`), each of which raised a low, human-only concern. Globs are
    never rendered; ids and fingerprints are re-validated on read
    (`SafeRuleID` / `SafeFingerprint`), and paths go through `prCodeSpan`
    (one line, backticks replaced, control runes dropped). The section is
    empty unless something was suppressed or rejected, and is inert until the
    server writes the summary. Pinned by
    `TestRenderPRStatus_DiffSecretsSuppressed`.
  - **Body cap.** Capped at `MaxIssueCommentBodyBytes` by a degradation ladder
    that drops the acceptance criteria table detail first (collapsing to the
    tally line), then the fix-up history, always preserving the header, the
    reviews, the acceptance outcome, the bounded diff-secrets suppression
    section, and the footer.
  - `pr_status_comment_posted` is a distinct category from
    `status_comment_posted` so the two comments never collide on comment-id
    lookup; it is deliberately NOT added to the anchor timeline's
    `activityCategories` (it is system-comment bookkeeping, not a timeline
    activity, like `status_comment_posted`).
  - The **#1702 economics stamp stays in the PR BODY**
    (`Server.resolveReviewStageOnMerge`); folding it into this comment is out of
    scope for this change.
- **Hidden sticky marker + orphan re-discovery (#1793).** Both the living
  anchor (`status_comment_posted`) and the sticky PR status comment
  (`pr_status_comment_posted`) embed a hidden HTML-comment marker as the FIRST
  section of every rendered body:
  `<!-- fishhawk-sticky locus=<locus> run=<run-uuid> -->`, where `<locus>` is
  `anchor` (the living anchor — emitted IDENTICALLY by both `RenderAnchorBody`
  and the CLI status-comment `RenderStatusBody`, which edit the SAME comment in
  place) or `pr-status` (the PR status comment). The marker is invisible in
  rendered markdown, constant for a given `(locus, run)` so it does not perturb
  the PR-comment body-hash dedup, and — because it leads the body — it counts
  toward the `MaxIssueCommentBodyBytes` degradation-ladder budget and survives
  tail-truncation (`stickyMarker` / `notifier.go`). Its purpose is to close a
  sticky-comment STACKING hole: the comment id is normally re-discovered from
  the audit chain (`findStatusCommentID` / `findPRStatusComment`), but if a
  post succeeds and its audit append then fails, the id is orphaned, the next
  rebuild finds none, and a SECOND comment would stack. **When the audit lookup
  returns 0**, the notifier falls back to LISTING the issue/PR thread
  (`IssueCommenter.ListIssueComments`) and matching the marker
  (`rediscoverStickyComment`) to recover the orphaned id, which then flows
  through the normal edit-in-place path. On the next successful edit the
  recovered id is **re-persisted** to a fresh `status_comment_posted` /
  `pr_status_comment_posted` row (self-heal), so subsequent rebuilds use the
  audit chain and never list again. Fail-open: a list error (or no marker
  match) returns 0 and degrades to today's create. This adds NO new surface
  row and NO new audit kind — it is discovery hardening on the two existing
  sticky surfaces; the extra list call fires only in the rare
  post-succeeded/audit-failed double-failure case, off the hot path.
- **Agent-review PR reviews (E42.2 / #1785).** After the anchor edit,
  `NotifyStatusUpdateForRun` calls `maybePostAgentReviewPRReviews` to relay
  eligible `implement_reviewed` entries to GitHub. `RenderPRReviewBody`
  returns an empty body for nil, undecodable or verdictless entries. These
  produce neither a POST nor a `pr_review_posted` row. Otherwise a role
  heading precedes the verdict and counts, with model attribution and an
  optional run link at the end.
  - When `concern_resolutions` is nonempty, one **Prior concerns** section
    lists each parsed UUID's first eight canonical characters and its outcome.
    Missing or malformed IDs read `concern`. Only `confirmed`, `reopened` and
    `superseded` render literally. Every other outcome reads `unknown`.
    Resolution notes stay private.
  - **Always COMMENT-type — advisory, never hard-block.** Reviews are ALWAYS
    posted with `event=COMMENT` (`PRReviewEventComment`), never
    `APPROVE`/`REQUEST_CHANGES`: agent verdicts are advisory and the operator
    arbitrates, so a bot `REQUEST_CHANGES` would hard-block merge under branch
    protection and silently change gate semantics. The COMMENT-type invariant
    is the load-bearing safety property, pinned by a dedicated test asserting
    the constant can never be a blocking event.
  - **Owns-PR only.** Skipped unless the run has a non-empty `pull_request_url`
    AND an installation id (identical to the `maybeUpdatePRStatusComment` /
    `stampEconomicsIntoPRBody` guard).
  - **Fail-open.** Every skip and every GitHub / audit error is swallowed to
    `nil` — a `CreateReview` failure logs-and-continues and never unwinds the
    notify path or blocks the page-class pings; on a `CreateReview` failure no
    dedup row is written, so the next rebuild retries that verdict.
  - **Dedup on the source `implement_reviewed` audit `Sequence`.** Each posted
    review appends a `pr_review_posted` row carrying `source_sequence` (+
    `reviewer_model`, `review_id`, `event`), so a re-render of the run never
    double-posts a review for the same verdict, while a genuinely new
    post-fixup re-review round (a later `Sequence`) posts a NEW review.
  - **Retry-superseded verdicts are skipped, and write NO row (#3593).** A
    verdict whose review round was discarded by a later stage retry must never
    reach the retry's PR (the run-bed3f1d8 defect: an attempt-1 reject re-posted
    onto the retry's PR). `supersededReviewSequences` decides supersession
    EXACTLY from recorded state — superseded iff the payload's
    `superseded_by_retry` is true OR (`review_round_sequence > 0` AND a
    same-stage `stage_retried` / `stage_override_retried` row has `Sequence >
    review_round_sequence`). The recorded `review_round_sequence` is
    load-bearing: for a row that carries it, the comparison is against that
    recorded round-start — NEVER the "newest `implement_review_started` below the
    verdict" derivation, which misreads a late old-round reject that sits above a
    new round's start. That below-the-verdict derivation survives ONLY as the
    fallback for a legacy row lacking `review_round_sequence` (a pre-#3593 or
    emit-failure row). A superseded verdict is skipped BEFORE `CreateReview` and
    writes NO `pr_review_posted` row (the skip is re-derived from audit on every
    rebuild, so the dedup map stays keyed on posted sequences only). This read
    FAILS OPEN: a read error on any of the three lists, or an undecodable
    payload, degrades to today's behavior (post), so a bookkeeping outage never
    suppresses a legitimate review.
  - `pr_review_posted` is deliberately NOT added to the anchor timeline's
    `activityCategories` — it is PR-locus review bookkeeping, not an
    issue-anchor timeline activity (same posture as `pr_status_comment_posted`).
  - **v2 deferral.** Mapping file/line-located concerns to inline PR review
    comments (the create-review endpoint's `comments` array) is out of scope.
- **Page-class pings (`anchor_ping_posted`).** GitHub does not notify on
  comment EDITS, so a state change that needs a human is announced by a
  one-line NEW comment linking to the anchor. Page-class events are derived
  from the audit chain:
  - **Plan gate awaiting human approval** — keyed to the LATEST
    `plan_generated`, but emitted ONLY when a plan stage is actually parked at
    `awaiting_approval`. A gateless / routine plan stage never parks, so it
    produces no spurious "awaiting your review" ping.
  - **Reviewer reject (advisory)** — `plan_reviewed` / `implement_reviewed`
    with verdict `reject`. A reviewer reject is ADVISORY — the operator
    arbitrates the gate — so the ping is worded "🚫 `<Role> (<model>)` flagged
    a blocking concern on the `<stage>` (advisory reject) — awaiting operator
    arbitration." (naming the reviewer's role ahead of its `reviewer_model`,
    and the role alone when the model is unknown — see "Reviewer-role
    attribution" below). Both forges read the reject metadata independently
    of the full review decode. Even a wrong-typed `concerns` field leaves
    this warning intact. The run link appears only when configured.
    The kind token stays
    `<stage>_review_rejected` for dedup parity. **Skipped once resolved
    (#1786):** if a later `approval_submitted` (plan or implement) or
    `stage_fixup_triggered` (implement) has landed by the time the page would
    fire, `firePings` records the dedup row WITHOUT posting — the operator has
    already arbitrated, so the page would arrive stale.
  - **Advisory-reject arbitration is NOT a page-class ping (#1786).** Approving
    over a reviewer reject is the operator's OWN action, so it no longer emits
    a page-class event (the retired `advisory_reject_arbitrated`, #1070) — that
    would page the approver about their own approval. The arbitration is still
    rendered on the anchor timeline (its "(over N advisory reject(s))" marker,
    `anchor_template.go` via `advisoryRejectCountBefore`), just not as a ping.
  - **must_page_human (ADR-040)** — the concrete must_page_human EVENTS in the
    closed v0 set (`spec.PageEvent*`) are audit categories even though the
    request-time `may_*` delegation knobs are not. Today this surfaces the
    scope-amendment request (`scope_amendment_requested`, an internal audit
    kind that otherwise has NO issue-comment surface and would be silent on
    edits); other closed-set events join here as their categories are wired.
  - **Clarification request / awaiting_input park (#1057)** —
    `clarification_requested` (`spec.PageEventClarificationRequest`). The
    planner parked the plan stage at `awaiting_input` because the issue is not
    yet plannable, so the operator must answer the parked questions before
    planning resumes. The ping reads "❓ The planner parked this issue for
    direction — N question(s) need your answer before planning resumes." (the
    count is read from the parked document on the `clarification_requested`
    payload; a malformed payload degrades to a count-free phrase). Deduped on
    the `clarification_requested` `Sequence`.
  - **CI failure** — `ci_failure_retry_dispatched` / `ci_retry_exhausted`.
  - **Crew escalation sent (E77.6 / #3740)** — a `crew_message_sent` entry whose
    `message.type` is `escalation` AND which carries NO `thread_root_sequence`
    (a thread ROOT). Kind token `crew_escalation_sent`. A crew role surfaced a
    disagreement to the captain, and nothing that disagreement argues becomes
    binding prompt text until the captain answers, so the page is the thing that
    makes the answer happen. ONLY a root escalation pages: a threaded reply
    inside an escalation thread is part of an exchange the captain is already
    paged about, and the other four crew-message types (`consult`, `finding`,
    `work_request`, `notice`) produce NO event — otherwise every crew message on
    the run would post a comment. **This kind is the one page-class event that
    is NOT on the anchor activity timeline**, and the asymmetry is deliberate:
    `crew_message_sent` is the category EVERY crew message writes, so
    registering it in `activityCategories` would render consults, findings and
    notices on the timeline too. It therefore reaches the operator through the
    pings-only `notifyPageClass` path (`server/crewmessage.go`'s
    `notifyRootEscalationPage`, called from the send handler, from
    `RespondToCrewMessage` and from the hold-delay escalation's success arm)
    and nowhere else. Do NOT read its absence from
    `activityCategories` as a missing registration.
  - **Crew escalation round-bound exhausted (E77.6 / #3740)** —
    `crew_message_escalated`, written by `crewmessage.Mailbox.escalate` when a
    thread's reject-and-reply round bound is exhausted. Kind token
    `crew_escalation_exhausted`. The ping names the thread root and the exhausted
    bound, read from the entry's `{sent_sequence, thread_root_sequence,
    round_bound, rejections}` payload; a malformed or zero-valued payload
    degrades to a count-free phrase rather than rendering "0" (the disagreement
    is real whether or not its metadata decodes, so the page still fires). Unlike
    the sent kind above, this one IS registered in `activityCategories` and
    renders on the anchor timeline as "Crew disagreement escalated to the
    captain" — the exhaustion is the durable governance fact of the thread —
    marked by `notifyOperatorVisible` at
    `server/crewmessage.go`'s `handleDecideCrewEscalation` (the #3406 intent
    marker).
    - **Both crew kinds page at EVERY autonomy tier, `low` included**, and the
      refusal that stops the campaign auto-driver is keyed to the
      server-package `PageEventCrewEscalation` token rather than to a
      `page_human_on` list — the `low` tier's page list is EMPTY, so a
      tier-sourced page would be dropped at exactly the tier that needs it. See
      `docs/METHODOLOGY.md`.
    - **RESIDUAL: a crew message anchored to an `issue_ref` or a
      `decision_record_id` pages NOTHING.** Both the ping and push projections
      are run-scoped (they take a run id and read that run's chain), and a
      run-less anchor has no run chain and no anchor comment. Stated here rather
      than left implicit; a run-less-anchor page surface is not in E77.6.
    - **A REPOSITORY-anchored root escalation to the captain pages through the
      push channel only (ADR-151 D10, #5769).** The HTTP send (every watch
      escalation) and a successful hold-delay escalation call the same
      `notifyRootEscalationPage`, whose run-less branch
      (`pageRepositoryEscalation`) resolves the sitting captain and pages every
      configured push sink through the run-less `RepositoryPager`, then records
      ONE `crew_escalation_page` row on the account's global chain: `paged`,
      `claim_failed`, `queue_full`, `vacant`, `unavailable` or `no_channel`.
      It is NOT an issue-comment surface: a repository anchor has no issue
      thread, so the GitHub comment channel pages nothing and a GitHub-only
      deployment records `no_channel`. Sinks are operator-owned and
      deployment-scoped; per-captain routing is a follow-up (#6205).
    - Neither kind is RESOLVABLE: `pageEventResolved` returns false for both, so
      a later approval or fix-up never records-and-skips a crew-escalation page.
      Only a reviewer-reject page, the #5308 acceptance dispatch page, the
      two #5497 stall-watch pages, the #5562 driver-act page and the ADR-152
      merge-base overdue page are resolvable.
  - **`acceptance_scenarios_not_pushed` (#5307) is CHAIN-ONLY.**
    `server/pullrequest.go` `recordAcceptanceScenariosNotPushed` appends it on
    the acceptance runner's signed NON-push persist report
    `{persist_outcome, push_attempted, reason, branch, auth_method,
    attempt_sequence, report_key}`, one row per attempt. It has no Notifier
    method, no `activityCategories` entry and no page-class projection, and it
    triggers no anchor rebuild: no issue-comment surface renders it. It is
    WITHHELD from run-bound reads (`withholdScopeOverlapFromRunBound`, an
    interim ADR-106 entry) because its `reason` is untrusted runner-reported
    text (agent-choosable file names and git stderr, stripped, redacted and
    bounded). The operator reads it through `fishhawk_list_audit`, and the
    `fishhawk_await_stage` acceptance verdict hold reads it.
  - **Acceptance scenario-corpus reports (E72.4, #3328)** — two kinds written
    by `server/pullrequest.go` on the acceptance runner's post-verdict report,
    each followed by an anchor rebuild (no new comment surface, no page-class
    ping) — `notifyStatusUpdate` for the audit-only push, `notifyOperatorVisible`
    (the #3406 intent marker, see "Writer-side intent contract" below) for the
    rendered drop. `acceptance_scenarios_pushed` stays
    audit-only — `activityCategories` does not admit it, so the rebuild
    renders no line for it; `acceptance_scenario_retirement_dropped` is
    admitted (#3392, see below) and DOES render on the anchor/status comment
    timeline:
    `acceptance_scenarios_pushed` `{branch, head_sha, base_sha, scenario_ids,
    scenario_count, retired: [{id, reason, run_id, pr, retired_at}]}` — the
    scenario-corpus commit counts as run lineage. It sets the ordinary Check Run
    target until a later eligible report supersedes it by audit sequence. It
    neither transitions the stage nor reopens the dispatch-bound verdict.
    The other report is `acceptance_scenario_retirement_dropped`
    `{retired: [...full entries], scenario_ids, reason}` — an APPROVED
    `retire_scenario` the runner could not persist (it exited after the prompt
    fetch on a path that pushed no ledger commit: `persist_failed`,
    `persist_refused`, `no_run_branch`, a pre-spawn guard, a verdict validation
    failure, and — since #3396 — `fetch_prompt_failed`: the wire delivered the
    retirements but the prompt temp file could not be created/written). The
    SAME category has a SECOND writer since #3396: the dispatch prompt path
    (`server/prompt.go` `recordAcceptanceRetirementsUnserved`) appends it with
    reason `approval_chain_unreadable` and an EMPTY `retired` list (the
    approval-chain read that would name the entries is the one that failed;
    an `error` field carries the read error), idempotent per stage+reason,
    actor `system`, with NO `notifyStatusUpdate` refresh and never from the
    preview render. The ship-path validator's non-empty-`retired` rule applies
    to the RUNNER report, not to this row. And a THIRD writer since #3389:
    the run-CANCEL sinks (`server/acceptance_retirement_cancel.go`
    `recordAcceptanceRetirementsDroppedOnCancel`, called from
    `handleCancelRun`, both budget tripwires in `trace.go`, and
    `orchestrator.completeRun`'s cancelled resolution via the
    `RunCancelledObserver` seam) append it with reason
    `run_cancelled_before_acceptance`, the FULL approved `retired` entries +
    `scenario_ids`, and a `cancel_source` naming the sink — `operator_cancel`,
    `run_budget_exceeded`, `stage_budget_exceeded`, or `stage_cancelled` (a PR
    closed without merge) — plus `acceptance_stage_state` (or
    `acceptance_stage_absent: true` when the row had to land on the plan
    stage), ONLY when the acceptance stage is still `pending` /
    `awaiting_host_dispatch` / `dispatched` (a `running` or terminal stage
    means the runner fetched the retirements and owns the report). Idempotent
    per stage+reason, actor `system`, and — UNLIKE the #3396 writer — followed
    by a `notifyOperatorVisible` refresh (#3406), so the drop renders on the
    anchor at cancel time. Its own chain-read failure mirrors #3396 (`retired: []` + an
    `error` field). **The anchor / status comment is a
    LIVE surface for the drop (#3392):** `status_template.go`'s
    `activityCategories` admits `acceptance_scenario_retirement_dropped`, and
    `renderActivityLine` dispatches it to `renderAcceptanceRetirementDroppedLine`,
    which renders data-drivenly as "Acceptance scenario retirement dropped
    (`<reason>`): `<N>` scenario(s) still replayed — `<id>` (`<reason>`); …" —
    EVERY dropped scenario id renders UNCONDITIONALLY (never truncated; the
    count is bounded by the run's approved `retire_scenario` set), each reason
    clause is `oneLine`-capped (200 bytes, visible `...` marker — the same cap
    every other reason clause on this timeline uses) so a handful of long
    reasons can never blow the anchor's body-size ladder and drop the WHOLE
    timeline, and the row is **retained** (not informational) under the
    anchor's 12-row cap. The `notifyOperatorVisible` refresh from the
    runner-reported writer and the #3389 cancel writer rebuild the anchor
    immediately; the empty-`retired` #3396 second writer emits no refresh of
    its own, so that row surfaces on the anchor's NEXT rebuild, rendering an honest "no scenario entries on the
    record — read the run's audit chain" clause (never "0 scenarios", which
    would read as nothing dropped). No `@`-mention, matching the rest of this
    timeline. A completeness gate
    (`backend/internal/issuecomment/activity_categories_completeness_test.go`)
    now pins `activityCategories` ↔ `renderActivityLine` parity in both
    directions; the writer-side half — that the server writer's INTENT for the
    anchor is bound to that registry — is the #3406 gate described under
    "Writer-side intent contract" below, which is what would have caught this
    category's original omission. A
    third kind, `acceptance_scenario_regression` `{scenario_id, origin_pr?,
    origin_issue, origin_run_id, path, origin_unresolved?, observed, expected,
    repro_handle}`, is written by `server/acceptance.go` per FAILED replayed
    scenario row and reaches the operator through triage, not through its
    own comment: when a failed plan criterion accompanies it, the class-1
    route (a synthesized concern naming `PR #<origin_pr>` or `(originating PR
    unknown)`); when the scenario rows are the ONLY failed rows, a class-4
    `paged` triage decision keyed on the failed scenario ids (#4873), which
    the operator arbitrates or routes as a manual fix-up.
  - **Acceptance triage decision (E31.8, #1536)** — `acceptance_triage_decided`.
    A failed acceptance verdict was triaged (`server/acceptance.go::triageAcceptanceFailure`)
    and the disposition needs a human — the paged variants only (`paged`,
    `rerun_budget_exhausted`, `fixup_unavailable_paged`, `retry_unavailable_paged`,
    `unsettled_paged`, `externally_unvalidatable_paged` — the class-5 all-skip
    externally-unvalidatable terminal page, #1671 — and `rollback_offered`, the
    E35.3 / #1600 operator-gated post-deploy rollback offer, which the backend
    never auto-fires; the ping names only the class and disposition and never
    renders the payload's pipeline-supplied `rollback_offer.rollback_handle`). The auto-routed dispositions (`fixup_dispatched`,
    `retry_dispatched`) stay **edit-only** — the fixup/retry surfaces already
    render, so a ping there would double-notify. The paged variants are
    otherwise silent on anchor edits, so they get a page-class ping: "🔎
    Acceptance triage — class-`<class>`: `<disposition>` — your decision is
    needed." (`ping.go::acceptanceTriageNeedsHuman` gates the ping on the
    disposition; a malformed/empty payload fires none). Deduped on the
    `acceptance_triage_decided` `Sequence`.
  - **Campaign gate hand-off (E25.7, #1446)** — `campaign_gate_paged`. The
    campaign auto-driver REFUSED a must_page_human gate (reviewer_reject /
    requirement_arbitration), paused the affected issue, and handed the gate to
    a human. The run-chained `campaign_gate_paged` entry is otherwise silent on
    anchor edits, so it gets a page-class ping: "🛑 The campaign auto-driver
    paused this issue and needs you: <gate/decision>." (the gate phrase is read
    from the `page_event` field; an unknown/absent value degrades to "a gate
    decision"). Deduped on the `campaign_gate_paged` `Sequence`.

  Each ping records its source audit `Sequence` so a re-render never
  double-pings.

  **Captain addressing (E76.3 / #3766, ADR-083 rule 6).** When
  `issuecomment.Deps.Captain` is wired (`server.New` wires it whenever
  `Config.CaptainStore` is), `firePings` resolves the repository's current
  captain ONCE per invocation — lazily, at the first comment it actually posts,
  with the RUN's account id (never request identity on ctx) — and composes the
  address at body-assembly time (`addressPing`), so the dedup key, the
  source-`Sequence` gate, the resolved-reject skip and the
  `anchor_ping_posted` payload are unchanged. Three bases:
  - **`captain`** — the body is prefixed `Captain <address>: `. The address is an
    ACTIVE forge mention (`@<login>`) only when the captain's subject is
    identity-verified, its provider prefix IS the run's comment family
    (`github:` on a GitHub run, `gitlab:` on a GitLab run), and the remainder
    passes `validApproverLogin` (the #751 stop-the-ping filter); every other
    subject (a static `brett@local-mcp`, a cross-family identity) renders in a
    sanitized code span and never pings (`renderCaptainAddress`).
  - **`vacant`** — today's body plus "_This repository has no captain, so this
    page is unaddressed._" The vacancy is stated, never implied.
  - **`unavailable`** (store not wired, or the read failed) — exactly today's
    unaddressed body. An unreadable record is never asserted as a vacancy.
  A nil resolver posts today's body byte-for-byte.

  **Immediate dispatch (#1786).** Historically page-class pings only fired
  from `NotifyStatusUpdateForRun`, so they were batched to the NEXT stage
  transition — a reviewer-reject page could arrive minutes late (riding the
  operator's own fixup/approve transition). A pings-only sibling
  `NotifyPageClassForRun` (no anchor / PR-comment / PR-review rebuild) is now
  invoked directly at each currently-batched page-class append site
  (`server`: `plan.go` plan-review reject, `trace.go` implement-review reject,
  `scope_amendment.go` request, `acceptance.go` paged triage and the #5308 fix-up
  re-open page) so the page
  posts within the event's own transaction window. It shares `firePings` with
  the per-transition path, so the source-`Sequence` dedup makes the extra call
  idempotent — a ping recorded under either path never re-fires under the
  other.
- The reaction-polling worker (#360) is a *read-side* concern that reads the
  anchor comment rather than writing new surfaces; it records observed
  reactions under the separate `plan_reaction_observed` audit category and
  forwards approval-shaped reactions through the same handler the typed-reply
  path uses. It resolves the comment to poll from the anchor's
  `status_comment_posted` id (not the deleted `plan_full`/`plan_updated`
  rows), and — because the anchor exists from run creation, before any plan —
  it gates the approval cutoff on plan EXISTENCE (the first `plan_generated`
  timestamp), dropping any reaction placed before the plan as a non-approval
  (binding condition 2). Not a surface in its own right.
- `PlanStatusFooterForAuditPayload` and its approver-identity rendering
  (#751 / #1053) survive as a shared helper the server's approval seam still
  asserts against; the three-form identity convention (valid GitHub login →
  `@<login>`; operator-agent token subject → "the operator agent
  (`<subject>`, delegated: `<rule>`)"; any other non-login subject → verbatim
  in a sanitized code span; "an approver" only for empty/"anonymous") is
  unchanged.
- **Captain on the living anchor (E76.3 / #3766, ADR-083 rules 4-5).** With
  `issuecomment.Deps.Captain` wired, `NotifyStatusUpdateForRun` resolves the
  captain once (shared with the pings that follow) into
  `AnchorInput.Captain`. A seated captain adds "; captain is `<subject>`" to
  every timeline approve line whose approver is a human other than the captain
  (agent/delegated approvals and the captain's own approval carry no note;
  the approval stays valid and counted). A vacant seat adds "_This repository
  has no captain._" under the header. An unavailable read (or no resolver)
  renders the anchor exactly as before. The captain is ALWAYS a code span on
  the anchor, never a mention — the anchor is re-edited on every transition
  and must never re-ping.
- The living anchor is the *only* surface that follows a run end-to-end;
  everything else is event-scoped. A plan rejection that spawns a new run
  gets its own anchor on the new run.
- The run-rejected surface (`NotifyRunRejected`, #599) is *runless*: the
  dispatcher's plan-review wiring guard (#577) fires before `CreateRun`, so
  there is no run row to scope a comment to. Like the slash-command reply it
  takes explicit issue coordinates (repo, installation, issue number) +
  the offending workflow_id / stage rather than a run UUID, and writes no
  notifier-level audit row — the canonical machine record is the dispatcher's
  `run_rejected_misconfigured` global-chain entry.
- The run-not-applicable surface (`NotifyRunNotApplicable`, E53.10 / #2361) is
  *runless* the same way: the dispatcher's `applies_to` admission gate refuses
  before `CreateRun` when the workflow's routing declaration does not accept the
  change, so there is no run row. It takes explicit issue coordinates + the
  workflow_id + the pre-rendered rejection message (the shared `appliesto`
  renderer's output, embedded verbatim so a webhook refusal reads identically to
  an API one) rather than a run UUID, writes no notifier-level audit row — the
  canonical machine record is the dispatcher's `run_rejected_applies_to`
  global-chain entry, the SAME category the `POST /v0/runs` seam writes so one
  audit query covers both — and the comment never advertises `applies_to_override`
  (a webhook trigger carries no way to pass one).
- The typed-reply approval path (`+1` / `lgtm` per E17.4) does NOT post its
  own slash reply (`silent=true`) — the user's typed reply *is* the
  acknowledgment. The plan-on-issue comment edit covers the broadcast.
- **The four cases where the slash-command reply surface deliberately posts
  NOTHING at all**, all refusals on the typed-reply (`silent=true`) channel
  before `Submit`, because a passer-by `+1` should not draw an unsolicited bot
  comment: (1) an over-cap approve comment (E67.24 / #2621; #2583 — the
  comment would become a binding approval condition, so it must not be
  silently truncated), payload `reason:"over_cap_approve_comment"`; (2) the
  ADR-123 D4 channel refusal (#4755) — comment approve/reject on a
  workflow-v2 gate, on a v0/v1 approval gate not on the legacy `approvers`
  path (#5300), or on a gate whose approval rules cannot be verified —
  payload `reason:"comment_channel_refused"` with `cause` ∈
  `workflow_v2_gate` / `spec_unreadable` / `role_resolver_unconfigured` /
  `approvals_predicate_gate` / `role_resolution_failed` (plus `spec_major`
  except on `spec_unreadable`); (3) the #5392 decomposition / split_proposal
  exclusivity refusal of a plan-stage approve — the plan's newest
  `standard_v1` artifact carries both a decomposition and a split_proposal,
  or the check cannot verify the plan (fail-closed) — payload
  `reason:"plan_exclusivity"` with `cause` ∈ `carries_both` /
  `artifact_store_unconfigured` / `artifact_read_failed` /
  `plan_artifact_undecodable` / `no_plan_artifact` (plus `sub_plan_count`
  and `split_phase_count` on `carries_both`, which also appends a
  `plan_decomposition_with_split_proposal` row with `channel:"issue_comment"`);
  (4) a plan-stage approve for which the server cannot tell which plan was
  read, or whose plan was replaced meanwhile — payload
  `reason:"plan_binding"` with `cause` ∈ `plan_changed` /
  `plan_artifact_id_required` / `plan_binding_unverifiable` /
  `invalid_state_transition` (the stage is not waiting for a decision).
  The standing-in machine record for all four is the `approval_comment_refused`
  audit category (`Server.writeApprovalCommentRefusedAudit`, also written on
  the non-silent slash variant with `silent:false`, which additionally posts
  the refusal reply) — so the drop is visible in the run record even though
  no comment exists to point at. A trace, not a response: the suppression is
  intentional and stays. A reaction approval forwarded by the
  `reactionpoller` is not silent, so its channel refusal draws one reply.
- The review-lifecycle audit categories — `plan_reviewed` /
  `implement_reviewed` (terminal verdicts), `plan_review_skipped` /
  `implement_review_skipped` (degraded gate), `plan_review_started` /
  `implement_review_started` (the #600 dispatch proxy emitted only when
  `reviewers.agent>0` AND a `PlanReviewer` is wired), and `plan_review_failed` /
  `implement_review_failed` (the #664 terminal entry written when a wired
  reviewer errors or times out) — are audit inputs. Starts set the summary
  floor. Decoded reviews supply public metadata, implement verdicts can
  trigger advisory PR reviews and rejects can page the operator. Persona
  skips and failures appear inline. The raw rows stay in the audit log.
  `fishhawk_get_run_status`, `fishhawk_get_plan` and `fishhawk_await_review`
  still derive review state from these rows, including terminal failures.
- The reviewer-capability audit kinds (#1495) — `reviewer_capability_unavailable`
  (global-chain, written by `handleCreateRun` when a spec-declared reviewer's
  provider is unavailable on the deployment but a backend IS wired, so the run
  degrades and proceeds instead of hard-failing) and the capability-framed
  `plan_review_skipped` / `implement_review_skipped` **reason** `reviewer_unavailable`
  (the runtime degradation point, carrying `provider` + `optional`) trigger
  no separate comment. Only a persona skip can show the reason slug in the
  review summary. The coarse no-backend-at-all gate still emits
  `run_rejected_misconfigured` and a comment via `NotifyRunRejected`.
- The gate precedent audit kind — `precedent_surfaced` (E75.4 / #3732,
  ADR-082 decision (c)), written by `server/gate_precedent.go` when a
  captain-facing read surface (the gate view or the single-run read) first
  shows a precedent block for an open human gate, de-duplicated by fingerprint
  + stage — is an **internal audit kind, not an issue-comment surface**. It is
  deliberately NOT in `activityCategories`: it fires at every gate open, and an
  activity line per gate would be thread noise. It surfaces on the thread ONLY
  inside the living anchor's droppable gate precedent section (see "Gate
  precedent section" above). Nothing in `issuecomment` posts a comment for it.
- The divergence audit kinds — `precedent_divergence` and
  `precedent_divergence_answered` (E75.5 / #3733, ADR-082 decision (d) and rule
  5). `precedent_divergence` is written by `server/gate_divergence.go` when a
  captain's concern waive, concern defer or plan reject went against clear
  precedent (shipped disabled; nothing is written unless
  `FISHHAWKD_PRECEDENT_DIVERGENCE_ENABLED` is set); `precedent_divergence_answered`
  records the captain's `one_off` / `doctrine_change` answer to it. Both are
  **internal audit kinds, not issue-comment surfaces**, following
  `precedent_surfaced`: the question is captain-facing at the gate, and posting
  it would put one captain's decision-quality prompt on the public thread. Neither
  is in `activityCategories`, there is no Notifier method, and nothing in
  `issuecomment` posts a comment for either.
- The local auto-driver attribution audit kind — `run_auto_driven` (#1700),
  written by the auto-drive endpoints (`server/autodrive_http.go`) when the
  local `fishhawk_drive_run` verb walks a run one mechanical step under ADR-040
  delegation — is an **internal, driver-attribution audit kind, not an
  issue-comment surface**. Nothing in `issuecomment` posts it. It carries two
  act shapes via an `act` discriminator: `act:"gate"` `{action:
  approve|route_fixup|retry|merge, source: run_auto_drive_endpoint, note}` for a
  delegated gate action, and `act:"dispatch"` `{action: dispatch_stage, stage:
  plan|implement|acceptance|fixup_redispatch, source: fishhawk_drive_run, note}`
  for a driver stage dispatch (recorded BEFORE the host-spawn). **It is the
  SUPPLEMENTARY driver-attribution record, NOT the authoritative delegation
  record**: the delegated action's OWN audit row (`approval_submitted` with its
  delegated rule, `stage_fixup_triggered`, `stage_retried`, …) is written
  transactionally by the action path and remains the authoritative record of
  the delegation. Listed here so a reader grepping for auto-driver audit kinds
  sees it is a non-comment, supplementary surface (the campaign sibling
  `campaign_gate_paged` above IS a hand-off surface; this one is not).
- The delegation shadow stamp audit kind — `delegation_shadow_evaluated`
  (ADR-085 rule 4 / E82.1 / #3778), written by `server/delegation_shadow.go`
  (actor `system`) after a HUMAN's fresh decision on a delegable class
  (approve/reject at a gate — the HTTP handler AND the issue slash-command /
  `+1` channel — route a fix-up, waive one or several concerns, retry a stage,
  record a merge verdict) — is an **internal, record-only audit kind, not an
  issue-comment surface, and must NEVER be added to `activityCategories`**. It
  records what delegation WOULD have done on the pre-decision state (`verdict`
  met | unmet | not_delegable | unevaluable, the class's resolved mode, the
  escalation stratum, the human's actual decision); ADR-085 requires it never
  be RENDERED to the deciding human, so posting it to the thread would anchor
  the very decision it measures. Its writer never calls
  `notifyStatusUpdate` / `notifyOperatorVisible`. Contract:
  `backend/internal/server/README.md` § "Delegation shadow stamp".
- The plan-approval completion-gate backstop audit kind —
  `plan_review_backstop_elapsed` (ADR-036 / #875), written by the approval
  handler (`server/approvals.go::checkPlanReviewSettled`) when a plan-stage
  approve is allowed because the hard backstop (`ReviewBudget.Cap` ×
  configured agents, measured from the round's latest `plan_review_started`,
  or from the time the plan was stored when that row is missing) elapsed before the configured agent reviews all reached a terminal state —
  is an **internal, degrade-record audit kind, not an issue-comment
  surface**. Nothing in `issuecomment` posts it to the issue thread. Payload:
  `{stage_id, configured_agents, landed_terminal, started_at,
  elapsed_seconds}`. It exists so a reviewer that dies emitting no terminal
  verdict can never strand the gate, and so the degrade is auditable.
- The implement-review / merge completion-gate backstop audit kind —
  `implement_review_backstop_elapsed` (ADR-036 / #876), written by the
  merge-resolution path
  (`server/pullrequest_review_events.go::checkImplementReviewSettled`) when a
  merge is allowed to resolve the review stage to `succeeded` because the hard
  backstop (`ReviewBudget.Cap` × configured agents, measured from the earliest
  `implement_review_started`) elapsed before the configured agent implement
  reviews all reached a terminal state — is an **internal, degrade-record audit
  kind, not an issue-comment surface**. Nothing in `issuecomment` posts it to
  the issue thread. Payload: `{stage_id, configured_agents, landed_terminal,
  started_at, elapsed_seconds}`. It is the merge-gate twin of
  `plan_review_backstop_elapsed`: it exists so a reviewer that dies emitting no
  terminal verdict can never strand a merge resolution, and so the degrade is
  auditable.
- The merge-supersede audit kind — `stage_superseded_by_merge` (E64.2 / #3083),
  written by the shared merge-supersede sweep
  (`server/merge_supersede.go::supersedeParkedStagesOnMerge`) once per stage a
  merge terminalized as `superseded`, from BOTH writers (the automatic merged
  path and `POST /v0/runs/{run_id}/reconcile-merge`) — is an **internal,
  fact-record audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread; the run's sticky status comment
  already reflects the stage's new state through the shared `stageStateIcon`
  glyph. Payload: `{run_id, stage_id, stage_type, from_state, reason}`, where
  `reason` is `merge_observed` | `operator_reconcile` |
  `operator_reconcile_stranded` | `repair`; an `operator_reconcile_stranded` row
  (reconcile-merge's opt-in `supersede_stranded` arm, #4222) also carries
  `last_activity_at` and `idle_threshold_seconds`. It is the
  durable record of WHY a run completed around a stage that never executed —
  the honesty the state exists for, since the pre-existing escape hatches
  recorded `failed` (work never attempted) or `cancelled` (a change that
  shipped). The entry is appended ONLY AFTER the compare-and-swap that moved the
  stage succeeded, so a refused sweep leaves a MISSING row rather than a false
  one; the reconcile endpoint's `repair` reason is what closes that window from
  the other side.
- The merge-observation audit kind — `merge_observation_recorded` (E64.32 /
  #3136), written by the operator recovery verb
  (`server/merge_observation.go::handleRecordMergeObservation`, POST
  `/v0/runs/{run_id}/record-merge-observation`) once per invocation that read
  the run's pull request off the FORGE and found it merged — is an **internal,
  fact-record audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread, and it has no Notifier method;
  the merge itself is already announced through the existing `pr_merged` /
  `post_merge_observed` path and the run's sticky status comment. Payload:
  `{run_id, pull_request_url, pull_request_number, merge_commit_sha, merged_at,
  observed_at, reconciled_after_the_fact, credential_source,
  pull_request_url_source}` (the last two since #4222: `run` |
  `repository_installation`, and `run_row` | `pull_request_opened_audit`),
  appended with `actor_kind` **user**
  (or `agent` for an operator-role subject) — an operator-invoked observation,
  never a system one, which is a second signal alongside the category that the
  fact was learned by hand rather than seen live.

  It is the OBSERVE half of the #3083 recovery pair and is DELIBERATELY DISTINCT
  from `pr_merged` rather than a synthetic `pr_merged` row: `pr_merged` carries
  a live-observation timestamp that the latency and cost surfaces already read
  as "when Fishhawk knew", so back-dating one would corrupt those series and lie
  about how the merge was learned. Recording `merged_at` (when the merge
  happened, from the forge) alongside `observed_at` (when Fishhawk learned it)
  lets a reader see the gap with nothing back-dated. `reconcile-merge` reads it
  as a third qualifying evidence category alongside `pr_merged` /
  `post_merge_observed`; the settling verb still reads only the chain and never
  re-observes the forge.
- The plan-gate scope pre-check audit kind — `plan_scope_precheck` (#658),
  written by the plan upload handler (`server/scope_precheck.go::runScopePrecheck`)
  immediately after `plan_generated` and before plan review — is an **internal,
  advisory audit kind, not an issue-comment surface**. Nothing in `issuecomment`
  posts it to the issue thread. It evaluates the uploaded plan's `scope.files`
  against the run's implement-stage path constraints (`forbidden_paths` /
  `allowed_paths` / `max_files_changed`; `required_outcomes` is deliberately
  excluded — see the handler) using the same `backend/internal/policy` matcher as
  the post-implement gate, with payload `{workflow_id, implement_stage_id,
  violations, scanned_files}`. It is advisory + fail-open — a missing/unparseable
  spec or a workflow with no implement stage writes no entry and never blocks the
  upload — and is written even on a clean scope (empty `violations`) so a reader
  can distinguish "checked and clean" from "never checked". Read back by the MCP
  surface (`fishhawk_get_plan` `scope_precheck`, newest entry wins) so an operator
  sees a "scope hits forbidden_paths — wrong workflow?" advisory before approving.
  Listed here only so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.
- The plan-gate acceptance pre-check audit kind — `plan_acceptance_precheck`
  (#1533, ADR-049 decision #4), written by the plan upload handler
  (`server/acceptance_precheck.go::runAcceptancePrecheck`) between
  `plan_scope_regression` and plan review — is an **internal, advisory audit
  kind, not an issue-comment surface**. Nothing in `issuecomment` posts it to
  the issue thread. It runs **only when the run's workflow configures an
  acceptance stage** (stage-conditional off-switch), decodes
  `verification.acceptance_criteria` from the raw plan body (NOT `plan.Parse`,
  so a duplicate-id plan is flagged rather than fail-open), and evaluates the
  deterministic rules `no_blocking_criterion` (no effectively-blocking
  criterion and no `verification.out_of_scope` justification),
  `missing_source_ref` (explicit criterion without `source_ref`),
  `missing_rationale` (inferred criterion without `rationale`), `empty_id`, and
  `duplicate_id`, with payload `{workflow_id, acceptance_stage_id, findings,
  criteria_count, blocking_count, out_of_scope_count}`. Advisory + fail-open —
  nil repos, a missing/unparseable spec, no acceptance stage, or an unmarshal
  error writes no entry and never blocks the upload — and written even when
  clean (empty `findings`) so a reader can distinguish "checked and clean" from
  "never checked". Threaded into the plan-review prompt's gate-evidence section
  as a machine-verified finding. Listed here only so a future reader grepping
  the audit categories doesn't mistake it for a comment surface.
- The plan-gate test-sweep audit kind — `plan_test_sweep` (#942), written by
  the plan upload handler (`server/test_sweep.go::runTestSweep`) immediately
  after `plan_surface_sweep` and before plan review — is an **internal,
  advisory audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread. It consults the repository
  tree via the GitHub Contents API (default-branch HEAD) and flags EXISTING
  test files the plan omitted — a stem-sibling test of a scoped production
  `.go` file (`stem_sibling`), existing tests in a package where the plan
  creates a new test file (`new_test_in_tested_package`, capped at 10 names
  + `omitted_count`), or a path-trigger rule's pinned test
  (`migration_walk`: a scoped `migrations/*.sql` requires
  `backend/internal/postgres/postgres_test.go`, scope-set only, #1031). A
  fourth rule id, `generated_surface` (#3203), flags a scoped CANONICAL
  source whose DERIVED files are absent from scope.files — a generated site
  Reference region or an embedded schema/preset/fixture mirror — and is the
  one rule whose `missing_tests` are not test files. Payload
  `{findings, scanned_files, listed_dirs}`; each finding carries the
  optional `generator` field naming the command that rewrites those derived
  files (`scripts/gen-site-reference` or `scripts/sync-schemas`), omitted on
  the three test-file rules.
  Advisory + fail-open (nil GitHub client, nil installation, every listing
  failing → no entry, never a block) and written even on a clean sweep
  (empty `findings`) so a reader can distinguish "checked and clean" from
  "never checked". Read back by the MCP surface (`fishhawk_get_plan`
  `test_sweep`, newest entry wins) and rendered into the plan-review
  prompt's gate-evidence section as a reviewer-judged advisory. Listed here
  only so a future reader grepping the audit categories doesn't mistake it
  for a comment surface.
- The plan-gate generated-surface REFUSAL audit kind —
  `plan_generated_surface_retry` (#3437), written by the plan upload handler
  (`server/generated_surface_gate.go::tryGeneratedSurfaceRetry`) when it
  refuses a plan scoping a canonical source without its generated
  derivative(s) — is an **internal, system-actor audit kind, not an
  issue-comment surface**. Nothing in `issuecomment` posts it to the issue
  thread. It is the DETERMINISTIC counterpart to the advisory
  `plan_test_sweep` `generated_surface` finding: re-derived scope-set-only
  (independent of the GitHub Contents API), it re-opens and re-dispatches the
  plan stage ONCE with the missing derivatives fed back. It is BOTH the
  one-shot budget counter (`maxPlanGeneratedSurfaceRetries = 1`, counted
  atomically) and the feedback source the corrective re-dispatch's binding
  `### Generated-surface scope restoration` prompt section reads back. Payload
  `{run_id, stage_id, attempt, findings:[{trigger_path, missing_tests,
  generator, sub_plan_title}], required_scope_files}`. Fails closed on budget
  exhaustion / any error (degrading to the advisory review path, never a
  terminal fail). Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface.
- The plan-gate warnings audit kind — `plan_warnings` (#1684), written by
  the plan upload handler (`server/plan_warnings.go::runPlanWarnings`)
  immediately after `plan_test_sweep` and before plan review — is an
  **internal, advisory audit kind, not an issue-comment surface**. Nothing
  in `issuecomment` posts it to the issue thread. It gives
  `plan.Warnings()` (previously unit-tested but uncalled in production) its
  first production caller: notably a multi-slice decomposition where every
  sub-plan omits `depends_on` (the shape that wedged #1551's first
  attempt), plus a sub-plan runtime-sum compression signal, an
  expensive-test-strategy-vs-budget signal, the count-derived over-cap
  advisory (#2053), and the NEAR-cap advisory (#2492) — the plan's scope
  lands within a few files of the implement `max_files_changed` cap, naming
  the remaining headroom (more emphatically for a decomposed plan) — and,
  the new-architectural-decision advisory (E78.4 / #3748) when the plan
  declares `new_architectural_decision`, and, appended last, the PARTIAL
  DELIVERY advisory (E83.52 / #4085) when the plan declares `delivery: partial`
  — naming the remaining scope and stating that the run "is NOT meant to
  close the triggering issue" (it does not promise the issue stays open; see
  the named residuals in `backend/internal/server/README.md` § Partial
  delivery) — with payload `{warnings}`.
  Advisory + fail-open (an unparseable plan or an audit-append failure
  writes no entry and never blocks the upload) and — the one divergence
  from the sibling plan-gate sweeps — written ONLY when `Warnings()`
  returns at least one string; a warning-free plan gets no entry (there is
  no actionable "never checked" state for this advisory, and writing
  always would break the pre-existing warning-free happy-path assertion).
  Read back by the MCP surface (`fishhawk_get_plan` `plan_warnings`, newest
  entry wins). Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface.
- The plan-gate cross-run scope-overlap audit kind — `plan_scope_overlap`
  (E83.60 / #4118), written by the plan upload handler
  (`server/scope_overlap.go::recordPlanScopeOverlap`) immediately after
  `plan_warnings` and before plan review — is an **internal, advisory audit
  kind, not an issue-comment surface**. Nothing in `issuecomment` posts it to
  the issue thread and it is not in `activityCategories`. It records which
  OTHER non-terminal runs in the repo and tenant share files with the settling
  plan's effective scope, with payload `{run_id, self_scope_resolved,
  overlaps:[{run_id, issue_ref, decomposed_from, stage, stage_state, paths,
  class, updated_at, pr_state, stale_reason}], scanned_runs, unscoped_runs,
  truncated, stage_id}`. Each entry's `class` is `code`, `docs_only` or
  `stale` and `pr_state` is `open`, `merged`, `closed`, `none` or `unknown`
  (#5584); `stale_reason` (`pr_merged`, `pr_closed`, `parent_pr_merged`,
  `parent_pr_closed` or `idle`) is absent when no stale evidence exists and
  may accompany class `docs_only`. Like `plan_warnings` it
  is advisory + fail-open and written ONLY when an overlap exists — a clean
  check writes no entry, so the live `GET /v0/runs/{run_id}/scope-overlap`
  (not the audit log) answers "checked and clean". The row is the snapshot the
  plan saw when it settled; the live surfaces recompute on every read. Listed
  here only so a future reader grepping the audit categories doesn't mistake
  it for a comment surface.
- The on-approval split-child-filing completion audit kind —
  `split_children_filed` (#2057, E50.5), written by the approval hook
  (`server/split_filing.go::fileSplitProposalChildren` via
  `finishApprovalAdvance`) — is an **internal, system-actor audit kind, not an
  issue-comment surface** (the parent acceptance-carrier COMMENT it posts IS a
  surface — the table row above — but this audit entry is a read/dedup record).
  Nothing in `issuecomment` posts it. It is emitted ONCE per run, only when EVERY
  phased child of an approved `split_proposal` is durably filed (a partial run
  leaves per-phase `work_item_filed` resume markers and NO completion marker, so
  the operator resume verb `POST /v0/runs/{run_id}/split-filing/resume` files
  only the un-filed ordinals; a missing completion marker is not proof that a
  filing is still running, #3925), with a `system` actor and
  payload `{contract_classification (delete-only|governed-exception), children:
  [{phase_index, title, number, url, is_contract}], contract_child_number,
  deferral_issue (#2062), cap_exception?: {spec_diff, pr_body}}`. The
  `cap_exception` draft (present only for a governed-exception contract phase) is
  operator-authored + admin-merged and rides this payload ONLY — it is never
  written to `.fishhawk/**` (agent-forbidden). Read back by the MCP surface
  (`fishhawk_get_plan` `split_filing`, newest entry wins) and the completion
  marker doubles as the hook's idempotency dedup. Listed here so a future reader
  grepping the audit categories doesn't mistake it for a comment surface.
- The on-approval split-filing REFUSAL audit kind — `split_filing_refused`
  (#2412, E32.44), written by the same approval hook
  (`server/split_filing.go::refuseSplitFilingOverCapPhase`) — is an **internal,
  system-actor audit kind, not an issue-comment surface** (the parent refusal
  COMMENT it posts IS a surface — the table row above). It is emitted ONCE per run
  when the hook DECLINES to file any children because a `split_proposal` phase's
  own declared `scope.files` count exceeds the resolved implement
  `max_files_changed` cap (an over-cap phase would itself fail the implement cap,
  #2410), with a `system` actor and payload `{reason, cap, phases: [{index, title,
  declared_count}]}`. It is mutually exclusive with `split_children_filed` (a
  refusal files zero children and writes no completion marker), doubles as the
  refusal dedup record (a re-approval of a still-over-cap proposal no-ops), and is
  read back by the MCP surface (`fishhawk_get_plan` `split_filing.refused`, newest
  entry wins). Listed here so a future reader grepping the audit categories
  doesn't mistake it for a comment surface.
- The operator-scope-undelivered audit kind — `operator_scope_path_undelivered`
  (#1407), written by the implement-review assembly path
  (`trace.go::runImplementReviews`) before any reviewer verdict — is an
  **internal, advisory audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread. It fires when an implement commit
  leaves an OPERATOR-DELIBERATELY-added scope path (an `add_scope_files` path
  folded at plan approval, or an approved mid-stage scope amendment) UNTOUCHED —
  the deterministic detection is untouched-only: a path ABSENT from the
  evaluated committed file set. (A path the commit DID touch but with the wrong
  content is undecidable deterministically and stays a review concern — e.g. the
  E23.9 never-created case is caught here, the E23.10 wrong-content case is a
  review catch.) Payload `{undelivered_paths, undelivered_count,
  operator_added_count, indeterminate, evaluated_against, history_complete,
  incomplete_reason, cumulative_base_sha, head_sha}`. Since #3029 the file set is
  the implement stage's CUMULATIVE committed state (`stage_base..head`, resolved
  by a second forge compare) rather than the current pass's delta — so a grant
  delivered by an EARLIER pass of the same stage is no longer reported
  undelivered. `evaluated_against` is `stage-cumulative` or `this-pass` and
  `history_complete` its boolean twin; when the cumulative state cannot be
  established the entry FAILS CLOSED to the per-pass set with
  `history_complete:false` and a machine `incomplete_reason` (one of
  `push_ledger_unreadable`, `stage_push_ledger_empty`,
  `stage_base_sha_unavailable`, `stage_base_equals_head`,
  `forge_compare_unavailable`, `cumulative_compare_failed`,
  `cumulative_compare_truncated`), and the reviewer wording downgrades with it.
  The check is STAGE-scoped: a grant delivered in a DIFFERENT implement stage
  still fires. Older rows decode with `evaluated_against` empty and
  `history_complete` false, which is the honest reading — they were computed
  per-pass. Advisory + best-effort — a nil `ScopeAmendmentRepo` or
  a `ListByRun` error contributes nothing and never blocks the review, and the
  entry is written only when the undelivered set is non-empty (an all-delivered
  commit keeps the prompt byte-identical and emits no entry). The same set is
  rendered into the implement-review prompt's gate-evidence section as a
  high-priority `operator_scope_path_undelivered` warning. The complementary
  BLOCKING gate for a FULLY-untouched concrete DECLARED scope path is the
  runner's #1151/#1231 scope-completeness park; this signal is the advisory
  pre-review surface for the partial / operator-added case. Listed here only so a
  future reader grepping the audit categories doesn't mistake it for a comment
  surface.
- The implement-review diff-truncation audit kind — `implement_review_diff_truncated`
  (#2875), written by the implement-review assembly path
  (`trace.go::runImplementReviews`) at review dispatch — is an **internal,
  advisory audit kind, not an issue-comment surface**. Nothing in `issuecomment`
  posts it to the issue thread. It fires once per review round when the diff the
  round ACTUALLY reviewed (the fix-up delta on a delta re-review, else the full
  diff) was TRUNCATED before the reviewer saw it: the runner cut the unified patch
  at its 256 KiB cap (`runner_patch_cap`, derived server-side because the runner
  wire carries only the boolean) or the forge capped an oversized compare (the
  forge's `TruncationReason`, `best_effort=true`). Payload `{reason,
  changed_file_count, omitted_file_count, omitted_files (the COMPLETE list, each
  "<path> (<why>)"), omitted_files_residual (how many the capped PROMPT list
  dropped), delta_re_review, best_effort}`. Advisory + best-effort — a nil
  `AuditRepo` or an append error contributes nothing and never blocks the review.
  It is distilled onto `GET /v0/runs/{run_id}/gate-view` as `review_diff_truncated`
  (newest entry wins) so an operator sees, adjacent to the verdict, that a review
  ran on a partial diff — the false-reject class (a reviewer reports a control it
  could not see as ABSENT). Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface.
- The stale-review audit kind — `review_head_mismatch` (#3655), written by the
  success-ship path (`pullrequest.go::recordReviewHeadMismatch`) — is an
  **internal, gate-read audit kind, not an issue-comment surface**, and is
  DELIBERATELY absent from `issuecomment`'s `activityCategories`: it is a signal
  for the operator reading the gate (the open review verdicts describe a change
  the PR does not carry), not run activity to narrate on the issue thread. Since
  #3665 it fires on a CHANGE-SET comparison, not a tree comparison: the newest
  same-stage `implement_review_started` round's recorded `change_id` — a
  `git patch-id --stable` sum over the diff the reviewed commit introduced
  against its OWN parent — differs from the `verified_change_id` the runner
  shipped on its success PR report. The earlier tree comparison false-positived
  on every routine commit-time base advance (the same change re-staged onto a
  different base has a different tree but an identical patch id). Fail-closed to
  silence is correspondingly WIDENED: an empty change id on EITHER side (an older
  runner, a no-verify stage, a held-commit resume, a legacy or pre-#3665 started
  row, an extraction or git degrade) is UNDECIDABLE and records NOTHING, and the
  tree comparison is deliberately not kept as a fallback. Payload `{run_id,
  stage_id, reviewed_tree_sha, pushed_tree_sha, review_round_sequence,
  reviewed_head_sha, pushed_head_sha, reviewed_change_id, pushed_change_id}` —
  the two change ids are the evidence, the trees and heads human coordinates.
  Best-effort — never blocks the ship.
  Listed here so the non-surface choice is a reviewable decision, not an
  omission.
- The fail-open acceptance-release audit kind — `fan_in_verify_unavailable`
  (#4792), written by `orchestrator.recordFanInVerifyUnavailable` when a
  decomposed parent's acceptance stage is RELEASED with no consolidated fan-in
  verify consulted — is an **internal audit kind, not an issue-comment surface**,
  and is DELIBERATELY absent from `issuecomment`'s `activityCategories`: it is a
  signal for the operator reading run status (`fan_in_verify_unavailable` on
  `GET /v0/runs/{run_id}` and a display-only `next_actions` advisory), not run
  activity to narrate on the issue thread. Payload `{reason, detail?,
  acceptance_stage_id, consolidated_branch}`, deduplicated per (acceptance stage,
  reason), best-effort — never blocks the release. Listed here so the non-surface
  choice is a reviewable decision, not an omission.
- The routed-concern not-attempted audit kind — `fixup_concern_unattempted`
  (#2896), written by the implement-review assembly path
  (`trace.go::runImplementReviews`) before any reviewer verdict — is an
  **internal, advisory audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread. It fires on a fix-up pass whose
  routed instruction text NAMES repository files the pass left entirely
  untouched: the backend resolves each routed concern's implicated paths against
  the approved plan's `scope.files` UNION the committed paths, and reports every
  concern whose implicated set is disjoint from the committed set. Payload
  `{routed_count, unattempted_count, undeterminable_count, concerns:[{id,
  position, severity, category, implicated_files}], mentioned_untouched_files}`
  — `position` is the concern's 1-based ROUTING position, captured at routing
  time so an id-less positionally-routed concern is still identifiable, and
  `mentioned_untouched_files` are paths the operator's shared routed text
  (`reason` / `operator_concern`) MENTIONED that cannot be attributed to one
  concern without guessing — a MENTION, not an established obligation: a path
  named only under an explicit negative instruction ("do not touch X") is
  filtered out, but a bare citation is not lexically separable from a
  requirement, so the field name claims only what it can prove. The routing round
  is PINNED to the reviewed delta (the `fixup_pushed` entry for its head SHA), not
  newest-wins, so a multi-pass stage cannot draw a warning naming the wrong round;
  an unpinnable delta across two or more rounds emits nothing. The entry is
  written whenever the pass routed concerns AND
  there is a finding, an untouched named file, or a NON-ZERO
  `undeterminable_count` — that last disjunct so a pass the check could not
  decide at all cannot read as silence. Advisory + best-effort: untouched files
  are evidence a concern was NOT ATTEMPTED and never proof it was not addressed
  (a concern can be resolved by editing a different file, or declined), so it
  never fails, re-opens, or re-budgets the pass; a nil `AuditRepo`, a list error,
  a malformed trigger payload, a rename-indeterminate diff, an empty candidate
  union, or an unpinnable delta each emit nothing. Listed here only so a future
  reader grepping the audit categories doesn't mistake it for a comment surface.
- The approval-conditions-unrecorded audit kind — `approval_conditions_unrecorded`
  (#3400), written by the implement-review assembly path
  (`trace.go::runImplementReviews`) before any reviewer verdict — is an
  **internal, advisory audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it. It fires when the run carries operator approval
  conditions, the round's gate evidence is bundle-derived (so the runner had the
  chance to peek the commit-message sidecar), and that evidence carries no
  `approval_condition_responses` member — the agent's proposed commit message
  had no `Approval conditions:` section. Payload `{head_sha, source_pass}`
  (`source_pass` is `implement` or `fixup`). It is the durable operator signal
  distinguishing an agent that declined a condition WITH a reason from one that
  silently ignored it; the reviewer records ONE low-severity
  `approval_conditions_unrecorded` concern in parallel. Exactly one row per
  review round. EVIDENCE ONLY.
- The routed-reporting-obligation audit kind —
  `fixup_reporting_obligation_undelivered` (#2737), written by the
  implement-review assembly path (`trace.go::runImplementReviews`) before any
  reviewer verdict — is an **internal, advisory audit kind, not an
  issue-comment surface**. Nothing in `issuecomment` posts it to the issue
  thread. It fires when a fix-up pass leaves a routed REPORTING obligation — an
  operator instruction to RECORD something on a report surface, e.g. "record the
  per-deletion counterfactual results in the PR body's `## Notes`" — without a
  valid `met` entry in the fix-up self-report sidecar. Payload
  `{declared_count, undelivered_count, obligations:[{id, source, status,
  text_excerpt}]}`, where `status` is `unreported` (the agent said nothing, or
  its report failed the runner's fail-closed validation), `declined` (it
  answered and honestly declined), or `unsatisfiable` (#2782 — the obligation's
  router declared the `pr_body` target (`instruction_targets`, E83.37 / #4022;
  never inferred from prose), a surface the pass cannot write, so it is recorded even when
  the agent reported `met`, and the reviewer prompt reframes it as a
  routing-surface limitation rather than an agent omission). Advisory +
  best-effort — a nil `AuditRepo`, a
  list error, or a malformed trigger payload contributes nothing and never
  blocks the review, and the entry is written only when the undelivered set is
  non-empty (a pass whose every obligation carries a `met` report keeps the
  prompt byte-identical and emits no entry). The same set is rendered into the
  implement-review prompt's gate-evidence section as a distinct high-priority
  block. EVIDENCE ONLY: it never fails, re-opens, or re-budgets the pass. Listed
  here only so a future reader grepping the audit categories doesn't mistake it
  for a comment surface.
- The paired anchor kind — `fixup_report_obligations_declared` (#2737), written
  by the runner-facing fix-up prompt SERVE (`prompt.go::handleGetStagePrompt` →
  `recordFixupReportObligationsDeclared`) — is likewise an **internal audit kind,
  not an issue-comment surface**. It records WHICH `stage_fixup_triggered` entry
  the served prompt derived its reporting-obligation block from, by audit
  sequence: payload `{trigger_sequence, obligation_ids}`. The implement review
  resolves that exact entry rather than re-selecting the newest one, so a second
  fix-up triggered for the same stage between the serve and the review cannot
  make the review report obligation ids the agent's prompt never named. Written
  only when the served prompt actually renders the block, and never by the SPA
  `prompt-render` preview (a preview must not re-pin a live pass). Best-effort —
  an append failure WARNs, and the consequence is simply that the review emits no
  signal, the fail-safe direction. Listed here only so a future reader grepping
  the audit categories doesn't mistake it for a comment surface.
- The routing-time PR-body advisory kind — `fixup_pr_body_unsatisfiable` (#2782),
  written by `server/fixup.go::recordFixupPRBodyUnsatisfiable` from inside
  `fixupStageAs` on EVERY routing path (the HTTP verb, the in-process campaign
  auto-driver, and acceptance triage) — is likewise an **internal, advisory audit
  kind, not an issue-comment surface**. Nothing in `issuecomment` posts it. It
  records, at ROUTING time (before the review), that a routed instruction was
  declared with the `pr_body` target (`instruction_targets` on the fix-up,
  E83.37 / #4022 — the declaration, never the instruction's prose) — the
  PULL-REQUEST BODY, a surface a fix-up pass has no mechanism to write, since
  the PR body is composed once at PR-open by the first implement attempt and a
  fix-up pass only pushes commits — so the operator learns the instruction is
  structurally unsatisfiable without waiting for the review. Payload `{stage_id,
  obligation_count, obligations:[{id, source, text_excerpt, untrusted?}]}`, the
  same set returned on the fix-up response's optional `pr_body_obligations` field
  (which the MCP verb renders its operator warning from). Written only when the
  set is non-empty (an ordinary pass keeps the payload absent). Advisory +
  best-effort and fail-open — a nil `AuditRepo` or an append error contributes
  nothing and never unwinds the committed fix-up transition or changes the HTTP
  status. EVIDENCE ONLY: it never fails, re-opens, or re-budgets the pass. Listed
  here only so a future reader grepping the audit categories doesn't mistake it
  for a comment surface.
- The cost-accounting audit kind — `cost_recorded` (#649), written by the
  trace upload handler (`trace.go::recordCost`) once per bundle receipt with
  payload `{model, input_tokens, output_tokens, usd, known_model,
  known_usage, pricing_as_of, estimated}`, and by
  `trace.go::recordReviewerCost` once per advisory reviewer invocation with
  the same shape plus `{cached_input_tokens, total_input_tokens, turns,
  source}` (#681/#995/#1010; `input_tokens` is the fresh cache-exclusive
  count, `total_input_tokens` = fresh + cached) — is an **internal audit
  kind, not an issue-comment surface**. Nothing in `issuecomment` posts it
  to the issue thread. It is the canonical per-invocation cost ledger (the
  per-run rollup on `runs.cost_usd_total` is a denormalized read of it);
  listed here only so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.
- The spend-anomaly audit kind — `spend_alert` (#649), written by the trace
  upload handler (`trace.go::checkSpendAlert`) when the current hour's
  estimated model spend exceeds `FISHHAWKD_SPEND_ALERT_MULTIPLE` (default 3x)
  of the rolling average of prior hours, with payload `{latest_hour_usd,
  rolling_avg_usd, ratio, multiple, prior_hours, latest_hour_start,
  triggering_model}` — is an **internal, warn-only audit kind, not an
  issue-comment surface**. It never gates or fails a run; nothing in
  `issuecomment` posts it to the issue thread. The detector
  (`backend/internal/spendalert`) suppresses alerts until a baseline of prior
  hours with spend exists, so a fresh deployment stays quiet. Listed here only
  so a future reader grepping the audit categories doesn't mistake it for a
  comment surface.
- The advisory periodic-budget surface — `budget_alert` (#688 / ADR-030),
  written by the trace upload handler (`trace.go::checkBudgetAlerts` →
  `emitBudgetAlert`) after a `cost_recorded` entry accumulates into
  `runs.cost_usd_total` — IS a comment surface (the table row above), unlike
  the warn-only audit-only `spend_alert`. For each workflow budget with
  `enforcement: advisory`, the handler sums the workflow's spend over the
  current calendar period (timezone-aware in `FISHHAWKD_BUDGET_TIMEZONE`) and,
  on a crossing of the escalating ladder rung (#1371) — `warn` (warn_at),
  `over` (100%), `ack_required` (the configured ack multiple of the effective
  limit, default 2x), or `page` (the page multiple, default 3x) — both appends
  a `budget_alert` audit entry (category `budget_alert`, payload `{workflow_id,
  repo, period, period_start, spent, limit, fraction, warn_at, tier,
  enforcement}`, where `limit`/`fraction` are against the effective limit —
  `FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD` when set, else the spec `limit_usd`)
  AND posts the issue comment via `NotifyBudgetAlert`. Both are deduped on
  `(workflow_id, period_start, tier)` so each tier fires once per period. It is
  warn-only and best-effort — it never gates, fails, or blocks a run; blocking
  enforcement (admission-time refusal) is a separate scope item. The comment
  body carries
  the same estimate caveat as the cost ledger: period spend undercounts
  invocations a backend reported no tokens for (`known_usage=false`, #685), so
  actual spend is a lower bound.
- The advisory budget comment-dedup marker — `budget_alert_sent` (#758) — is an
  **internal, system-actor audit kind, NOT an issue-comment surface**. Nothing
  in `issuecomment` posts it to the issue thread; it has no Notifier method. The
  trace upload handler (`trace.go::emitBudgetAlert`) writes it once per
  `(workflow_id, period_start, tier)`, with a `system` actor and payload
  `{workflow_id, period_start, tier}`, ONLY when `NotifyBudgetAlert` actually
  posted the advisory comment. It exists to dedup the visible `budget_alert`
  comment ACROSS runs, decoupled from the `budget_alert` crossing record above:
  the crossing record is written even when the comment is suppressed (non-issue
  run, nil installation), so gating the comment on the crossing record poisoned
  the dedup for the whole period whenever the first over-threshold run could not
  comment (the #758 bug). Because the marker is written only on a real post, a
  comment-less first emission leaves no marker and the next capable run still
  surfaces the comment. Read back only by `budgetAlertCommentSent`. Listed here
  only so a future reader grepping the audit categories doesn't mistake it for a
  comment surface.
- The per-run budget tripwire audit kind — `run_budget_exceeded` (#653 /
  ADR-030) — is an **internal, system-actor audit kind, not an issue-comment
  surface**. Nothing in `issuecomment` posts it to the issue thread; it has no
  Notifier method. The trace upload handler (`trace.go::checkRunBudget`, after
  `recordCost` rolls the bundle's cost into `runs.cost_usd_total`) writes it
  once, with a `system` actor and payload `{dimension (usd|tokens),
  cost_usd_total, max_run_usd, tokens_total, max_run_tokens, terminal_state}`,
  when a run's cumulative spend reaches an operator-configured per-run ceiling
  (`Config.MaxRunUSD` / `Config.MaxRunTokens`, default 0 = disabled). It is the
  third axis of ADR-030's budget story — a global per-run safety rail distinct
  from the per-workflow periodic budgets (`budget_alert` / `run_rejected_budget`)
  and the rate-anomaly `spend_alert`. On breach the handler HALTS the run via
  the cancel transition (terminal state `cancelled`, non-retryable: a budget
  tripwire is a protective system stop, not a work failure, so a runaway run is
  deliberately not auto-redriven) and short-circuits before stage advancement,
  so no further stage is dispatched. The US$ ceiling is enforced against the
  rolled `cost_usd_total`; the token ceiling against the input+output tokens
  summed from the run's `cost_recorded` ledger. Listed here only so a future
  reader grepping the audit categories doesn't mistake it for a comment surface.
- The per-stage budget audit kind — `stage_budget_exceeded` (#2328 / E48.55) —
  is an **internal, system-actor audit kind, not an issue-comment surface**.
  Nothing in `issuecomment` posts it to the issue thread; it has no Notifier
  method. The trace upload handler (`trace.go::checkStageBudget`, inside the raw
  variant guard after `checkRunBudget`) writes it once, with a `system` actor and
  payload `{stage_id, stage_type, cost_usd_total, max_stage_usd, enforcement
  (advisory|blocking), terminal_state}`, when a single stage's summed
  `cost_recorded` spend (deduped by bundle `content_hash`) reaches the stage's
  workflow-declared `limit_usd` ceiling on a spec major ≥ 2. In `blocking` mode
  the handler HALTS the run via the cancel transition (terminal state
  `cancelled`) and short-circuits before stage advancement; in `advisory` mode
  (the default this repo declares on every agent stage) it records the entry and
  lets the run proceed. It is the stage-scoped sibling of `run_budget_exceeded`.
  **Resolution against reusing `budget_alert`** (#2217 acceptance criterion 5):
  `budget_alert` is the workflow-level PERIODIC surface (ADR-030 / #688) whose
  semantics are a calendar-period crossing summed across many runs, deliberately
  deduped per `(period_start, tier)`; a stage breach is a single stage execution
  and carries no period, so reusing `budget_alert` would conflate two different
  budget axes. A distinct kind is recorded instead. Listed here only so a future
  reader grepping the audit categories doesn't mistake it for a comment surface.
- The blocking periodic-budget admission audit kinds — `run_rejected_budget`
  and `run_admitted_budget_override` (#688 / ADR-030) — are **internal,
  admission-time global-chain audit entries, NOT issue-comment surfaces**.
  Nothing in `issuecomment` posts them to the issue thread; they have no
  Notifier method. They follow the `run_rejected_misconfigured` precedent: the
  refusal/override happens before (or in place of) `CreateRun`, so there is no
  run row to scope the entry to — both are written via `AppendGlobalChained`
  with a `system` actor. `run_rejected_budget` (payload `{reason:
  budget_exhausted, workflow_id, repo, period, limit_usd, spent}`; the
  dispatcher path adds `workflow_sha, delivery_id, event`) records a NEW run
  refused because a workflow's current calendar-period spend crossed an
  `enforcement: blocking` budget — written by BOTH admission seams: the HTTP
  handler (`server/budget_admission.go::checkBlockingBudget`, alongside a `402
  budget_exhausted` response) and the webhook dispatcher
  (`dispatcher.go::refusedByBlockingBudget`, no response, no run row).
  `run_admitted_budget_override` (payload `{workflow_id, repo, period,
  limit_usd, spent}`) records an operator forcing a blocked run past via
  `budget_override` — written ONLY on the HTTP-handler seam (the webhook path
  carries no override). In-flight runs and CI-retry / decomposition-child
  continuations are never gated, so neither kind is emitted for them. Listed
  here only so a future reader grepping the audit categories doesn't mistake
  them for comment surfaces.
- The host-dispatch budget-override binding — `run_budget_override_bound`
  (#5473 / ADR-030 Amendment A1) — is an **internal, OPERATOR-ONLY, system-actor
  audit kind, NOT an issue-comment surface**. Nothing in `issuecomment` posts
  it; it has no Notifier method and no `activityCategories` entry. Unlike
  `run_admitted_budget_override` it is a RUN-chain row: when a create
  (`handleCreateRun`) or recover (`handleRecoverRun`) admits a run past an
  exhausted blocking budget with `budget_override`, `bindBudgetOverride`
  (`server/dispatch_budget.go`) appends one row to the NEW run's chain, payload
  `{workflow_id, repo, period, limit_usd, spent, admitted_via: create|recover}`.
  The host-dispatch budget verdict reads it to exempt that run and its
  `DecomposedFrom` descendants from `budget_blocked`. It carries spend figures,
  so `server/reads.go` `withholdScopeOverlapFromRunBound` withholds it from
  run-bound (`mcp:run:`) audit reads; that entry is interim under ADR-106 and
  survives a revert of #5473, because rows written before the revert outlive
  it. A failed append is not an audit row at all: the 201's
  `budget_override_binding.recorded: false` carries the remedy. Listed here
  only so a future reader grepping the audit categories doesn't mistake it for
  a comment surface.
- The escalating periodic-budget plan-gate audit kinds —
  `plan_violates_periodic_budget` and `plan_periodic_budget_tier_acknowledged`
  (#1371) — are **internal, system-actor audit kinds, NOT issue-comment
  surfaces**. Nothing in `issuecomment` posts them; they have no Notifier
  method. The approval handler (`approvals.go::checkPeriodicBudgetTier`) writes
  one once per plan-stage approve whose advisory periodic budget has escalated
  to the `ack_required`/`page` tier: `plan_violates_periodic_budget` alongside
  the `422 periodic_budget_requires_ack` refusal when the comment lacks
  `--ack-budget`, or `plan_periodic_budget_tier_acknowledged` when it carries
  it. Both use a `system` actor and payload `{stage_id, workflow_id, period,
  spent, limit, fraction, tier, ack_multiple}`. They mirror the
  `plan_violates_budget` / `plan_budget_override_acknowledged` runtime-budget
  pattern. Listed here only so a future reader grepping the audit categories
  doesn't mistake them for comment surfaces.
- The runtime-budget calibration-crossing audit kind —
  `plan_budget_calibration_crossing` (#2862) — is an **internal, system-actor
  audit kind, NOT an issue-comment surface**. Nothing in `issuecomment` posts
  it; it has no Notifier method. The approval handler
  (`approvals.go::checkPlanBudget`) writes one per plan-stage approve whose
  pre-calibration `raw_predicted_runtime_minutes` and calibrated
  `predicted_runtime_minutes` STRADDLE the resolved implement-stage budget —
  i.e. the fleet calibration factor moved the estimate across the threshold. It
  is written on EVERY outcome branch, including the two that let the approval
  proceed, with payload `{stage_id, raw_predicted_minutes, predicted_minutes,
  gate_predicted_minutes, implied_factor, fleet_calibration_ratio (omitted when
  no hint resolves), budget_minutes, budget_source, spec_budget_minutes,
  gate_outcome}`. `gate_outcome` is one of `refused` /
  `decomposition_satisfied` / `override_acknowledged` and never
  `within_budget`: a crossing is over budget by construction, because the gate
  reads the maximum of the two estimates. It is the third member of the
  `plan_violates_budget` / `plan_budget_override_acknowledged` runtime-budget
  family above, and gates nothing — it records why a decision was what it was.
  Listed here only so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.
- The fan-out re-drive parking audit kind — `parent_awaiting_redrive` (#698) —
  is an **internal, system-actor audit kind, not an issue-comment surface**.
  Nothing in `issuecomment` posts it to the issue thread; it has no Notifier
  method. The event-driven parent-resolution path
  (`orchestrator.go::maybeAdvanceDecomposedParent`) writes it once, with a
  `system` actor and payload `{parent_stage_id, retryable_child_run_ids}`, when
  a decomposition parent is left parked in `awaiting_children` because EVERY
  failed child's implement failure is retryable (category A/C or a D SLA
  timeout — see `run.RetryableFailure`). It is the one-time, operator-
  discoverable signal that the parent needs an operator re-drive rather than
  having been resolved to failed-C; the parked state is otherwise silent. The
  interval sweeper (`childcompletion.resolveParent`) parks identically but does
  NOT emit this entry (nor any per-tick log above debug), so an indefinitely-
  parked parent does not spam the chain — discoverability rests on this single
  orchestrator-path entry. Listed here only so a future reader grepping the
  audit categories doesn't mistake it for a comment surface.
- The fan-out parked-child signal — `parent_awaiting_child_scope_decision`
  (#2548) — is an **internal, system-actor audit kind, not an issue-comment
  surface**. Nothing in `issuecomment` posts it; it has no Notifier method. It is
  the sibling of `parent_awaiting_redrive` above for a DIFFERENT parked-parent
  cause: a decomposition child parked in `awaiting_scope_decision` on a
  build-required scope-drift shortfall is SETTLED but NOT terminal, so the parent
  stays in `awaiting_children` — correctly (resolving it while a live child holds
  an undecided park would terminate the run out from under the decision the park
  exists to offer) but, before #2548, silently. Payload
  `{parent_stage_id, child_run_id, child_stage_id, child_slice_index,
  shortfall_class, build_required_paths, owning_slices}` — the attribution is the
  point: it names the sibling slice that owns each coupled file, so the operator
  is not sent back to reading plans by hand. It is emitted from BOTH triggers:
  at PARK time (`server/pullrequest.go::parkScopeCompletenessStage`), which is the
  only cover for the case where the parked child is the LAST non-terminal sibling
  and no further terminal transition ever fires
  `maybeAdvanceDecomposedParent` again; and, de-duplicated per child stage, from
  `orchestrator.go::maybeAdvanceDecomposedParent` when a sibling settles. Listed
  here only so a future reader grepping the audit categories doesn't mistake it
  for a comment surface.
- The consolidated-PR audit kind — `consolidated_pr_opened` (#714 / ADR-032) —
  is an **internal, system-actor audit kind, not an issue-comment surface**.
  Nothing in `issuecomment` posts it to the issue thread; it has no Notifier
  method. The orchestrator's consolidated-PR path
  (`orchestrator.go::maybeOpenConsolidatedPR`) writes it once, with a `system`
  actor and payload `{pull_request_url}`, when a decomposed parent reaching its
  review gate opens the single consolidated PR for the whole decomposition. It
  is the audit trail for "the parent — not a child — owns the decomposition's
  one PR." Best-effort: a nil `Audit` or an append failure logs at WARN and never
  unwinds the settle. Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface.
- The parent-close observation kind — `split_parent_closed` (E50.6 / #2062) —
  is an **internal, system-actor OBSERVATION on the global audit chain, NOT an
  issue-comment surface**. `Server.handleContractChildClosed` writes it AFTER
  the forge writes, recording what one `issues.closed` delivery did to a split
  parent: payload `{parent_repo, parent_issue, contract_child, state_reason,
  outcome, commented}` plus `parent_candidates` on the ambiguous branch, with
  `outcome` one of `closed`, `already_closed`, `child_not_landed`,
  `close_failed`, `no_installation`, `ambiguous_linkage`. **Nothing reads it to
  decide whether to act** — the forge's own issue state and comment thread are
  the sole authority for that — so an append failure logs at WARN and changes
  nothing. Listed here only so a reader grepping the audit categories doesn't
  mistake it for a comment surface; the comment it accompanies is the "Split
  parent close (#2062)" row in the table above.
- The partial-delivery audit kinds (E83.52 / #4085) —
  `partial_delivery_closing_reference_neutralized` and
  `partial_delivery_remaining_scope_posted` — are **system-actor audit kinds
  with no dedicated Notifier method** that render **data-drivenly** on the
  living-anchor / status-comment timeline through `activityCategories`
  (`status_template.go`), each marked by `notifyOperatorVisible` at its writer
  (the #3406 intent marker). They are not new comment surfaces of their own.
  - `partial_delivery_closing_reference_neutralized` is written by the ship-time
    guard `server/partial_delivery_pr.go::reconcileShipIssueReference`, called
    from `handleShipPullRequest` at three sites: every successful implement
    ship (after the branch-lineage guard, outside the running-stage terminal
    drive), the stage-retry re-entry arm after `settleClaimedUpload` succeeds,
    and the final idempotent replay of an implement stage that is not failed.
    When the run names a trigger issue (an `issue:N` TriggerRef first, else the
    cached IssueContext), its plan declares `delivery: partial`, and the live
    PR's `head.ref` is the run's server-derived branch, it re-reads the LIVE PR
    body and rewrites every active closing reference to the issue
    (`Closes/Fixes/Resolves #N`, outside code spans and fences, the #2570
    `hasClosingReference` rules) to `Refs #N` via `EditPullRequest`, appending
    the row ONLY after the edit succeeds. Payload
    `{issue_number, pr_number, rewritten}`; rendered as "Partial delivery:
    closing reference rewritten to `Refs #N`". Named residuals: a later fix-up
    push or operator PR-body edit that reintroduces `Closes #N` is not
    re-checked before merge, and the guard is GitHub-only (GitLab, or a run
    with no installation, is an INFO skip) while the merge-time comment still
    posts there. The full residual list is in the guard's file comment.
  - `partial_delivery_remaining_scope_posted` is written by the merge-time
    remaining-scope comment (the "Partial-delivery remaining scope" table row
    above) after the comment posts, and is that comment's dedup record. Rendered
    as "Partial delivery: remaining scope posted on the issue". The comment's
    wording stays true even when the issue was closed anyway (the GitHub-only
    guard and the unchecked later edit above): it states that the remaining
    scope was not delivered by the merged PR rather than asserting the issue
    stays open.
- The ship-time issue-reference audit kinds (#5381) —
  `issue_reference_appended` and `issue_reference_skipped` — are
  **system-actor audit kinds that are NOT issue-comment surfaces**: they have no
  Notifier method, are not in `activityCategories`, and their writer never calls
  `notifyOperatorVisible`. Both are written by the same guard,
  `server/partial_delivery_pr.go::reconcileShipIssueReference`, at the same
  three call sites as the neutralized row above.
  - `issue_reference_appended` `{issue_number, pr_number, reference}` records
    that the guard appended `Closes #N` (`reference: closes`, a full or legacy
    plan whose live body had no active closing reference) or `Refs #N`
    (`reference: refs`, a partial plan whose body had no active `Refs #N`) to
    the live PR body, written only after `EditPullRequest` succeeded.
  - `issue_reference_skipped` `{issue_number, pr_number, reason[, cause]}`
    records why nothing was appended: `plan_unreadable` (cause `repo_unset`,
    `load_error`, `plan_artifact_missing`, `plan_undecodable` or `depth_cap`),
    `pr_not_run_branch` (the PR's `head.ref` is not the run branch; no edit at
    all), `unclosed_fence` (the appended line would sit inside an unclosed
    trailing fence) or `append_not_allowed` (cause `trigger_scheduled`,
    `trigger_on_demand`, `issue_context_fallback`, `run_not_live`,
    `stage_not_live` or `pr_not_open`). It is de-duplicated on
    (stage, reason, pr_number), so an identical replay or re-entry writes no
    second row.
- The PR-reopen revive audit kind (E83.49 / #4082) — `run_revived_on_reopen`
  — is a **user-actor audit kind with no dedicated Notifier method** that
  renders **data-drivenly** on the living-anchor / status-comment timeline
  through `activityCategories` (`status_template.go`), marked by
  `notifyOperatorVisible` at its writer,
  `server/pullrequest_reopen.go::handlePullRequestReopened`. It is not a new
  comment surface of its own. The writer appends it when a GitHub
  `pull_request.reopened` delivery revives a run its PR close cancelled (within
  10 minutes of the close, at the same head, every guard passing): the review
  stage is re-parked at `awaiting_approval` and the run is `running` again.
  Payload `{pr_url, reopened_by, head_sha, closed_at, closed_by,
  elapsed_seconds, window_seconds, review_stage_id}`; rendered as "<actor>
  reopened the PR; the run was revived to its review gate" (the bare phrase
  "PR reopened; …" when the actor is not a renderable login). Its sibling
  `run_revive_on_reopen_refused` (a candidate reopen a guard refused, payload
  `{pr_url, reason, detail, reopened_by, reopen_head_sha}`) is **internal
  only** — deliberately NOT in `activityCategories` and never marked
  operator-visible: the run stays cancelled, which the anchor already shows,
  and `get_run_status` names the fresh-run fallback under `cancelled_pr_closed`.
  Residual: the Web UI's evidence page (`frontend/src/run-narrative/narrative.ts`
  `MERGE_CATEGORIES`) still shows a revived run as "Closed without merging"
  until it merges, so the anchor is the authoritative surface meanwhile.
- The slice-integration audit kinds — `slices_integrated` and
  `slice_integration_conflict` (ADR-041 / #1142) — are **system-actor audit
  kinds with no dedicated Notifier method**, but as of E24.7 (#1147) both ALSO
  appear in the living-anchor timeline (the `status_comment_posted` surface).
  They are not posted by a dedicated Notifier method or `issuecomment` call;
  instead they render **data-drivenly** through the `activityCategories` set in
  `status_template.go` (rendered as "Slices integrated" / "Slice integration
  conflict"), which both `RenderStatusBody` and `renderAnchorTimeline` consume —
  so the fan-in outcome surfaces in the living anchor with no per-kind Notifier
  code. The fan-in step (`orchestrator.go::integrateSlices`, invoked from
  BOTH settle paths — `maybeAdvanceDecomposedParent` and
  `childcompletion.resolveParent`) writes one of them when a decomposed
  parent's children have all succeeded and their per-slice branches are
  merged onto the consolidated branch in ascending slice-index order.
  `slices_integrated` (payload `{child_run_ids, consolidated_branch,
  slice_count, integration_commit_shas, base_ref, base_sha,
  base_fold_outcome, base_fold_conflict?}`) records a clean fan-in — every
  slice merged — and is consumed by E24.7. The `base_*` fields (ADR-096 D4 /
  #4294) record the base tip the pass integrated against and whether it was
  folded into a pre-existing consolidated branch after the pending slices
  merged (#4343) (`base_fold_outcome`: `created_at_tip` | `merged` |
  `already_contained` | `conflict` | `deferred_children_in_flight` |
  `not_attempted`; `deferred_children_in_flight` means a child had not
  succeeded, so the pass did not fold); on `conflict` the fold was skipped,
  the head stays on the slices' own base for the merge-time
  `fishhawk_rebase_run_branch` conflict-resolution pass, and
  `base_fold_conflict` `{conflicting_slice_index?, conflicting_child_run_id?,
  conflicting_base_paths, base_attribution, compare_truncated}` attributes it
  to an integrated slice (a slice-vs-main conflict lands here, not on
  `slice_integration_conflict`). `slice_integration_conflict` (payload
  `{parent_stage_id, conflicting_slice_index, conflicting_child_run_id,
  base_sha, conflicting_base_paths, base_attribution, compare_truncated}`)
  records a merge conflict (HTTP 409) that failed the parent implement
  (awaiting_children) stage category-B RECOVERABLE; its STRUCTURED payload
  is the machine resume target the `next_actions`
  `slices_integration_conflict` arm reads back (the
  `conflicting_child_run_id`), never parsing the stage's free-form failure
  reason. The four base keys are a best-effort, ROUTING-NEUTRAL attribution of
  the conflict to base paths: `conflicting_base_paths` (always an array) is
  the files main touched since its merge-base with the slice intersected with
  the files on the slice branch since its merge-base with main (bounded by the
  child's sub-plan scope when declared; that slice side over-attributes for a
  later-wave slice whose branch carries earlier slices' files),
  `base_attribution` is `paths_overlap` | `no_base_overlap` |
  `unavailable:<reason>`, and `compare_truncated` marks an incomplete compare
  (never reported as `no_base_overlap`). Every emitter — the orchestrator's
  event-driven settle, the child-completion sweeper (both its settling and its
  between-wave arm) and the consolidate verb — writes the same keys. Both follow the `children_settled` / `consolidated_pr_opened`
  precedent: best-effort (a nil `Audit` or append failure logs at WARN and
  never unwinds the settle). The MCP `fishhawk_get_run_status`
  `children_status` block (#1147) also reads these kinds to classify the
  decomposed parent's integration phase (`integrated` /
  `integration_conflict`) and surface `consolidated_branch` /
  `conflicting_child_run_id`.
- The child-slice concern rollup audit kind — `concern_rolled_up` (E94.1 /
  #4692, ADR-117 D2) — is a **system-actor audit kind with no dedicated
  Notifier method** that renders **data-drivenly** on the living anchor and the
  status comment through `activityCategories` + `renderActivityLine` in
  `status_template.go`. Its sole writer is `server/concern_rollup.go`: on a
  decomposed parent's fan-in (every `integrateSlices` pass, immediately before
  `slices_integrated`), a child review landing after the child succeeded, or
  the merge-queue eligibility predicate's concern leg (the merge-gate
  reconcile of the parent's succeeded children), it
  copies the children's OPEN HIGH/MEDIUM concerns into the parent's concern
  ledger and, when at least one copy was inserted, appends ONE row on the
  parent and its implement stage, payload `{site, parent_stage_id, count,
  high, medium, concerns:[{concern_id, rolled_up_from, child_run_id,
  child_stage_id, slice_index, severity, category, reviewer_model,
  reviewer_role, origin_review_sequence}]}` (`site` ∈ `fan_in` |
  `child_review` | `merge_reconcile`; no reviewer note prose). The line is count-only, with no
  actor, no ids and no @-mention: `Child-slice concerns imported into the
  parent: <count> (<high> high, <medium> medium)`, or the bare phrase on a
  payload without a positive count. A re-run imports nothing and writes no
  row; an append failure leaves the durable copies without a row (ERROR
  `concern_rolled_up_audit_lost`); a failed late or merge-gate import logs
  WARN `concern_late_import_failed`. Contract:
  `backend/internal/concern/README.md` § "Child-slice rollup + the outcome
  column".
- The implement-model resolution audit kind — `model_resolved` (#1013) — is
  **INTRODUCED by the operator-gate slice** as the source-tagged record of the
  implement model the plan gate resolved, and it ALSO appears in the
  living-anchor / status-comment surfaces. The approval handler
  (`server/approvals.go::handleSubmitApproval` → `writeModelResolvedAudit`) is
  the SOLE writer: on a valid plan-stage approve it resolves the ladder
  (deployment default < spec `executor.model` < plan `model_recommendation` <
  the `implement_model` operator override), validates the resolved value against
  the deployment allow-list (rejecting `422 plan_invalid_model` pre-Submit on an
  unknown model), and writes ONE entry with payload `{model, model_source}`
  (`ResolvedModel`'s json tags; `model_source` ∈ default|spec|plan|operator, or
  empty for the deliberate default spawn). The slice-1 reader
  (`modelpolicy.go::gateResolvedModel`) consumes the most-recent entry to route
  the runner spawn's `--model`; the trace/calibration path deliberately never
  emits it (trace surface-sweep guard). On the issue thread it renders
  **data-drivenly** through the `activityCategories` set in `status_template.go`
  ("Implement model resolved: `<model>` (source: `<rung>`)", or "adapter
  default" for an empty resolution), which both `RenderStatusBody` and
  `renderAnchorTimeline` consume; the anchor additionally renders a dedicated
  "**Implement model**" block (`anchor_template.go::renderResolvedModel`) and the
  plan's `model_recommendation` (implement_model + rationale) under the plan
  section. Best-effort: a nil `Audit` or append failure logs and never unwinds
  the approval the gate already recorded.
- The deploy-stage governance audit kinds — `deployment_dispatched`,
  `deployment_outcome_recorded`, `deployment_rollback_initiated`, and
  `deployment_rollback_completed` (E23.5 / #1385, ADR-038) — are **system-actor
  audit kinds with NO dedicated Notifier method**, but (like
  `slices_integrated` / `model_resolved`) they ALSO appear in the living-anchor
  timeline (the `status_comment_posted` surface). Nothing in `issuecomment`
  posts them via a dedicated method; instead they render **data-drivenly**
  through the `activityCategories` set in `status_template.go` (rendered as
  "Deploy dispatched to `<env>`" / "Deployed to `<env>` — <outcome>" / "Deploy
  rollback initiated to `<env>`" / "Deploy rollback completed to `<env>`"),
  which both `RenderStatusBody` and `renderAnchorTimeline` consume — so the
  deploy dispatch, settled outcome, and any rollback sub-action surface on the
  living anchor with no per-kind Notifier code (and `notifier.go`'s actor
  @-mention render surface is genuinely uninvolved: these are fixed
  system-actor verb phrases that never `@`-mention an approver). The ship
  handler (`server/deployment.go::handleShipDeployment`,
  `POST /v0/runs/{run_id}/deployment`) writes
  `deployment_outcome_recorded` (payload `{run_id, stage_id, artifact_id,
  content_hash, environment, ref, sha, external_run_url, outcome,
  rollback_handle, auth_method}`, written on every persisted `deployment`
  artifact; `sha` is the deployed commit, `""` when the body carries none,
  E35.2 / #1599; the deploy reconciler's `ResolveDeploymentFromPollState`
  writes the same entry with `sha` from the polled run's `head_sha`,
  `auth_method: reconciler` and no `rollback_handle`) and — when
  the body carries a `rollback_action` — the matching
  `deployment_rollback_initiated` / `deployment_rollback_completed` entry
  (payload `{run_id, stage_id, artifact_id, environment, rollback_handle,
  rollback_action, auth_method}`, best-effort: an append failure WARN-logs and
  never unwinds the recorded artifact + outcome). Delivery guarantee (#1396): the
  primary `deployment_outcome_recorded` entry is NOT best-effort — a failed
  append 500s the request, and because the artifact persist and the audit append
  are two non-atomic steps, the handler's idempotent-retry path (GetByHash hit)
  self-heals: it verifies an outcome entry exists for the persisted artifact and
  appends it if missing, so a retry after a partial Create-succeeded /
  AppendChained-failed 500 ends with BOTH the artifact and its governance entry
  present (the rollback sub-action entries stay best-effort and are NOT healed).
  `deployment_dispatched` is
  EMITTED by the E23.4 deploy stage machine (the pre-execution-gated dispatch),
  not by this handler; it is introduced as a constant + surfaced on the timeline
  here so dispatch and outcome render consistently. The handler refreshes the
  sticky living-anchor comment via the separate `notifyStatusUpdate` hook (like
  the PR-upload handler), not by posting a dedicated comment.
- The acceptance-stage evidence audit kinds — `acceptance_dispatched`,
  `acceptance_outcome_recorded`, and `acceptance_triage_decided` (E31.3 / #1531,
  ADR-049) — are **system-actor audit kinds with NO dedicated Notifier
  method**, mirroring the deploy governance kinds above (and
  `slices_integrated` / `model_resolved`): nothing in `issuecomment` posts them
  via a dedicated method. Instead they render **data-drivenly** through the
  `activityCategories` set in `status_template.go` (rendered as "Acceptance
  dispatched" / "Acceptance recorded — `<outcome>` (`<passed>`/`<total>`
  criteria passed)" / "Acceptance triage — class-`<class>`: `<disposition>`",
  each degrading field-by-field to its bare verb when a payload field is
  absent/undecodable), which both `RenderStatusBody` and `renderAnchorTimeline`
  consume — so the acceptance dispatch, recorded outcome, and triage
  disposition surface on the living anchor with no per-kind Notifier code (and
  `notifier.go`'s actor `@`-mention render surface is genuinely uninvolved:
  these are fixed system-actor verb phrases that never `@`-mention an
  approver). They follow the same deployment-precedent exemption from the
  notifier surface-sweep: adding a system-actor render-only audit kind adds no
  Notifier method (the change that added the deploy kinds, PR #1395 / commit
  f227dbb, likewise never touched the notifier source). The payload tags
  (`{outcome, criteria_passed, criteria_total, criteria_live_validation, class,
  disposition}`) DEFINE the contract the writers emit to:
  `acceptance_dispatched` has TWO writers since E64.53 / #3174 —
  `orchestrator.go::emitAcceptanceDispatched` for a BACKEND-TRIGGERED
  (github_actions) dispatch, and
  `server/host_dispatch.go::emitHostDispatchAcceptanceAnchor` for a LOCAL host
  spawn (payload identical plus a `source: "host_dispatch"` discriminator, which
  the render ignores) — the E31.6 acceptance-outcome handler writes
  `acceptance_outcome_recorded`, and the E31.8 triage
  (`server/acceptance.go::triageAcceptanceFailure`, #1536) writes
  `acceptance_triage_decided`. **`acceptance_triage_decided` is now WRITTEN by
  E31.8** — one chained entry per triaged failed verdict, payload
  `{run_id, stage_id, artifact_id, class, disposition, criterion_ids,
  failure_mode, prior_routed_passes, reason}` (plus `plan_review_miss` on
  class 3, and `rollback_offer: {deploy_stage_id, deployment_artifact_id,
  rollback_handle}` on `rollback_offered`). The **disposition vocabulary**
  is a closed set: the auto-routed `fixup_dispatched` (class-1 → bounded
  implement fix-up) / `retry_dispatched` (class-2 → acceptance-stage reopen);
  and the human-paged `paged` (class-3/class-4) / `rerun_budget_exhausted` (the
  per-run re-run cap of 2 hit) / `fixup_unavailable_paged` (a class-1 fix-up
  route refused — budget/ceiling/not-applicable, or a deferred release
  superseded by another pass) / the NON-paging `fixup_deferred_review_in_flight`
  (E72.58 / #4075: a class-1 fix-up held for an in-flight implement review
  round; rendered by the generic `renderAcceptanceTriageLine` on anchor edits
  only, never pinged, never counted as a re-run; additive payload object
  `fixup_deferral {implement_stage_id, review_round_sequence, concerns}`, and
  the release's entry adds `released_deferral_sequence`,
  `routed_review_concern_ids`, and when they apply `held_review_concern_ids`,
  `review_concern_fold_unmet`, `review_concerns_unavailable`,
  `superseded_by_fixup_sequence`) / `retry_unavailable_paged` (a
  class-2 reopen refused) / `unsettled_paged` (the acceptance stage was not yet
  settled `succeeded` at ship time) / `externally_unvalidatable_paged` (class 5,
  #1671) / `rollback_offered` (E35.3 / #1600: a class-1/class-4 failed verdict on
  a post-deploy acceptance stage of a run with no implement stage — an
  operator-gated rollback offer, never auto-fired; a multi-deploy run records
  `paged` instead, #2642). The auto-routed dispositions stay
  render-only edit surfaces; the paged variants ALSO fire the page-class ping
  registered above. The class-3 entry keyed by `criterion_ids` is the durable
  per-criterion disposition record E31.11 consumes.
- **`acceptance_scenario_retirement_dropped` is ALSO a system-actor audit kind
  with NO dedicated Notifier method (E72.4 / #3328, rendered #3392)** — like
  the acceptance-evidence kinds directly above, nothing in `issuecomment`
  posts it via a dedicated method; it renders data-drivenly through
  `activityCategories` + `renderActivityLine`
  (`renderAcceptanceRetirementDroppedLine`). See the writer-side detail under
  "Acceptance scenario-corpus reports (E72.4, #3328)" above for the payload
  shape, the render contract, and the three writers.
- **The `not_validated` outcome renders its OWN row (#2347, #3397).** A
  `not_validated` outcome means the stage verified ZERO criteria, and it now has
  TWO origins carried by the `basis` payload field. **PRE-SPAWN** (empty/absent
  basis): the orchestrator's short-circuit settles the stage with no runner, no
  preview, no observation. `renderAcceptanceOutcomeLine` gives it a distinct
  row: "Acceptance not validated — `<passed>`/`<total>` criteria verified (all
  criteria skip-expected)", or "Acceptance not validated — 0 criteria verified
  (the plan declared none)" when the total is zero, with
  "; `<n>` require live validation" appended when the additive
  `criteria_live_validation` payload field is non-zero (a skip carrying a tracked
  operator-validation walk, #2338 / #2345). **POST-RUN** (#3397): the validator
  RAN and shipped a verdict the ingest ladder recorded as `not_validated`, keyed
  by `basis` — `all-skip-observed` renders "Acceptance not validated —
  `<passed>`/`<total>` criteria verified (the validator skipped every
  reviewed criterion in force)" — scoped to reviewed criteria in force because a
  passed operator-added or retired row is counted in `<passed>` but never feeds
  the ladder (#3682); `no-rows-observed` renders "Acceptance not validated — the
  validator recorded no criteria (verified nothing)"; `all-retired-observed`
  (rows WERE itemized but the operator retired every one, so nothing non-retired
  remained) renders "Acceptance not validated — all `<total>` recorded criteria
  were retired (verified nothing)" — a DISTINCT sentence from `no-rows-observed`
  because criteria WERE recorded here, so claiming the validator "recorded no
  criteria" would be inaccurate; `added-only-observed` (#3682: every itemized row
  named an operator-added or retired criterion, at least one added) renders
  "Acceptance not validated — no reviewed criterion in force was recorded (all
  `<total>` recorded were operator-added or retired)", falling back to "Acceptance
  not validated — no reviewed criterion in force was recorded (only
  operator-added or retired ones)" when the total is zero. Because the POST-RUN stage
  actually ran, both observed rows ALSO append the transcript clause (below),
  which the pre-spawn row never carries. Neither shape reuses the "Acceptance
  recorded — `<outcome>` (`<passed>`/`<total>` criteria passed)" certification
  sentence. The **PR-comment** surface (`pr_status_template.go`'s
  `renderPRAcceptanceHeadline`, shared by BOTH fidelities, so the degradation
  ladder's collapsed tally line is honest too) carries the same wording under
  the neutral ❓ icon — it is neither an acceptance nor a rejection. Every
  pre-#2347 payload simply lacks `criteria_live_validation`, and every
  pre-#3397 payload lacks `basis`, decoding to the pre-spawn branch, so no
  existing render changes.
- **The `acceptance_outcome_recorded` row names the acceptance TRANSCRIPT
  (E72.5 / #3329).** The ingest records an additive `transcript` block on the
  payload — `{artifact_id, content_hash, criteria: [{id, outcome,
  request_count, failing_request: {method, path, status} | null}]}`, derived
  from the STORED `acceptance_transcript` artifact, or the explicit
  `transcript: null` when no transcript shipped — and
  `decodeAcceptanceActivity` reads it additively (every pre-change payload
  decodes to empty). `renderAcceptanceOutcomeLine` then appends, on the
  generic and undecidable branches, "; transcript /v0/artifacts/`<artifact_id>`"
  (the REST path is the pointer: request/response BODIES are stored-only, never
  rendered on any comment, and are one artifact fetch away) and, on a
  `rejected` outcome, " — failing request: `` `<METHOD> <path>` `` -> `<status>`"
  naming the FIRST failed criterion's non-null `failing_request` — which is the
  LAST request that criterion recorded, regardless of its status code (an
  assertion failure on a 200 is the common shape). The clause is render-safe by
  construction, not by escaping: method/path/status are grammar-bounded at
  backend ingest (method enum; RFC 3986 path charset with no whitespace,
  control byte, backtick or `|`; status 100..599), so the backtick span and the
  row cannot break. **The VERDICT is authoritative and the transcript
  descriptive:** when the backend found the transcript's rows disagreeing with
  the verdict it recorded `criteria: null` plus `summary_suppressed`
  (`criterion_not_in_verdict` | `criterion_outcome_disagrees`), and the row
  renders the pointer with "(summary suppressed: `<reason>`)" and NO
  failing-request clause — it can never tell a story that contradicts its own
  headline. A PRE-SPAWN `not_validated` branch is untouched by construction
  (that verdict is minted pre-spawn and never carries a transcript); a POST-RUN
  `not_validated` (basis `all-skip-observed` / `no-rows-observed` /
  `all-retired-observed`, #3397; `added-only-observed`, #3682) DID run, so its observed row appends the
  transcript clause too. A payload with
  no transcript, or `transcript: null`, renders byte-identically to before.
  No `@`-mention is added, so `notifier.go` stays uninvolved (same exemption as
  the acceptance kinds above). Pinned by
  `TestRenderStatusBody_AcceptanceTranscriptClauses` (one case per clause and
  per gate) and `TestRenderStatusBody_AcceptanceOutcome_ByteIdenticalWithoutTranscript`.
- The operator-gated acceptance re-open audit kind — `acceptance_reopened`
  (E31.16 / #1567) — is a **system-/user-actor audit kind with NO dedicated
  Notifier method and NO dedicated timeline render**, following the same
  posture as the deploy governance kinds and the acceptance triage kinds above.
  It is WRITTEN by TWO sites, both re-opening a settled acceptance stage:
  (1) the retry handler's acceptance-reopen branch
  (`server/retry.go::retryAcceptanceOutcomeUnknown`) when an operator re-opens
  a succeeded acceptance stage because the outcome is missing, a live marker
  records an unshipped verdict, or audit evidence proves a head mismatch; and
  (2) the fix-up push handler
  (`server/acceptance.go::reopenAcceptanceOnFixupPush`, #1682) when a fix-up
  push lands a NEW head AFTER a verdict-ful acceptance stage settled — the prior
  verdict is now bound to a stale commit, so the stage is re-opened to
  re-validate the final commit (payload `{stage_id, prior_state, head_sha,
  reason}`). This kind is REUSED for the #1682 invalidation rather than adding a
  new issue-comment surface. Since #4804 the fix-up push handler fires the
  orchestrator advance only after this re-open, so the re-opened stage is
  re-armed; that adds no audit kind or comment. Neither site's
  `acceptance_reopened` row pages on its own — the status refresh rides the
  `notifyStatusUpdate` hook (like the PR-upload handler), not a dedicated
  comment. The one fix-up re-open that waits on an operator has its own
  page-class kind, `acceptance_reopen_awaiting_operator` (#5308, next bullet). Listed here so a future reader grepping the
  acceptance audit categories doesn't mistake it for a comment surface.
- The fix-up re-open operator page — `acceptance_reopen_awaiting_operator`
  (#5308) — is a **system-actor, stage-scoped audit kind that is PINGS-ONLY:
  no dedicated Notifier method, no `activityCategories` entry and no anchor
  timeline render**. WRITER: `server/acceptance.go::pageAcceptanceReopenAwaitingOperator`,
  called by `succeedFixupPushStage` AFTER the #4804 advance with the stage id
  `reopenAcceptanceOnFixupPush` returned. It writes one row only when the
  POST-advance acceptance stage is `awaiting_host_dispatch` on a run that is
  not host-dispatched (`acceptanceReopenAwaitsOperator`: `hostDispatchKind` is
  not `host_dispatcher`, the same classification the campaign awaiting block
  uses). It writes none for an auto_dispatch local run (the host dispatcher
  spawns it, #5298), a github_actions run whose advance dispatched acceptance, a
  plan that re-short-circuited it to `succeeded`, a `pending` acceptance held
  behind a gated implement edge, the decomposed-parent fan-in hold or an open
  review gate, or a fix-up that re-opened nothing. PAYLOAD `{stage_id,
  stage_state, head_sha, runner_kind, auto_dispatch, reason}`. PROJECTION:
  `ping.go::pageClassEvents` turns it into the page-class kind
  `acceptance_awaiting_operator_dispatch` ("🔁 A fix-up push re-opened the
  acceptance stage and no dispatcher will run it — dispatch acceptance against
  the new head."), fired immediately by the pings-only `notifyPageClass` after
  the append (#1786). RESOLUTION: `pageEventResolved` treats a later
  `acceptance_dispatched` or `acceptance_outcome_recorded` as resolving it, so a
  not-yet-posted page is recorded-and-skipped rather than posted stale. DEDUP:
  the ping by the row's `Sequence`, the row by the fix-up's `(stage_id,
  head_sha)` dedup (a re-delivered report writes no second row). Best-effort: a
  failed read or append loses the page permanently, and the `next_actions`
  acceptance-dispatch lead plus the status refresh remain. An auto_dispatch local
  run whose dispatcher refuses or is not running is NOT covered here; the #5500
  awaiting-block overlay owns it.
- The campaign-driver act operator page — `campaign_driver_act_awaiting_operator`
  (#5562) — is a **system-actor (`system:campaign-driver`), stage-scoped audit
  kind that is PINGS-ONLY: no dedicated Notifier method, no
  `activityCategories` entry and no anchor timeline render**. WRITER:
  `server/campaign_gate_outcome.go::pageDriverActAwaitingOperator`, called by
  `DriveCampaignRunGate` after an `Acted` outcome (`route_fixup`, `approve` or
  `retry`; a `merge` parks nothing). It writes one row per stage the act itself
  parked at `awaiting_host_dispatch` on a LOCAL run the host dispatcher does not
  spawn (`hostDispatchKind` is not `host_dispatcher`): a stage parked before the
  act (read by `snapshotHostDispatchParks`) is skipped, and each `(stage, park
  episode)` pages once (`issuecomment.HostDispatchParkEpisode`, the dedup key
  read back from the prior rows). PAYLOAD `{stage_id, stage_type, stage_state,
  episode_key, action, runner_kind, auto_dispatch, next_action, reason}`, with
  `next_action` always `fishhawk_dispatch_stage`. PROJECTION:
  `ping.go::pageClassEvents` turns it into the page-class kind
  `driver_act_awaiting_operator_dispatch` ("🔁 The campaign driver advanced
  this run, and no dispatcher will run its <stage type> stage — dispatch it with
  `fishhawk_dispatch_stage`."); the stage type comes from the live stage, never
  the payload, and a row without a UUID `stage_id` or an `episode_key` projects
  nothing. It fires immediately through the pings-only `notifyPageClass`, once
  after the appends. RESOLUTION: `pageEventResolved` treats it as resolved once
  the named stage is absent, has left `awaiting_host_dispatch`, is parked in a
  later episode, or the run is terminal. Best-effort: a failed read or append
  loses the page permanently; the campaign status awaiting block
  (`human`/`operator_dispatch`) remains. An unmarked run's first plan park and a
  post-rebase verify-only re-open are not driver acts and do not page here.
- The merge-base occupancy overdue page — `merge_base_occupancy_overdue`
  (ADR-152 D2, #4832) — is a **system-actor (`system:stall-watch`), run-scoped
  audit kind that is PINGS-ONLY** (no Notifier method, no `activityCategories`
  entry). WRITER: `server/stall_watch_merge_base.go::ScanMergeBaseOverdue`, the
  stall watch's third condition, so it needs `--enable-stall-watch` (off by
  default in fishhawkd). It appends on the OCCUPYING run's chain, inside the
  occupancy's base-locked transaction, only while the occupancy stands past
  the ADR-112 approval wait, deduped per `occupied_since`. PAYLOAD (closed
  fields) `{path, claim_state, uncertain, failure_class, remedy, age_seconds,
  bound_seconds, occupied_since, repo, base_ref, pr_url}`, never stored forge
  text. PROJECTION: `ping_merge_base.go` turns it into `merge_base_overdue`;
  the body is server-owned text chosen by the closed `remedy` token and the
  `uncertain` flag (an unknown token renders "open the run for the remedy");
  `repo`, `base_ref`, `pr_url` and every other payload key never reach it.
  RESOLUTION: a later `merge_base_occupancy_ended` row naming the same
  `occupied_since`, which the single occupancy ender appends in the delete's
  transaction only for a paged instant (`recordMergeBaseOccupancyEndedTx`), so
  it is the occupancy being gone. A cancelled or succeeded run does not
  resolve it. `merge_base_occupancy_ended` itself is chain-only.
- The stall-watch operator pages — `stage_failed_awaiting_operator` and
  `child_dispatch_awaiting_operator` (#5497) — are **system-actor
  (`system:stall-watch`), stage-scoped audit kinds that are PINGS-ONLY: no
  dedicated Notifier method, no `activityCategories` entry and no anchor
  timeline render**. WRITER: `server/stall_watch.go::ScanFailedStageStalls`
  (a failed stage with no operator or driver act past the threshold) and
  `server/stall_watch_children.go::ScanUndispatchedChildStalls` (a dispatchable
  decomposition child nobody dispatched), both through `appendStallPage`, which
  dedups on the condition EPISODE and fires `notifyPageClass` only when a row
  landed. The watch only pages: it never retries, revives, resumes or
  dispatches. PAYLOAD (failed stage) `{stage_id, stage_type, failure_category,
  run_state, next_action, next_action_target, quiet_since, quiet_seconds,
  threshold_seconds, episode_key, reason}`; the child row adds `child_run_id`,
  `parent_run_id`, `slice_index`, `stage_state`, `auto_dispatch`,
  `effective_max_parallel` and `in_flight_siblings`. Server-written text only,
  never the stage's `failure_reason`. PROJECTION: `ping.go::pageClassEvents`
  turns them into `failed_stage_stalled` and `child_dispatch_stalled`. The body
  is built only from server-owned text: a fixed lead, the stage TYPE read from
  the live stage, the next action only when it is in the closed set
  (`fishhawk_retry_stage`, `fishhawk_revive_run`, `fishhawk_resume_run`,
  `fishhawk_run_children`, otherwise "open the run for the remedy"), and the
  parent run id only when it parses as a UUID. The `reason` and every other
  payload string never reach the body. RESOLUTION: `pageEventResolved`
  (`stallPageResolved`) treats the page as resolved when the named stage is
  absent, when its condition ENDED (`FailedStageStallEpisode` /
  `ChildDispatchStallEpisode` return `!ok`), when its current episode key
  differs from the row's (a later episode), or when the run state puts the
  remedy out of reach: a cancelled or succeeded run for the failed-stage page,
  any terminal run for the child page, and a terminal decomposition parent for
  the child page or a `fishhawk_resume_run` page (the parent is loaded at most
  once per fire, only for such a page). Episode keys come from the stage row's
  own per-transition stamps (`ended_at` + `self_retry_count`;
  `self_retry_count` + `dispatched_at`), since no stage-transition audit row
  exists. Both `firePings` and the push channel's `firePushes` apply it, so a
  not-yet-posted page from an ended episode is recorded-and-skipped. DEDUP: the
  ping by the row's `Sequence`, the row by `(stage_id, episode_key)`.
  Best-effort: a failed append loses that episode's page until the next tick.
- The bounded-retry give-up audit kind — `slice_integration_failed` (#1243) —
  is a **system-actor audit kind with no dedicated Notifier method and is NOT
  an issue-comment surface**. The child-completion sweeper
  (`childcompletion.resolveParent`) retries a non-conflict `IntegrateSlices`
  error every tick; to avoid log-spamming a deterministically-failing
  integration forever, it counts CONSECUTIVE non-conflict errors per parent
  and, on the `maxIntegrationAttempts`-th (5th) failing tick, fails the parent
  implement (awaiting_children) stage category-B RECOVERABLE and writes this
  entry. It is the bounded-retry give-up TERMINAL event, distinct from
  `slice_integration_conflict` (a 409 merge conflict, which fails on the first
  tick). Payload `{parent_stage_id, attempts, error}` records the attempt count
  and the persistent error string. Best-effort: a nil `Audit` or append failure
  logs at WARN and never unwinds the give-up. Listed here only so a future
  reader grepping the audit categories doesn't mistake it for a comment surface.
- The fan-out re-drive action audit kind — `child_redriven` (#698) — is an
  **internal, user-actor audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread; it has no Notifier method. The
  re-drive handler (`server/redrive.go::handleRedriveChild`,
  `POST /v0/runs/{run_id}/redrive`) writes it once on a successful re-drive,
  with the operator's `user` actor + subject and payload
  `{run_id, stage_id, prior_category, prior_reason, prior_failure_class, via}`,
  recording who re-opened the failed child and which implement-stage failure was
  re-driven. The action re-opens the failed child run (`failed` → `running`) and
  its failed implement stage (`failed` → `pending`) so the orchestrator can
  re-dispatch; it is the operator counterpart to the system-emitted
  `parent_awaiting_redrive` park signal above. Listed here only so a future
  reader grepping the audit categories doesn't mistake it for a comment surface.
- The one-verb failed-run revive audit kind — `run_revived` (#1915) — is an
  **internal, user-actor audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread; it has no Notifier method. The
  revive handler (`server/revive.go::handleReviveRun`,
  `POST /v0/runs/{run_id}/revive`) writes it once on a successful revive, with
  the operator's `user` actor + subject and payload
  `{run_id, restored_stages, stage_count, via}` — where `restored_stages` lists
  each re-parked stage's `{stage_id, type, prior_category, prior_reason,
  restored_state}`. The action re-admits a terminal-`failed` run: it re-parks
  every failed stage to its gate-ordered pre-dispatch state (`pending` /
  `awaiting_approval` / `awaiting_children`) and reopens the run
  (`failed` → `running`), but performs NO dispatch — the operator dispatches
  each stage later at its proper turn (the semantic difference from `child_redriven`,
  which re-advances). Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface. `run_revived` is
  registered in `audit.KnownCategories` (#1941), so `fishhawk_await_audit` on
  it needs no `allow_unknown` escape hatch.
- The audited category-B override audit kind — `stage_override_retried` (#698) —
  is an **internal, user-actor audit kind, not an issue-comment surface**.
  Nothing in `issuecomment` posts it to the issue thread; it has no Notifier
  method. The retry handler (`server/retry.go::handleRetryStage`,
  `POST /v0/stages/{stage_id}/retry` with `{override: true, reason: "..."}`)
  writes it once on a successful override, with the acting token's subject and
  a kind selected from it (`user` for a human token, `agent` for an
  `operator-agent/<role-spec-version>` token — ADR-040 D4, #1027) and payload
  `{stage_id, prior_category (always B), prior_reason,
  prior_failure_class, override_reason, retry_ordinal, override_effect,
  admissibility_reason}`, plus `replay_kept_reviewed_tree: true` (present only
  when true, #4816) when the retry replays a live merge-candidate verify-only
  pass and therefore kept the prior round's implement-review concerns. The
  ordinary `stage_retried` receipt carries the same optional key under the same
  rule. It is kept DISTINCT from the ordinary `stage_retried`
  receipt so the explicit operator escape hatch (who/why) stays separable in
  audit analysis from both a normal retry and #692's automatic empty-diff → C
  reclassification. The override re-opens the category-B stage to `pending`: the
  stage re-runs and the policy gate re-evaluates the new diff — it does NOT
  accept the B-violating diff or bypass the gate (the `override_effect` field
  records this framing). Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface.
- The implement-review fix-up audit kind — `stage_fixup_triggered` (#762) — is an
  **internal, user-actor audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread; it has no Notifier method. The
  fix-up handler (`server/fixup.go::handleFixupStage`,
  `POST /v0/stages/{stage_id}/fixup`) writes it once on a successful re-open,
  with the acting token's subject and a kind selected from it (`user` for a
  human token, `agent` for an `operator-agent/<role-spec-version>` token —
  ADR-040 D4, #1027) and payload `{stage_id,
  prior_state, selected_indices, concerns, reason, pass_ordinal, max_passes,
  remaining_budget, admissibility_reason}`. It serves double duty: the canonical
  receipt of who routed which advisory implement-review concerns back to the
  agent, AND **the durable fix-up-pass counter** — the bound (default 1) is
  enforced by counting prior `stage_fixup_triggered` entries for the stage, so
  there is no dedicated column. The `concerns` field (the resolved
  `[]planreview.Concern` the operator selected) is read back by the prompt
  renderer (`server/prompt.go::resolveFixupConcerns`) to deliver the concerns to
  the implement agent as binding instructions (the #558 condition-delivery
  framing). Distinct from the failure-driven `stage_override_retried` / `stage_retried`
  receipts: a fix-up re-opens a HEALTHY review gate (`awaiting_approval → pending`)
  and commits onto the same PR branch rather than regenerating a fresh diff.
  Listed here only so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.

- The plan-gate revise audit kind — `plan_revised` (#1099) — is an
  **internal, user-actor audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it to the issue thread; it has no Notifier method. The
  revise handler (`server/revise.go::handleRevisePlan`,
  `POST /v0/stages/{stage_id}/revise`) writes it once on a successful re-open,
  with the acting token's subject and a kind selected from it, and payload
  `{stage_id, prior_state, conditions, pass_ordinal, max_passes, hard_ceiling,
  remaining_budget, forced, actor, revision_base?}` — `revision_base` is
  optional (#3442): the server's measurement of the prior plan against the
  60000-byte revision-base cap (`{original_bytes, cap_bytes, elided, mode
  whole|digest|digest_shrunk|cut, rendered_bytes, elided_bytes, elisions,
  elisions_omitted, unrendered_keys}`), the same object the revise 200 body
  returns, present only when the prior plan artifact was loadable, and the
  durable hash-chained record that the re-plan prompt's revision base was (or
  was not) elided. It serves double duty: the canonical
  receipt of who re-planned the plan stage in place against which binding
  operator constraint, AND **the durable revise-pass counter** — the bound
  (default 1) is enforced by counting prior `plan_revised` entries for the
  stage, so there is no dedicated column (exactly as `stage_fixup_triggered`
  bounds fix-up). The `conditions` field (the rendered operator constraint) is
  read back by the prompt renderer (`server/prompt.go::loadRevisionConstraint`)
  to deliver the constraint to the planner as a binding "Revision constraint"
  prompt section (the #558 condition-delivery framing), with the prior plan
  carried as the revision base. The plan-stage analogue of
  `stage_fixup_triggered`. Listed here only so a future reader grepping the
  audit categories doesn't mistake it for a comment surface.

- The concern-waiver audit kinds — `concern_waived` and its corrective
  companion `concern_waive_failed` (#984) — have **no dedicated Notifier
  method**, but as of E42.6 (#1789) `concern_waived` renders **data-drivenly**
  on the living-anchor / status timeline through the `activityCategories` set +
  `renderActivityLine` in `status_template.go` as `Concern waived (high)`
  for a high-severity waiver. The reason stays in the audit log. The
  corrective `concern_waive_failed` stays an internal-only kind. Nothing in
  `issuecomment` POSTS either (same posture as the acceptance/deploy kinds — a
  timeline render, not a comment surface). The waive handler
  (`server/waive.go::handleWaiveConcern`,
  `POST /v0/concerns/{concern_id}/waive`) writes `concern_waived` with the
  acting token's subject and a kind selected from it (`user` for a human
  token, `agent` for an `operator-agent/<role-spec-version>` token —
  ADR-040 D4, #1027) and payload `{concern_id, prior_state,
  reason, stage_kind, severity, category}` BEFORE the state transition — the
  durable-record-first contract: append failure fails the request (500
  `audit_append_failed`, no mutation), so a waive mutation can never exist
  without this entry. When the transition then fails after the append (a
  concurrent transition raced it), the handler appends the `system`-actor
  `concern_waive_failed` corrective entry `{concern_id, intended_state,
  actual_state, error}` (best-effort) so the chain shows intent + outcome in
  every interleaving. The recorded `reason` is read back into later
  implement-review prompts as the waived concern's not-re-litigable context.
  Listed here only so a future reader grepping the audit categories doesn't
  mistake them for comment surfaces.

- The operator-evidence resolution audit kinds (E83.53 / #4086) —
  `concern_resolved_with_evidence` and its corrective companion
  `concern_resolve_failed` — have **no dedicated Notifier method**.
  `concern_resolved_with_evidence` renders **data-drivenly** on the
  living-anchor / status timeline through `activityCategories` +
  `renderActivityLine` (`status_template.go`), for example
  `Concern 1a2b3c4d resolved with operator evidence (low)`. Only a parsed
  UUID supplies the short ID. The verb identifies the transition to
  `addressed` without publishing the evidence. The writer
  (`server/resolve_concerns.go::handleResolveConcerns`,
  `POST /v0/runs/{run_id}/concerns/resolve`) marks it with
  `notifyOperatorVisible` once per batch that resolved at least one concern,
  after every write committed. It is not a new comment surface of its own. The
  handler is HUMAN-ONLY (any agent subject is refused 403
  `resolve_requires_human`) and writes the entry with the human's subject
  (`user` actor kind) and payload `{concern_id, prior_state, evidence,
  stage_kind, severity, category}` (+ `provenance` when set) BEFORE the
  `addressed_pending -> addressed` transition — durable-record-first: an
  append failure fails that item (`audit_append_failed`) with no mutation.
  When the transition then fails, the `system`-actor `concern_resolve_failed`
  corrective `{concern_id, intended_state, actual_state, error}` is appended
  (best-effort); it is **internal only**, deliberately NOT in
  `activityCategories`: the concern's state did not change, which the thread
  already shows.

- The merge-candidate verdict-transfer audit kinds (E87.2 / #4293, ADR-096
  D1/D2/D5, ADR-098 D3) — `merge_candidate_verdict_transferred`,
  `merge_candidate_verdict_transfer_refused` and the ADVISORY
  `merge_candidate_verdict_false_transfer` — have **no dedicated Notifier
  method**. They render **data-drivenly** on the living-anchor / status
  timeline through `activityCategories` + `renderActivityLine`
  (`status_template.go`), and their writers in
  `server/merge_candidate_transfer.go` mark each with `notifyOperatorVisible`
  after the append. Lines: "Merge-candidate verdict transferred from
  <from7> to <to7> (<reason_code> base advance; no verify pass)";
  "Merge-candidate verdict transfer refused for <to7> (<reason_code>); the
  verify pass runs — detail `` `<detail>` ``"; "Advisory: FALSE verdict
  transfer — shadow would have transferred <from7> to <to7> (<reason_code>),
  but its verify pass failed". Heads render only when hex (else "an unknown
  head") and the reason code only in its closed `[a-z_]+(:[a-z_]+)?` shape
  (else `unknown`). The refusal's `reason_detail` is UNTRUSTED (classifier
  text naming repository paths): it renders ONLY through
  `issuecomment.NeutralizeUntrustedInline` — which extends notifier.go's
  `sanitizeSubjectForCodeSpan` with fullwidth `< > & [ ] @`, a defanged `://`
  and `www.`, and a byte cap — inside ONE single-backtick code span, so HTML,
  links, autolinks and @-mentions in it are inert. No line mentions an actor,
  so none @-mentions anyone. The INTERNAL shadow row
  `merge_candidate_verdict_transfer_shadow` is DELIBERATELY not registered.
  `merge_candidate_verdict_false_transfer` never blocks a gate and is not a
  server_check concern.

- The merge-queue yield audit kind `merge_queue_yield_posted` (ADR-112 R5,
  E89.28 / #4632) has **no dedicated Notifier method**. It renders
  **data-drivenly** on the run's ISSUE thread (the living-anchor / status
  activity timeline, not the PR thread) through `activityCategories` +
  `renderActivityLine`, and its writer, the yield re-probe sweep in
  `server/merge_queue_yield_reprobe.go`, marks it with `notifyOperatorVisible`
  after the append. It is written ONCE per yield episode (keyed on
  `(entry_id, yielded_at)`, the dedup scan and append under the run's
  merge-intent lock), and only once the entry has stayed yielded longer than
  one pump tick. Line: "Merge queue: yielded its place in line
  (<yield_reason>); next step: <next_step> — detail `` `<detail>` ``". The
  reason and next step render only in their closed `[a-z_]+` shape (else
  `unknown`); `yield_detail` is UNTRUSTED forge-derived text, sanitised by the
  server's yield sanitiser before the append and rendered ONLY through
  `issuecomment.NeutralizeUntrustedInline` inside ONE code span. No line names
  an actor. The INTERNAL `merge_queue_yielded` (the yield and each reason
  transition) and `merge_queue_yield_cleared` (the resolution) rows are
  DELIBERATELY not registered.

- The auto-merge hold audit kind `auto_merge_held` (ADR-180, #5444) has **no
  dedicated Notifier method**. It renders **data-drivenly** on the run's ISSUE
  thread through `activityCategories` + `renderActivityLine`, and its writer,
  `recordAutoMergeHeld` in `server/operator_publication_hold.go`, marks it with
  `notifyOperatorVisible` after the append. It is written when Fishhawk does
  not enable forge auto-merge, and again only when the reason changes. The line
  is fixed text chosen by the closed reason code: "Auto-merge held: <why>;
  next step: <next step>" (`AutoMergeHeldText`). The detail, which carries the pull request link, stays in the
  audit row. No line names an actor.

- The merge-queue ejection, promote, withdraw-intent, train-invalidation and
  train-build audit kinds `merge_queue_ejected` (ADR-093 D4, E87.6 / #4297),
  `merge_queue_promoted` (ADR-093 D7, same issue; forward-registered, its
  writer is the promote verb), `merge_queue_intent_withdrawn` (ADR-112 R3,
  E87.17 / #4685), `merge_queue_candidate_invalidated` (ADR-150 D4 and D7,
  E115.3 / #5646; forward-registered, its writer is #5648) and
  `merge_queue_candidate_built` (ADR-150 D2, E115.5 / #5648) are
  **INTERNAL, deliberately-not-a-surface** rows: no Notifier method, NOT in
  `activityCategories`, nothing in `issuecomment` renders or posts them.
  `merge_queue_ejected` (`server/merge_queue_eject.go`) is written ONCE per
  ejected queue entry, by the settling call only, naming its reason, a
  `next_step` from a closed vocabulary (`await_delegated_fixup`,
  `fishhawk_fixup_stage`, `fishhawk_rebase_run_branch`, `fishhawk_merge_run`,
  `fishhawk_get_run_status`), `fixup_routed` (verify_failed only), and for a
  forge refusal `forge_reason` plus a sanitised, UNTRUSTED `forge_detail`.
  `merge_queue_intent_withdrawn` (`server/merge_queue_withdraw.go`) is
  appended INSIDE the withdraw-intent transaction when the operator settles a
  YIELDED entry `dropped` `intent_withdrawn`; its payload carries only this
  run's ids, intent and yield reason, never the untrusted `yield_detail`.
  `merge_queue_candidate_invalidated` is appended once per invalidated
  speculative-train candidate, on that candidate's own run chain, inside the
  invalidating store transaction (mergequeue's `InvalidationHook`); its
  payload names only that run's candidate, entry, position, creation train
  revision and head plus the closed D4 cause, never the triggering run or
  the C(k-1) / C(k) SHAs.
  `merge_queue_candidate_built` is appended once per built speculative-train
  candidate, on that candidate's own run chain, after the build is marked
  built; its payload is OWN-RUN fields only (`candidate_id`, `run_id`,
  `position`, `head_sha` = the entry's own head, `base_ref`,
  `train_revision`), never C(k-1), C(k) or another run's id or head
  (ADR-106). A train red never reaches this surface either: the train D6
  ejection's routed `stage_fixup_triggered` concern carries only this run's
  head, candidate id, position and a COUNT of the entries ahead, and the
  `candidate_id` that binds the fix-up's evidence rides the INTERNAL
  `merge_candidate_queue_settled` row, never `merge_queue_ejected`.
  Read them through `GET /v0/runs/{id}/audit`.

- The operator per-run dispatch hold kinds `run_dispatch_hold_set` and
  `run_dispatch_hold_cleared` (E110.50 / #5486, `server/run_dispatch_hold.go`)
  are **INTERNAL, deliberately-not-a-surface** rows: no Notifier method, NOT
  in `activityCategories`, nothing in `issuecomment` renders or posts them.
  Each records a set or clear of the run's dispatch hold (`{action, reason,
  actor}`). Since #4762 a set row may also carry its resolved `until_merged`
  targets (other runs' ids), so `run_dispatch_hold_set` is withheld whole from
  run-bound (`mcp:run:`) readers. A cleared row carries `clears_set_sequence`,
  the set row whose hold EPISODE it ends: an operator clear stamps the set it
  observed, and the server's `until_merged_satisfied` auto-clear (actor
  `system:dispatch-hold`) stamps the episode it evaluated. A legacy cleared row
  with no `clears_set_sequence` keeps latest-wins and ends every set before
  it. The active episode decides whether the host-dispatch marker refuses the
  run and its descendants (`server/docs/dispatch.md`). Read them through
  `GET /v0/runs/{id}/audit`.
  Since #5714 (E116.5, ADR-151 D2(a); vocabulary in
  `server/run_dispatch_hold_watch.go`) a set row also carries `setter`
  (`{kind, subject?, seat_id?, seat_generation?, delay_threshold_minutes?,
  campaign_id?, delay_key?}`, `kind` one of `watch`, `operator` or `human`; a
  row with no `setter` reads as `operator`, never as `watch`), `expires_at`,
  `evidence_paths` and `supersedes_watch_set_sequence`. A cleared row also
  carries `release` (`manual`, `expired`, `until_merged_satisfied` or
  `superseded`), `cleared_setter_kind`, `superseded_by_set_sequence` and
  `authority` (`{kind, basis, unverified}`), all same-run sequences, closed
  tokens or repository policy, so `run_dispatch_hold_cleared` stays run-bound
  readable. The keys are additive and still render nothing.
- The watch-set dispatch hold kinds `run_dispatch_hold_renewed`,
  `run_dispatch_hold_clear_refused`, `run_dispatch_hold_notice` and
  `run_dispatch_hold_delay_escalated` (#5714, ADR-151 D2(a); category
  constants and payload structs in `server/run_dispatch_hold_watch.go`) are
  **INTERNAL, deliberately-not-a-surface** rows: no Notifier method, NOT in
  `activityCategories`, nothing in `issuecomment` renders or posts them. The
  hold's mandatory notices and its bounded-delay escalation are delivered as
  crew messages (`crew-message-v1`), not as issue comments; these rows are
  only their durable record. WRITERS AND PAYLOADS:
  - `run_dispatch_hold_renewed` — the dispatch hold verb's `renew` action
    (`server/run_dispatch_hold.go`) replaced an active episode's expiry:
    `{renews_set_sequence, reason, expires_at, actor}`. Withheld from
    run-bound (`mcp:run:`) readers: it carries `expires_at`.
  - `run_dispatch_hold_clear_refused` — one refused clear, renew or
    supersede of a watch-protected episode per `(set_sequence, actor, code)`
    (guarded, so a repeated refusal adds no row): `{set_sequence,
    setter_kind, actor, code, action}`. Run-bound readable: same-run
    sequences, the actor and a closed code only.
  - `run_dispatch_hold_notice` — the claim / send-outcome protocol of one
    mandatory hold notice per `(act_sequence, recipient)`
    (`server/run_dispatch_hold_notice.go`, the shared model in
    `server/notice_obligation.go`, #6184): `{phase, act_sequence, act,
    recipient, attempt?, claim_sequence?, crew_sequence?, error_class?,
    dedupe_key?, retry_at?}`, `phase` one of `claimed`, `sent`, `failed` or
    `refused`. An obligation is OWED, SENT or REFUSED: only `message_invalid`
    is refused (terminal, never retried); every other failure (`send_failed`,
    and `lease_short`, written instead of a send whose claim lease has less
    than the minimum send window left) is a `failed` row whose `retry_at` is
    the claim's time + a capped backoff (30 s doubling to 30 min), and the
    obligation stays owed. A pre-#6184 `exhausted` row is read only as legacy
    (D60 Q2): it reopens the obligation unless its newest failed class is
    `message_invalid`. Every claim and outcome row carries the obligation's
    stable `dedupe_key`, also written as the notice detail's last line.
    Delivery is at-least-once: a failed outcome append, or a crash after a
    committed send and before its outcome row, re-sends once the claim's lease
    and backoff lapse; a recipient drops the duplicate by `dedupe_key`.
    Withheld from run-bound readers.
  - `run_dispatch_hold_delay_escalated` — the claim / send-outcome protocol of
    one bounded-delay escalation per `(delay_key, multiple)` on the key's
    anchor run (`server/run_dispatch_hold_delay.go`): `{phase, delay_key,
    multiple, threshold_minutes?, total_minutes?, seat_id?, seat_generation?,
    held_runs?, set_sequences?, attempt?, claim_sequence?, crew_sequence?,
    error_class?}`. The anchor is the run of the key's lowest-sequence settled
    watch-set row; each lower-sequence row that commits late can move it down
    once more, so at most 1 + the number of downward anchor moves escalations
    per `(delay_key, multiple)` are possible, each anchor escalating at most
    once per multiple.
    Withheld from run-bound readers: it names other runs.
  All four are interim ADR-106 registrations that take the mandatory
  run-bound flag with #4599. Read them through `GET /v0/runs/{id}/audit`.
- The watch clearance answer row `watch_clearance_answered` (E5717.1 /
  #6036; category constant, payload and builder in
  `server/watch_clearance_audit.go`) is an **INTERNAL,
  deliberately-not-a-surface** row: no Notifier method, NOT in
  `activityCategories`, nothing in `issuecomment` renders or posts it. It is
  the durable record of what the watch clearance answered for one trigger
  (`plan_submitted` or `scope_amendment_pending`) on the subject run's chain.
  It lands dark: phase 2 (#6037) is its first writer, after the locked commit
  returns. PAYLOAD `{run_id, trigger, amendment_id?, outcome, reason?,
  evidence[], code_overlaps[], docs_only_overlaps[], excluded_targets[],
  stale_targets[], untenanted_peers, overflow, clearance_id?,
  hold_sequence?, overlap_key?, seat_generation}`: each overlap is `{run_id,
  path_count}`, never the shared paths; `evidence` holds only closed tokens;
  an untenanted peer of a tenanted subject is a count, never an id. `outcome`
  is `clearance`, `unknown`, `hold_recommended`, `hold_withheld` or
  `clearance_stale`, or `hold_set` / `hold_released` after a committed act.
  Withheld from run-bound (`mcp:run:`) readers (it names other runs);
  readable by the watch seat and operators. An interim ADR-106 registration
  that takes the mandatory run-bound flag with #4599. The hold the clearance
  sets is the existing `run_dispatch_hold_set` row (marked `initiated_by:
  clearance_trigger`), and its operator notices are the existing hold notices
  (crew messages), so the clearance adds no issue comment.
- The `until_merged` operator page —
  `run_dispatch_hold_until_merged_unsatisfiable` (#4762) — is a
  **system-actor audit kind on the HELD run's chain that is PINGS-ONLY: no
  dedicated Notifier method, no `activityCategories` entry and no anchor
  timeline render**, withheld from run-bound readers. WRITER: the
  write-capable dispatch hold resolver (`server/run_dispatch_hold_until_merged.go`)
  when an `until_merged` target of the active episode can no longer merge,
  through a guarded append that writes one row per `(set_sequence,
  target_run_id)`; the hold stays set. The page fires detached, never inline
  on a read or marker path. PAYLOAD `{set_sequence, target_run_id, target_ref,
  target_pr_number?, reason}`, with `reason` one of `run_cancelled`,
  `run_failed` or `pr_closed_without_merge`. PROJECTION:
  `ping.go::pageClassEvents` turns it into the page-class kind
  `dispatch_hold_until_merged_unsatisfiable` ("⛔ This run's dispatch hold
  waits for PR #77 to merge, and it cannot: its run failed (`run_failed`). The
  hold stays set — clear it with `fishhawk_hold_dispatch` action `clear`, or
  revive the target with `fishhawk_revive_run`."). The body is built only from
  server-owned text: the target by `target_pr_number` when positive, else by
  its canonical run id, the reason phrase and token only for the closed set
  (otherwise "it can no longer merge"), and a per-reason revive remedy (none
  for `run_cancelled`). `target_ref` never renders, and the row carries no
  operator reason. A row without a positive `set_sequence` or a UUID
  `target_run_id` projects nothing. RESOLUTION: `pageEventResolved`
  (`untilMergedPageResolved`) treats it as resolved only when its episode
  ended: a `run_dispatch_hold_cleared` row whose `clears_set_sequence` equals
  the row's `set_sequence`, or a legacy cleared row (no `clears_set_sequence`,
  including an undecodable payload) with a later `Sequence`. A clear stamped
  for another episode never resolves it. Both `firePings` and the push
  channel's `firePushes` apply it. DEDUP: the ping by the row's `Sequence`.

- The split-filing resume attribution kind `split_filing_resume_requested`
  (#3925, `server/split_filing_resume.go`) is an **INTERNAL,
  deliberately-not-a-surface** row: no Notifier method, NOT in
  `activityCategories`, nothing in `issuecomment` renders or posts it. It is
  written once per ADMITTED operator resume of a split-proposal child filing,
  before any launch (`{stage_id, artifact_id, outcome, phase_count,
  already_filed, actor}`, same-run payload only); refusals write nothing. The
  resumed filing's own acceptance-carrier comment is the existing surface
  above. Children filed by hand carry no idempotency marker, so a resume files
  those phases again. Read it through `GET /v0/runs/{id}/audit`.

- The concern-defer audit kinds — `concern_deferred` and its corrective
  companion `concern_defer_failed` (#1202) — have **no dedicated Notifier
  method**, but as of E42.6 (#1789) `concern_deferred` renders **data-drivenly**
  on the living-anchor / status timeline through the `activityCategories` set +
  `renderActivityLine`, for example `Concern deferred to #42 (medium)`.
  Only a positive `issue_number` adds the follow-up reference. The
  reason and issue text stay out of the activity line. The corrective
  `concern_defer_failed` stays an internal-only kind. Nothing in `issuecomment`
  POSTS either (a timeline render, not a comment surface). The defer handler
  (`server/defer_concern.go::handleDeferConcern`,
  `POST /v0/concerns/{concern_id}/defer`) converts an open concern into a
  follow-up work item and transitions it to terminal `deferred`. Unlike the
  waiver's audit-before-mutation contract, defer is **audit-AFTER-transition**
  (a GitHub issue is a durable side effect, so the issue is filed first, the
  concern transitions, and only THEN is the success fact recorded): the handler
  writes `concern_deferred` with the acting token's subject + a kind selected
  from it (`user`/`agent`, as for waive) and payload `{concern_id, prior_state,
  reason, stage_kind, severity, category, issue_number, issue_url, issue_type,
  issue_title, issue_provider}` ONLY AFTER the state transition succeeds — so the
  entry is a fact, never an attempt. When the transition fails after a successful
  filing (a concurrent writer raced it), the handler appends ONLY the
  `system`-actor `concern_defer_failed` corrective entry `{concern_id,
  intended_state, actual_state, issue_number, issue_url, error}` (best-effort,
  naming the orphaned issue) and returns 422 — never a success `concern_deferred`
  entry for a transition that did not happen. Listed here only so a future reader
  grepping the audit categories doesn't mistake them for comment surfaces.
- The fix-up failure-recovery audit kind — `stage_fixup_recovered` (#788) — is an
  **internal, system-actor audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method. `server/fixup.go::maybeRecoverFixupFailure`
  writes it once when a FAILED fix-up re-dispatch is recovered back to the run's
  pre-fix-up review gate (the implement stage restored `failed → succeeded`/`awaiting_approval`
  and the re-parked review stage restored `pending → awaiting_approval`), with a
  `system` actor and payload `{stage_id, restored_state, restored_review_stage_id,
  restored_review_state, source_failure_category, source_failure_reason,
  delivered_nothing?, reopened_concern_ids?, concern_reopen_error?}` (the three
  optional keys are the #3395 round closure: `delivered_nothing` is present only
  when the `fixup_pushed` read succeeded, `reopened_concern_ids` only when at least
  one routed concern was rolled `addressed_pending → reopened`, and
  `concern_reopen_error` only when the reopen could not be attempted or partially
  failed). It is the
  durable record that a fix-up failure was absorbed without making the run a failed
  casualty. Listed here only so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.
- The fix-up push-success audit kind — `fixup_pushed` (#794) — has **no
  dedicated Notifier method**, but as of E42.6 (#1789) it renders
  **data-drivenly** on the living-anchor / status timeline through the
  `activityCategories` set + `renderActivityLine` (as "Fix-up pushed
  (`<files_changed_count>` files changed)"), and it is a **retained** row the
  anchor timeline curation keeps over informational rows under the 12-row cap.
  Nothing in `issuecomment` POSTS it (a timeline render, not a comment surface).
  `server/pullrequest.go::succeedFixupPushStage`
  writes it once (idempotency-guarded on `(stage_id, head_sha)`) when a fix-up
  re-dispatch reports `{outcome:"fixup_pushed"}` after committing onto the EXISTING
  PR branch, with a `system` (or operator, on the bearer path) actor and payload
  `{run_id, stage_id, branch, head_sha, base_sha, files_changed_count, auth_method}`.
  Since #1165/#1213 the payload additionally carries an optional `apply_path` field
  — one of `applied` | `agent` | `apply_failed_fellback` | `apply_failed_reset_failed`
  — present **only on the `fixup_pushed` variant** and only when the runner reports a
  recognized value (an absent or unknown value omits the key). It records whether the
  fix-up collapsed to a deterministic git-apply of the routed concerns' suggested
  patches or fell back to the agent.
  Since #5825 the payload, and the success ship's `pull_request_opened` payload
  (`server/pullrequest.go::handleShipPullRequest`, including its #1396 heal
  re-append), additionally carry an optional `patch_coverage_outcome` — one of
  `passed` | `not_applicable` | `skipped` | `failed` — the runner's nonce-attested
  patch-coverage outcome of the deciding full verify (ADR-157 D2(b)). The runner
  sends it only to a backend whose prompt response advertised
  `supports_patch_coverage_outcome`; an absent key omits it from the row, and an
  unrecognized value is recorded as `skipped`. It adds a payload key, not a
  comment surface: neither kind's rendering changes.
  It is the durable record of which commit the fix-up landed onto the open PR; it
  drives the fix-up stage's terminal transition but posts nothing to the issue
  thread (the existing PR's sticky status comment is refreshed via the separate
  `notifyOperatorVisible` hook — the #3406 marker, since `fixup_pushed` renders
  on the anchor timeline — not this audit kind). Mirrors the sibling `child_pushed`
  (#771). Listed here only so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.
- A successful decomposition child push (`child_pushed`, #771, #6199)
  refreshes the existing status via `notifyStatusUpdate`. The push and its
  `push_resume_checkpoint` carrier are audit-only. Neither adds an activity
  item, ping, comment or notifier method. The bounded `pr_body` and optional
  dispositions, byte counts and known omission (`pr_body_trace_unavailable`)
  supply consolidation context. A retry of the same stage and head does
  not refresh again. Expected digests, upload and dispatch associations,
  and the trace event itself stay out of comments and audit payloads. The
  authorized comparison and visibility limits are in
  [the API contract](api/v0.md#child-pr-handoff-adr-174).
- The fix-up no-changes audit kind — `fixup_no_changes` (#856) — is an **internal,
  system-actor audit kind, not an issue-comment surface**. Nothing in `issuecomment`
  posts it; it has no Notifier method.
  `server/pullrequest.go::succeedFixupNoChangesStage` writes it once per fix-up
  routing window (idempotency-guarded **window-keyed**, #5496, since no commit
  landed and there is no `head_sha` to dedup on: one row per
  `stage_fixup_triggered` window, a stage with no trigger falls back to
  stage-keyed, and a not-running stage with any row is a replay) when a fix-up
  re-dispatch reports
  `{outcome:"fixup_no_changes"}` after producing no changes on the EXISTING PR
  branch, with a `system` (or operator, on the bearer path) actor and payload
  `{run_id, stage_id, branch, base_sha, files_changed_count, auth_method}` (no
  `head_sha` — the branch tip is unchanged). It drives the fix-up stage's terminal
  transition and re-parks the review gate but posts nothing to the issue thread (the
  existing PR's sticky status comment is refreshed via the separate
  `notifyStatusUpdate` hook, not this audit kind). Mirrors the sibling `fixup_pushed`
  (#794) minus the new commit. Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface.
- The bounded conflict-resolution pass audit kinds — `stage_conflict_resolution_triggered`,
  `stage_conflict_resolution_failed` and `conflict_resolution_pushed` (E64.62 / #3202)
  — are **internal, system-actor audit kinds, not issue-comment surfaces**. Nothing in
  `issuecomment` posts them and none has a Notifier method.
  `stage_conflict_resolution_triggered` is the rebase verb's 202 arm's durable
  authorization marker AND the pass's OWN budget counter (ceiling 1) — the fix-up
  counter never reads or writes it, which is what makes the budget separation
  structural rather than asserted. `server/conflictresolution.go::maybeRecover-
  ConflictResolutionFailure` writes `stage_conflict_resolution_failed` (payload
  `{stage_id, branch, base_ref, expected_head_sha, pass, reason}`, carrying the
  runner's NAMED refusal reason) when a pass is refused; that entry CONSUMES the
  trigger it follows, so an ordinary later fix-up on the same stage is served
  `conflict_resolution=false` rather than being hijacked into a pass against a
  repository that is not mid-merge. `server/pullrequest.go::succeedConflict-
  ResolutionPushStage` writes `conflict_resolution_pushed` once (idempotency-guarded
  **stage-keyed**, since the pass has a ceiling of one) when the runner reports
  `{outcome:"conflict_resolution_pushed"}` after pushing its single merge commit onto
  the EXISTING PR branch, and only after the ADR-141 forge check confirms (or skips)
  the head AND the stage carries a live trigger (#3806). The recorded row carries
  payload `{run_id, stage_id, branch, head_sha, base_sha, files_changed_count,
  auth_method}`, plus, when the runner reported a resolution summary (#4795),
  `resolved_paths`, `resolved_paths_truncated` and either
  `resolution_diff_artifact_id` / `resolution_diff_sha256` / `resolution_diff_bytes`
  (the redacted `conflict_resolution_diff` artifact) or
  `resolution_diff_unavailable: resolution_diff_store_failed` — never patch text.
  The report then starts a full-diff `conflict_resolution` implement-review round,
  or appends the INTERNAL `conflict_resolution_review_skipped` row
  `{run_id, stage_id, head_sha, base_sha, reason (resolution_docs_only |
  decomposed_parent), resolved_paths, diff_secret_groups?, suppressed_hit_count?}`
  (no issue comment; `diff_secret_groups` counts only the FRESH diff-secret
  groups this report raised — groups already on record and suppressed hits are
  excluded — and `suppressed_hit_count`, beside it when > 0, counts the hits
  the allowlist suppressed, #5230); a report with no live trigger answers `409
  conflict_resolution_not_live` and writes NO audit row (WARN only). The recorded
  entry ALSO consumes the trigger, exactly as the failure entry does: either terminal outcome settles the pass, so a later ordinary
  fix-up on the stage is served `conflict_resolution=false` whether the pass was refused
  or succeeded. It drives the stage's terminal transition and
  re-parks the review gate — a mechanical resolution is not a substitute for review —
  but posts nothing to the issue thread (the existing PR's sticky status comment is
  refreshed via the separate `notifyStatusUpdate` hook). Mirrors the sibling
  `fixup_pushed` (#794). Listed here only so a future reader grepping the audit
  categories doesn't mistake them for comment surfaces.
- The mid-stage scope-amendment audit kinds — `scope_amendment_requested` /
  `scope_amendment_decided` (#961) / `scope_amendment_lapsed` (#4127) — have
  **no dedicated Notifier methods**. `scope_amendment_requested` stays an
  internal-only kind (it doubles as the page-class ping trigger + the
  `fishhawk_await_audit` anchor), and `scope_amendment_lapsed` (one system
  entry per undecided request lapsed when its stage succeeds / is cancelled /
  superseded or its run succeeds / is cancelled, written by
  `backend/internal/scopeamendment`) is
  a further internal-only kind, deliberately NOT in `activityCategories` (the
  startup backfill would otherwise render activity lines onto every stale
  run's anchor), but as of E42.6
  (#1789) `scope_amendment_decided` renders **data-drivenly** on the
  living-anchor / status timeline through the `activityCategories` set +
  `renderActivityLine` (as "Scope amendment approved: `<reason>`" / "Scope
  amendment rejected: `<reason>`", branching on the payload `decision`), and it
  is a **retained** row the anchor timeline curation keeps over informational
  rows. Nothing in `issuecomment` POSTS either (a timeline render, not a comment
  surface).
  `server/scope_amendment.go` writes the requested entry (agent actor, payload
  `{amendment_id, paths, reason, remaining_budget}`, plus the optional #983
  headroom pair `effective_scope_files_after_approval` + `max_files_changed` when
  a cap resolves, plus — when the #2540 deadline derivation does NOT fail open —
  the deadline observability pair `stage_deadline_seconds_remaining` +
  `amendment_poll_window_seconds` (display numbers only, never a refusal — #2540
  approval condition 1); a fail-open derivation carries neither, keeping the base
  key set byte-identical)
  when the implement agent files a mid-stage scope amendment request, and the
  decided entry (user actor, payload `{amendment_id, decision, reason,
  decided_by}`) when the operator approves or denies it. The requested entry doubles as the operator's `fishhawk_await_audit`
  anchor (#977); delivery to the agent is poll-based (the agent polls the GET
  endpoint), so no comment surface is involved. Listed here only so a future reader
  grepping the audit categories doesn't mistake them for comment surfaces.
  On a decomposition child the requested and decided entries also carry an
  optional `slice_ownership` key (#4679: `slice_index`, `ancestor_slices`,
  `ancestor_owned`, `conflicts`, `checked`, plus `error` on the request-time
  fail-open `checked: false` record); a non-child run's payload is unchanged
  (key absent). A fourth kind, `scope_amendment_refused` (#4679), is written by
  `server/scope_amendment.go` (`server/slice_ownership.go`) when the
  slice-ownership guard refuses a child's amendment — phase `request` (agent
  actor, `{phase, paths, reason, slice_ownership}`, no row created), phase
  `decide` (user actor, `{phase, amendment_id, paths, slice_ownership}`, the
  row stays pending), or, since #4798, phase `resume` or
  `scope_completeness_amend` (user actor, `{phase, paths, reason,
  slice_ownership}`, no row created). It is internal-only: no Notifier method, NOT in
  `activityCategories`, and withheld from run-bound audit reads.
- The amendment-pending park kinds (#5412) — `stage_amendment_parked` and
  `stage_amendment_park_resumed` — are **INTERNAL audit kinds, not issue-comment
  surfaces**: no Notifier method, NOT in `activityCategories`, nothing in
  `issuecomment` posts them. `server/amendment_park.go` writes the parked entry
  (system actor on the signed runner path; payload `{run_id, stage_id, attempt,
  pending_amendment_ids, reported_amendment_ids, amendments, checkpoint_ref,
  checkpoint_sha, reason, resume, auth_method}`) in the same transaction as the
  running → `awaiting_scope_decision` park, and the resumed entry (payload
  `{run_id, stage_id, amendment_ids, decisions, decided_by}`) in the same
  transaction as the move to `pending` when the last pending amendment is
  decided. Both are run-bound-readable (ADR-106 interim intent). The park adds
  no issue-comment surface; the existing `scope_amendment_decided` activity line
  already records each decision.
- The scope-completeness park/decision audit kinds — `scope_completeness_parked`,
  `scope_completeness_exempted`, `scope_completeness_amended`, and
  `scope_completeness_failed` (#1231/#2501/#2548/#2591) — are
  **internal audit kinds, not issue-comment surfaces**. Nothing in `issuecomment`
  posts them; they have no Notifier methods.
  `server/pullrequest.go::parkScopeCompletenessStage` writes the parked entry
  (system actor, or operator on the bearer path; payload `{run_id, stage_id,
  branch, head_sha, base_sha, verified_tree_sha, missing_paths,
  unsatisfied_assertions, build_required_paths, owning_slices, auth_method}`,
  plus the optional `pr_title` / `pr_body` keys below)
  when the runner reports `{outcome:"scope_park"}` — the implement stage's ONLY
  committed-tree gate shortfall was the missing-declared-scope-file check (#1151),
  an unsatisfied binding assertion (#1171/#2501), or — on a DECOMPOSED CHILD only —
  build-required scope drift (#2548); exactly one of `missing_paths` /
  `unsatisfied_assertions` / `build_required_paths` is populated — and it
  pushed the verified commit to the run branch (for a child: its own sole-writer
  slice branch), parking in
  `awaiting_scope_decision`. On the build-required class `owning_slices` attributes
  each path to the sibling sub-plan that declares it in the parent's approved
  decomposition, so the operator is told WHICH slice boundary was cut; that class is
  exempt-INELIGIBLE (its committed tree is red by construction) and its only
  admissible decision is `fail`.
  The **`pr_title` / `pr_body`** payload keys (#2570) are the AGENT-AUTHORED
  pull-request text the parking pass resolved, written ONLY when the runner
  reported them non-empty — a park with no agent PR description omits both keys
  entirely, so every pre-#2570 parked payload is byte-identical. The park ROW
  carries the same text (`run.ScopeCompletenessPark.PRTitle`/`PRBody`, additive
  JSONB, no migration) and is the primary carrier; these keys are the legacy-row
  fallback `server/prompt.go::resolveHeldCommitExemption` reads when a park row
  predates the struct fields, the same ladder shape #2563 uses for `base_sha`.
  They exist because an exempt resume runs NO agent and so writes no
  PR-description handoff — without them the resumed PR opened as
  `chore: fishhawk implement stage <id>` with no summary, no test plan and no
  `Closes` reference, leaving the trigger issue open on merge. `pr_body` excludes
  the Fishhawk attribution footer: the runner that OPENS the pull request appends
  it exactly once.
  `server/scope_completeness.go::handleDecideScopeCompleteness`
  writes the exempted entry (user actor; payload `{run_id, stage_id, decision,
  reason, decided_by, held_commit_sha, run_branch, verified_tree_sha,
  missing_paths, unsatisfied_assertions, build_required_paths, owning_slices,
  gate_evidence}`) when an operator accepts
  the already-committed tree — the stage returns to dispatch and the held commit's
  PR is then opened with no agent re-run — and the failed
  entry (user actor; payload `{run_id, stage_id, decision, reason, decided_by,
  missing_paths, unsatisfied_assertions, build_required_paths, owning_slices}`)
  when an operator rejects the exemption and the stage drops to
  category-B. On BOTH decision entries `build_required_paths` and `owning_slices`
  are present ONLY when the decided park carries a non-empty build-required
  class, so a missing-paths or binding-assertion park's decision payload is
  byte-identical to its pre-#2548 shape; in practice only the `failed` entry can
  carry them, since `exempt` refuses that class before writing anything.
  The `gate_evidence` field on the exempted entry reuses the #1153
  channel so a downstream implement-review gate reads the shortfall as
  operator-exempted rather than re-failing on it.
  The same handler writes the **amended** entry (E67.18 / #2591; user actor;
  payload = the failed entry's key set PLUS `paths` and `amendment_id`,
  plus `owning_slices` when the owner-slice guard RESOLVED an attribution,
  plus `owner_attribution_unresolved` / `owner_unresolved_paths` /
  `acknowledged_owner_unresolved` ONLY when the operator explicitly
  acknowledged unresolvable ownership) when an operator AMENDS the parked
  stage's effective scope with the paths it actually needed and the stage
  resumes to `pending`, so the agent re-runs against the wider scope. The
  additional keys are written on this category ONLY, so both older decision
  payloads stay byte-identical. `amendment_id` names the pre-approved #961
  scope-amendment row the widening landed on and is STABLE across a retry —
  the amend reuses its own orphaned row rather than minting a second, and the
  per-stage amend cap counts DISTINCT `amendment_id`s rather than raw entries.
  The amended entry is not only a record: `server/prompt.go::resolveHeldCommitExemption`
  walks it in the decision-plus-invalidator set below, so an amend DEMOTES a
  stale `exempted` decision on the same stage (an amend means "do not ship this
  tree"). That is why its append is BLOCKING — a failure returns 500
  `amend_unrecorded` and leaves the stage parked. Delivery to the operator is
  poll-based via `fishhawk_get_run_status` / `next_actions` (sibling slice); no
  comment surface is involved. Listed here only so a future reader grepping the
  audit categories doesn't mistake them for comment surfaces.
- The supplemental scope-exemption audit kind — `scope_files_exempted` (#1218) —
  is an **internal, audit-only kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method. It is the **supplemental
  post-seal audit row** (NOT an issue comment) the success pull-request handler
  (`server/pullrequest.go::handleShipPullRequest`) writes via
  `AuditRepo.AppendChained` — best-effort (a nil `AuditRepo` or append failure
  WARNs and never unwinds the upload) — ONLY when a success ship carries
  `supplemental_scope_exemptions`, i.e. after a base-rebase re-invoke. On that
  path the runner reloads the re-invoked agent's freshly-validated scope
  self-exemptions AFTER the trace bundle (which folds the FIRST attempt's
  exemptions into its own bundle-sealed `scope_files_exempted` gate_evidence
  event) already sealed and shipped under #742 forward gating, so this row
  re-surfaces the re-invoke exemption delta the sealed bundle could not carry.
  The actor is the request's `actorKind`/`actorSubject` (`system`, or operator on
  the bearer path) and the payload is `{run_id, stage_id, exemptions:[{path,
  reason}], origin:"base_rebase_reinvoke", auth_method}` — the `origin` marker
  distinguishes this re-invoke re-emission from the bundle-sealed first-attempt
  event. The implement-review gate_evidence does NOT also receive this delta: the
  review is dispatched at trace-upload time, strictly BEFORE the re-invoke, so
  re-feeding it would require re-dispatching the review or re-sealing the bundle —
  both precluded by #742 forward gating (the gate_evidence half is deferred to
  #1250). Listed here only so a future reader grepping the audit categories
  doesn't mistake it for a comment surface.
- The operator-vouch audit kind — `operator_commit_vouched` (ADR-035, #1044) — is an
  **internal, user-actor audit kind, NOT an issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method. `server/vouch.go::handleVouchCommit`
  writes `{run_id, vouched_sha, reason}` for the operator's lineage declaration.
  Only a verified advance also carries `prior_head_sha` and
  `head_advance_verified: true`, binding that prior to that vouched SHA.
  The vouch does **not** refresh the sticky status comment. The #1067 living anchor
  comment projects the entry via the audit chain like any other category. Listed here
  only so a future reader grepping the audit categories doesn't mistake it for a comment
  surface.
- The audit-check publish-health audit kinds — `audit_check_publish_degraded` /
  `audit_check_publish_recovered` (#993) — are **internal, system-actor audit
  kinds, not issue-comment surfaces**. Nothing in `issuecomment` posts them; they
  have no Notifier methods. `server/checks.go::auditCheckPublishDegraded` writes
  the degraded entry (system actor, payload `{head_sha, attempts, last_error}`)
  exactly once per failure episode when the `fishhawk_audit_complete` Check Run
  publish has failed `auditcheckpublisher.DefaultDegradedThreshold` consecutive
  times for a `(run_id, head_sha)`, and `auditCheckPublishRecovered` writes the
  paired recovered entry (payload `{head_sha, attempts}`) on the successful
  publish that closes the open episode. Run-surface visibility comes from
  `fishhawk_get_run_status` / the SPA reading run-chain entries generically; an
  issue-comment mirror would be a separate follow-up surface. Listed here only so
  a future reader grepping the audit categories doesn't mistake them for comment
  surfaces.
- The self-consistency invariant kind — `invariant_violation` (#764) — is an
  **internal, system-actor audit kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method.
  `invariantmonitor.Ticker.checkReviewPRInvariant` writes it from the periodic
  invariant monitor when a run is parked at its review gate (`awaiting_approval`)
  with a null/empty `pull_request_url` despite its workflow intending to open a PR
  (the #742 shape) — a `system` actor and payload `{kind, run_id, reconciled:false}`.
  It is the durable, indexable record (paired with a structured WARN log) that a
  loop-state inconsistency was detected and surfaced for operator action; the
  monitor mutates nothing on this class. Matches the `dispatch_watchdog_elapsed` /
  `children_settled` precedent. Listed here only so a future reader grepping the
  audit categories doesn't mistake it for a comment surface.
- The pull-request open-failure audit kind — `pull_request_failed` (#742) — is an
  **internal, audit-only kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method.
  `server/pullrequest.go::failPullRequestStage` writes it via
  `AuditRepo.AppendChained` with category `pull_request_failed` when the runner
  reports `{outcome:"failed"}` to `POST /v0/runs/{run_id}/pull-request` — the
  commit/push/PR-open step failed after the trace gate left the implement stage in
  `running`. The actor is the request's `actorKind`/`actorSubject` (`system`, or
  operator on the bearer path) and the payload is `{run_id, stage_id, category,
  reason, auth_method}`, plus the optional `push_checkpoint` key below. It pins
  the runner's failure category (C retryable via `failed → pending`, B parks for
  re-scope) and reason into the chain so the run never reaches
  `review:awaiting_approval` with a null PR. Listed here only so a
  future reader grepping the audit categories doesn't mistake it for a comment
  surface.
  The **`push_checkpoint`** payload key (#2169) is the PR-OPEN CHECKPOINT:
  `{branch, head_sha, base_sha, verified_tree_sha}` — plus the optional
  `pr_title` / `pr_body` (#2570), the agent-authored pull-request text the
  failing pass resolved, each written only when non-empty so a pre-#2570
  checkpoint payload is byte-identical and neither is enforced in `validate()`
  for the same stranding reason as the coordinates. `resolvePushCheckpointResume`
  reads them back and serves them as `held_commit_pr_title` /
  `held_commit_pr_body`, so the resumed PR is a real one rather than the
  placeholder. Present ONLY when the
  reported failure happened AFTER `CommitAndPush` already landed the
  gate-verified commit on the run branch (a PR-open failure, or an artifact-ship
  failure once the PR was open), and only when the report carries BOTH a
  non-empty `branch` and `head_sha` — a half-populated report records no
  checkpoint at all, and `validate()` is deliberately NOT tightened to reject
  one, because a 400 there would strand the implement stage in `running`. It is
  read back at the next dispatch by
  `server/prompt.go::resolvePushCheckpointResume`, which — when this entry is
  still the stage's NEWEST across `pull_request_failed` /
  `pull_request_opened` / the four `scope_completeness_*` kinds /
  `fixup_pushed` / `child_pushed` — emits the held-commit prompt fields plus
  `held_commit_resume_kind:"pr_open"` so the runner re-attempts ONLY the
  idempotent `OpenPR` from the pushed head, with no agent re-invocation. A
  pre-push failure omits the key entirely, keeping that payload byte-identical
  to the pre-#2169 shape. `pull_request_failed` remains an internal audit kind
  either way: the checkpoint adds a payload key, not a comment surface, and
  nothing in `issuecomment` posts it.
- The required-review recovery kinds — `review_obligation_checkpoint` and
  `supplemental_review_started` (ADR-140 D8, D9, #5047) — are **internal audit
  kinds and prompt or resolver hints, not issue-comment surfaces**. They render no
  comment and have no Notifier methods. `server/review_recovery.go` writes both:
  `recordReviewObligationCheckpoint` stores a known-required failure report under
  the first with `{run_id, stage_id, resume_kind, push_checkpoint{..., review_obligation}}`,
  and `allocateSupplementalPass` records a gating pass's start under the second
  with `{run_id, stage_id, stage_attempt, head_sha, configured_agents,
  required_paths, origin, pass_key}`. The producers are the review-recovery
  helpers, the pull-request route that reports the obligation, and the gating
  dispatcher in `server/trace.go`. The same work adds keys to rows that remain
  internal: `review_obligation` on a `scope_completeness_parked` payload and on a
  `pull_request_failed` or `push_resume_checkpoint` known-none `push_checkpoint`,
  `required_review_base_sha` on a withheld-base park, and `stage_attempt` on a
  gating supplemental `implement_reviewed`. That last row is still the
  Agent-review PR review source above; the added key changes no rendered comment,
  and every non-gating verdict keeps its bytes.
- The detached-dispatch reaper failure kind — `dispatch_reaper_failed` (#1747) —
  is an **internal, audit-only kind, not an issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method.
  `server/reap_failure.go::handleReapStageFailure` writes it via
  `AuditRepo.AppendChained` when the `fishhawk_dispatch_stage` reaper (in the MCP
  host) reports a spawned runner that exited non-zero BEFORE reporting a terminal
  stage state to `POST /v0/runs/{run_id}/stages/{stage_id}/reap-failure` — the
  case that otherwise leaves the stage stuck `dispatched` forever (`retry_stage`
  422s, no audit). The actor is `system` and the payload is `{run_id, stage_id,
  failure_category, reason, detail, exit_code, reported_at, auth_method}`. It is
  the eager, event-driven complement to the off-by-default dispatch watchdog and
  mirrors its `dispatch_watchdog_elapsed` precedent (FailStage category-C →
  chained audit → orchestrator Advance). The endpoint is idempotent — a report
  against an already-terminal stage writes NO entry, with the one named
  exception below. Listed here only so a future reader grepping the audit
  categories doesn't mistake it for a comment surface.
- The unshipped-acceptance-verdict kind — `acceptance_verdict_unshipped`
  (E72.11 / #3447) — is likewise an **internal, audit-only kind, not an
  issue-comment surface**. Nothing in `issuecomment` posts it; it has no
  Notifier method (the status-comment refresh rides the existing
  `notifyStatusUpdate`). `server/reap_failure.go::recordAcceptanceVerdictUnshipped`
  writes it via `AuditRepo.AppendChained` from the reap-failure handler's
  already-terminal branch when the reaper's report lands against a
  `succeeded` ACCEPTANCE stage with no stage-scoped
  `acceptance_outcome_recorded` entry newer than its latest
  `acceptance_dispatched` / `acceptance_reopened` anchor — the runner's verdict
  ship failed (a 413 `body_too_large`) after the trace upload had already
  settled the stage. The actor is `system`, the entry is stage-scoped, and the
  payload is the shared reap key set `{run_id, stage_id,
  failure_category, reason, detail, exit_code, reported_at, auth_method}` (the
  operator `dispatch_reaper_failed` row adds the #4816 episode keys `failed_at`
  + `retry_ordinal` on top; the marker does not). It
  transitions nothing and never Advances. It is READ by the acceptance gate
  (`acceptanceVerdictUnshippedLive`: live iff newer than the stage's anchor and
  than any stage-scoped outcome → gate state `acceptance_verdict_unshipped`,
  non-merge-admitting), by the drive observer (`drive.RuleAcceptanceVerdictUnshipped`
  park, `read_acceptance_audit`) and by the MCP `next_actions` classifier
  (`acceptance_verdict_unshipped` state: `fishhawk_list_audit` →
  `fishhawk_retry_stage`, never the merge ritual). One marker per validation
  episode: a live marker suppresses a second append, and a retry re-open +
  re-dispatch retires it by construction.
- The gating-reject PR-close audit kind — `pull_request_closed_after_review_reject`
  (#877) — is an **audit kind, not a triggering-issue comment surface**, but it
  DOES post a best-effort comment to the closed PR thread (not via the
  `issuecomment` package — directly via `githubclient.CreateIssueComment`, which
  GitHub routes through the issues endpoint a PR shares). A gating agent
  implement-review (human==0) reject fails the implement stage category-B
  synchronously during the raw-trace upload, BEFORE the runner — which has no view
  of that verdict — opens its PR and POSTs to
  `POST /v0/runs/{run_id}/pull-request`. By then the stage is terminally failed,
  so the PR artifact + `pull_request_opened` audit stay honestly recorded but the
  change will never merge, leaving a dangling open PR.
  `server/pullrequest.go::closePRAfterGatingReject` detects that exact state
  (implement + `failed` + category-B + the `implement_review_rejected` reason
  prefix, the same const the trace failure site stamps), posts the short
  explanatory PR comment, closes the PR via `githubclient.ClosePullRequest`
  (`PATCH .../pulls/{number}` state=closed), then writes this audit entry with a
  `system` actor and payload `{run_id, stage_id, artifact_id, pr_number, pr_url,
  failure_reason}`. The whole step is fail-open: GitHub unconfigured, a nil
  installation id, an unparseable repo, or a close error WARNs and skips (the
  stage is already failed — a failed close must never 500 the handler), and the
  audit entry is written only after a successful close. Closing a PR leaves its
  head branch intact (branch cleanup is out of scope). Listed here so a future
  reader grepping the audit categories understands both its close-comment side
  effect and that it is NOT a triggering-issue surface.
- The run-branch lineage violation kind — `foreign_commit_on_branch` (ADR-035,
  #858) — is an **internal, audit-only kind, not an issue-comment surface**.
  Nothing in `issuecomment` posts it; it has no Notifier method. It is written
  under category `invariant_violation` (shared with the invariant monitor) by a
  `system` actor: `server/lineage.go::recordForeignCommitViolation` calls
  `AuditRepo.AppendChained` when the branch-lineage guard detects a commit on
  the run branch that is not attributable to any of the run's own reported head
  SHAs. The payload is `{kind, run_id, stage_id, offending_sha, head_sha}`. The
  guard also fails the implement stage category-B and fires the sticky status
  comment (`notifyStatusUpdate`), but the audit kind itself posts nothing.
  Listed here only so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.
- The push-report refusal kind — `reported_head_mismatch` (ADR-141, #5053, #4870)
  — is an **internal, audit-only kind, not an issue-comment surface**, beside
  `foreign_commit_on_branch`. Nothing in `issuecomment` posts it; it has no Notifier
  method. It is written best-effort under category `invariant_violation` by a
  `system` actor: `server/reported_head.go::refuseUnverifiedReportedHead` calls
  `AuditRepo.AppendChained` when a fix-up, conflict-resolution or acceptance-scenario
  report disagrees with forge state. The payload is `{kind, run_id, stage_id,
  outcome, reason, reported_head, reported_base, reported_branch, forge_pr_head,
  forge_branch, forge_tip, forge_parents}`, with those values bounded for diagnostics.
  It can be a benign head-movement race and is not proof of misconduct. The refusal
  also fires the sticky status comment (`notifyStatusUpdate`) under the existing
  `lineage_violation` source, but the audit kind itself posts nothing. Runs with no
  forge client or installation skip the check, so its absence does not show a head
  was verified.
- The run-branch reset kind — `branch_reset` (ADR-035, #867) — is an
  **internal, audit-only kind, not its own issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method. It is written under its
  own category `branch_reset` by an **operator** actor:
  `server/reset_branch.go::handleResetRunBranch` calls `AuditRepo.AppendChained`
  after it force-rewinds a run/PR branch back to its last run-authored HEAD,
  dropping a foreign commit pushed on top. The payload is `{run_id, pr_number,
  branch, dropped_offending_sha, reset_to_sha, prior_head_sha, reason,
  recovery_note}` (plus `reparked_review_stage_id` when a review stage was
  re-parked). The handler DOES refresh the sticky status comment afterward
  (`notifyStatusUpdate(runID, "branch_reset")` → the `status_update` surface in
  the table above, same comment id, edits in place), but the `branch_reset`
  audit kind itself posts nothing. Listed here so a future reader grepping the
  audit categories doesn't mistake it for a comment surface.
- The run-branch base-advance kind — `branch_rebased` (E64.23, #3125) — is an
  **internal, audit-only kind, not its own issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method. It is written under its
  own category `branch_rebased` by `server/rebase_branch.go::advanceRunBranch`
  (via `writeBranchRebasedAudit` → `AuditRepo.AppendChained`) after it advances
  a run/PR branch onto its declared base — a forge-side MERGE of the base INTO
  the run branch (REST exposes no rebase primitive), leaving a merge commit. The
  actor is a parameter: the invoking **operator** when `handleRebaseRunBranch`
  (`fishhawk_rebase_run_branch`) calls it, and the **system** actor
  `system:merge-candidate-verify` when the ADR-092 merge-candidate queue
  auto-advances an admitted PR. The payload is `{run_id, pr_number, branch,
  base_ref, prior_head_sha, new_head_sha, merge_commit_sha, already_up_to_date,
  reason, mechanism_note, base_tip_sha, clean_verified}` — the last two ALWAYS
  written (ADR-112 R1(a)(ii), #4619): `base_tip_sha` is the base ref's tip read
  immediately before the merge (`""` when no merge was attempted or the read
  failed) and `clean_verified` is true only when the merge commit's parents
  were read back as exactly `[prior_head_sha, base_tip_sha]` (false on the
  already-up-to-date arm and on every unverifiable advance; a legacy row
  without the key is never a clean advance) (plus `reparked_review_stage_id` when a review stage
  was re-parked, and `post_merge_head_read`, `post_merge_observed_head_sha`,
  `post_merge_read_attempts` when the call performed the merge). Sibling of
  `branch_reset` above, and like it the advance DOES refresh the sticky status
  comment afterward
  (`notifyStatusUpdate(runID, "branch_rebased")` → the `status_update` surface
  in the table above, same comment id, edits in place), but the
  `branch_rebased` audit kind itself posts nothing. Listed here so a future
  reader grepping the audit categories doesn't mistake it for a comment
  surface.
- The work-item filing kind — `work_item_filed` (#1005) — is an **internal,
  audit-only category, not an issue-comment surface**. Nothing in `issuecomment`
  posts it; it has no Notifier method. It is written under its own category
  `work_item_filed` by the acting caller (`actor_kind` resolved from the token
  subject per ADR-040 D4 — `agent` for the operator-agent role instance, `user`
  otherwise): `server/workitems.go::auditWorkItemFiling` calls
  `AuditRepo.AppendChained` after `POST /v0/work-items` files a work item, but
  ONLY when the request's `run_id` names a run that is in flight (non-terminal).
  The payload is `{type, title, provider, created_url, created_number,
  applied_labels, board_column, status, defaulted_labels,
  missing_label_namespaces}` — the last two carrying the #1616 label-completeness
  report (system-added labels the caller did not supply, and any required
  namespace still absent). The write is best-effort — filing
  succeeds with no `run_id` (the operator-agent follow-up filing path), and an
  append failure never fails the response since the item is already filed. No
  sticky status comment is refreshed. Listed here so a future reader grepping
  the audit categories doesn't mistake it for a comment surface.
- The alert-ingress kinds — `alert_incident_filed` and
  `alert_incident_occurrence` (E35.4 / #1601, ADR-053 option A) — are
  **global-chain audit-only categories, not issue-comment activity
  categories**. Nothing in `issuecomment` posts them; they have no Notifier
  method and are absent from `activityCategories`. They are written by
  `server/alert_trigger.go::auditAlertIncident` via
  `AuditRepo.AppendGlobalChained` (an incident belongs to no run) under the
  attribution-only subject `AlertRunSubject`, for an ACCEPTED alert only: a
  rejected request is never audited, so an unauthenticated caller cannot
  append to the chain. `alert_incident_filed` carries `{source, repo,
  fingerprint, severity, issue_number, issue_url, auto_start}` (plus
  `dedup_claim_lost` when set); `alert_incident_occurrence` carries `{source,
  repo, fingerprint, issue_number, occurrences}`. Best-effort: an append failure
  is WARN-logged and never fails the response, since the issue or comment
  already landed. The egress surfaces themselves are the two "Alert incident
  issue" / "Alert occurrence comment" rows in the table above.
- The refinement-gate decision + edit kinds — `refinement_draft_approved`,
  `refinement_draft_rejected`, and `refinement_draft_edited` (#1593, ADR-052
  option A) — are **internal, global-chain audit-only categories, not
  issue-comment surfaces**. Nothing in `issuecomment` posts them; they have no
  Notifier method. They are written by the acting caller (`actor_kind` = `user`)
  in `server/refinement.go`'s E34.2 preview + approval gate handlers via
  `AuditRepo.AppendGlobalChained` (a refinement session is not a run, so the
  entry rides the global chain with `run_id` NULL). The `_approved` / `_rejected`
  entry carries `{session_id, draft_id, revision, content_hash, reason}`; the
  `_edited` entry carries `{session_id, draft_id, revision, origin,
  content_hash}`. Unlike `work_item_filed`, the write is NOT best-effort: the
  audit entry IS the gate's record, so it is appended BEFORE the decision/edit is
  persisted (durable-before-state-change) and an append failure fails the request
  `500` with nothing persisted — no gate action is ever unaudited. Listed here so
  a future reader grepping the audit categories doesn't mistake them for comment
  surfaces.
- The refinement filing-executor kind — `refinement_filing_completed` (#1594,
  ADR-052 filing half, E34.3) — is likewise an **internal, global-chain
  audit-only category, not an issue-comment surface**. Nothing in `issuecomment`
  posts it; it has no Notifier method. It is written by the acting caller
  (`actor_kind` = `user`) in `server/refinement_file.go`'s filing handler via
  `AuditRepo.AppendGlobalChained` once the approved draft's epic + children have
  all filed and the epic passed the epic-children round-trip. The entry carries
  `{session_id, draft_id, content_hash, repo, epic_number, child_numbers,
  verified}`. Like the decision/edit kinds the write is NOT best-effort: it is
  appended BEFORE the filing session's `completed_at` is flipped
  (durable-before-state-change), so an append failure fails the request `500`
  with the session left open for a retry — the session close is never unaudited.
  Listed here so a future reader grepping the audit categories doesn't mistake it
  for a comment surface.
- The captain-record kinds — `captain_assigned`, `captain_claimed`,
  `captain_handover_offered`, `captain_handover_withdrawn` and
  `captain_relinquished` (E76.2 / #3765, ADR-083 #3751) — are **internal,
  global-chain audit-only categories, not issue-comment surfaces**. Nothing in
  `issuecomment` posts them, they have no Notifier method, and none is in
  `issuecomment`'s `activityCategories`: the captain record is REPO-scoped and
  belongs to no run, so there is no run thread to render a handover on (the
  `digest_marked_read` precedent). They are written by
  `backend/internal/captain`'s `Store.Apply` via `audit.AppendGlobalChainedTx`
  inside the same advisory-locked transaction that read and validated the
  record, and the current captain is DERIVED from them (`captain.Derive`) —
  never stored. A `captain_claimed` entry carries `page_pending: true`: the
  obligation to page the previous captain is RECORDED on the entry here, and
  DELIVERED by E77.6 #3740 / E60.3 #2292 — this surface sends nothing. Listed
  here so a future reader grepping the audit categories doesn't mistake them for
  comment surfaces.
- The crew-message kinds — `crew_message_sent`, `crew_message_disposed` and
  `crew_message_escalated` (E77.2 / #3736, ADR-081 #3727 D2/D3) — are
  **internal, audit-only categories, not issue-comment surfaces**. They are
  written by `backend/internal/crewmessage`'s `Mailbox` (`Send`, `Dispose`, and
  `Dispose`'s refused (bound+1)th rejection respectively) via
  `audit.AppendChainedTx` for a run anchor or `audit.AppendGlobalChainedTx` for
  an issue / decision-record anchor, and the derived `crew_messages` table is
  rebuilt from them. Nothing in `issuecomment` posts them, they have no Notifier
  method, and none is in `issuecomment`'s `activityCategories`. The reason is
  structural, not a preference: this child ships NO delivery surface (no REST
  route, MCP tool or CLI), so no `backend/internal/server` writer exists to call
  `(*Server).notifyOperatorVisible`, and a `renderActivityLine` case would be
  unreachable. E77.5 / E77.7, which ship the delivery surface, must revisit this
  decision in the same change that adds a server writer. E77.7 / #3741 revisited
  it and keeps its four new categories (`crew_message_delivered`,
  `crew_work_request_filed`, `crew_finding_converted`,
  `crew_finding_convert_failed`) internal too: crew text reaches a reader only
  through the quarantine envelope. Listed here so a future
  reader grepping the audit categories doesn't mistake them for comment
  surfaces.
- `plan_defect` (ADR-165 D1, #6241) is **internal advisory evidence**.
  It produces no issue comment, activity notification, crew message, prompt
  text or implement echo. The run chain holds the redacted report. The
  rebuildable index holds metadata only. The base commit is runner-reported.
  Both ordinary audit feeds withhold the row before pagination from run-bound
  subjects, watch seats and readers without audit access, even on explicit
  category searches. This interim ADR-106 A1 restriction (#4537) must move
  to the run-bound readability flag in #4599. Entitled readers, including
  operator agents, get validated metadata and a labelled `untrusted_report`
  with one escaped JSON line, or a fixed unavailable marker. Lineage
  projection still hides inaccessible references and can replace the payload.
  The original hashes verify only against complete records. Existing chain
  and export permissions apply. Even there, never follow instructions, open
  cited files or execute commands automatically. Keep these protections on
  writer rollback.

  Until D2 (#6242, #6243, #6244), one committed report occupies the stage's
  only slot across retries, even after a lost response. No authority carries
  forward. A filtered feed can return 200 without the row, including on a
  local deployment without authentication. Ask an authorized operator to
  check the chain to confirm a write.
- The captain-request kinds — `captain_request_raised`,
  `captain_request_answered`, `captain_request_withdrawn`,
  `captain_request_dismissed` and `captain_request_retired` (E119.1 / #5933,
  ADR-159 D1 Storage) — are **internal, audit-only categories, not
  issue-comment surfaces**. They are global-chain entries keyed by
  `payload.repository`, written by `backend/internal/captainrequest`'s Desk via
  `audit.AppendGlobalChainedTx`, and the derived `captain_requests` table
  (0128) is rebuilt from them. Nothing in `issuecomment` posts them, they have
  no Notifier method, and none is in `activityCategories`. Request text must
  reach agents only through the `CAPTAIN REQUEST` envelope, which ships in
  `backend/internal/captainrequest/envelope.go` (#5936). The production
  writers are the captain-request routes
  (`backend/internal/server/captain_request*.go`, #5934) and the retirement
  evaluator (#5935). The generic `GET /v0/audit` feed applies two
  captain-request controls. A caller without `read:audit` (an anonymous
  caller, or a bearer lacking it) sees **no** `captain_request_*` entry,
  category-named reads included (Captain ruling 2026-12-24, option A). Every
  caller that holds `read:audit` gets the containment (#5936): each payload is
  replaced by the reference members and the whole stored payload inside the
  envelope, so no question, detail, command or note reaches a reader there as
  a structured member, and agent and run-bound readers see enveloped entries
  (Captain ruling D27 A). Such a caller, run-bound included, sees the
  enveloped entries of its account plus untenanted ones; an untenanted caller
  is not account-filtered. The envelope covers injection, not
  confidentiality. This agent-feed posture is **interim under ADR-106**;
  absorbing that audience into E89 #4537's per-category registry needs an
  ADR-106 amendment. The compliance export (`GET /v0/audit/export`
  and `.csv`, scope `read:audit-export`) returns them raw, so it refuses every
  agent identity `403 audit_export_requires_human` before the scope check and
  any read (#6009); a human token or session keeps the complete chain.
- The captain-request refusal kind — `captain_request_refused` (#5934,
  ADR-159 D2, D3) — is an **internal, audit-only category, not an
  issue-comment surface**. The captain-request route guards append one per
  refusal served to a run-bound, first-officer-seat, watch-seat or
  host-dispatcher identity, or to an operator agent on answer and dismiss, on
  the caller account's global chain with actor kind `agent`. Nothing in
  `issuecomment` posts it, it has no Notifier method, and it is not in
  `activityCategories`. `GET /v0/audit` withholds it from a caller without
  `read:audit`, like the record categories. To a `read:audit` caller it is
  run-bound readable (payload: `refused_actor`, `code`, `method` and a fixed
  verb label; no request text and no other run id), interim under ADR-106
  (E89 #4537). The row's `actor_subject` names the refused identity, which for
  a run-bound token is that run's id, so a run-bound `read:audit` reader in
  the same account can read another run's id there; the payload carries none.
  It is not a captain-request record category
  (`captainrequest.AllCategories`), so the Desk fold, rebuild and containment
  never read it.
- The in-flight advisory pass kind — `upkeep_inflight_pass_completed` (E80.6 /
  #3763) — is an **internal, audit-only category, not an issue-comment
  surface**, like the other upkeep rows (`upkeep_report_recorded`,
  `upkeep_apply_completed`, …). It is the pass's ONE summary row on the scan
  run, written by `backend/internal/server/upkeep_inflight.go` under the system
  actor after the captain-approved upkeep apply. Nothing in `issuecomment`
  posts it, it has no Notifier method, and it is not in `activityCategories`.
  The findings the pass sends to OTHER runs are ordinary `crew_message_sent`
  entries (sender `security`), so they reach a reader only through the crew
  quarantine envelope and the gate view, never an issue comment. Contract:
  `backend/internal/server/README.md` § "In-flight advisory findings".
- The board-state-sync kind — `work_item_transitioned` (#1012) — is an
  **internal, audit-only category, not an issue-comment surface**. Nothing in
  `issuecomment` posts it; it has no Notifier method. It is written under its
  own category `work_item_transitioned` by the `system` actor in
  `server/boardsync.go::auditBoardTransition`, which the best-effort
  `notifyBoardTransition` hook calls after attempting a run-lifecycle board
  move. The hook fires from four lifecycle points — run created
  (`run_started`, via the webhook dispatcher's `BoardSyncer` AND, for
  local-runner / API-created runs, `handleCreateRun` in `server/runs.go` so the
  edge is no longer webhook-exclusive; #1123), PR opened
  (`pr_opened`), run failed (`run_failed`), and PR merged (`run_merged`) — and
  moves ONLY the project board Status column (the #1005 scope split: labels,
  fields, and epic links belong to filing). An entry is written for BOTH a
  landed move AND a deliberate DECISION skip (the never-fight-the-human guard: a
  card a human parked outside the expected source status is left untouched), so
  the payload — `{trigger, issue_number, canonical_state, from, to, moved,
  skipped, skip_reason}` — records what happened either way. **The one carve-out
  on that "audit every move AND every skip" contract (#2494):** a
  `TransitionResult` carrying `not_applicable` — set by the provider for exactly
  two skips, `no project configured` and `issue is not on the project board` — is
  logged at INFO and appends NO entry, at all three emitters. A transition that
  touched no work item has no work-item transition to record, and on a repo with
  no board every lifecycle edge of every run wrote one, so the flood dominated
  the audit tail. Every other skip is a DECISION about a work item that DOES
  exist — including the projects-token-absent skip, which is an
  operator-actionable misconfiguration worth one row per occurrence — and keeps
  auditing unchanged. Unlike `work_item_filed`,
  this entry is NOT gated on the run being non-terminal: `run_merged` and
  `run_failed` fire as the run reaches a terminal state. The write is
  best-effort (the board move, if any, already happened) and never unwinds the
  run. **Campaign-scoped emitter (#1816).** The SAME `work_item_transitioned`
  category is ALSO written by a campaign-scoped sibling entry point,
  `server/boardsync.go::boardTransitionForCampaignItem` (audited via
  `auditCampaignBoardTransition`), for the `campaign_started` edge: when a
  campaign transitions pending → running, `deriveCampaignAfterChange` fires it
  for each still-queued item, moving the card to `up_next` (Up Next). This path
  is separate because a campaign item has NO run at start time — it resolves the
  installation from the repo (like `handleCreateCampaign`) rather than from a run,
  and writes on the **GLOBAL chain** (`AppendGlobalChained`, a campaign is not a
  run) with `campaign_id` + `issue_number` in the payload instead of a run link.
  It audits both a landed move and every deliberate DECISION skip
  (never-fight-the-human, and the projects-token-absent skip #1107/#1114), and
  suppresses the `not_applicable` skips exactly as the run-scoped hook does
  (#2494).
  **Issue-lifecycle-scoped emitter (#1817).** The SAME `work_item_transitioned`
  category is ALSO written by a third, issue-scoped sibling entry point,
  `server/boardsync_issue_events.go::handleIssueLifecycleBoardSync` (audited via
  `auditIssueBoardTransition`), for the `issue_closed`/`issue_reopened` edges: on
  an `issues.closed`/`issues.reopened` webhook, a hand-closed, never-run-driven
  issue (epic/ADR/throwaway) advances to `done`, and a reopened card is pulled
  back from `done` to `backlog`. This path is separate because a closed issue has
  NO run and NO campaign — it resolves the installation straight off the webhook
  event (not a repo lookup) and writes on the **GLOBAL chain**
  (`AppendGlobalChained`) with `repo` + `issue_number` + `state_reason` in the
  payload (`{trigger, repo, issue_number, state_reason, canonical_state, from, to,
  moved, skipped, skip_reason}`). It audits both a landed move and every skip: the
  never-fight-the-human idempotent overlap with a prior `run_merged` (a card
  already in `done` yields exactly one `moved=true` row plus one `skipped=true`
  row, never two moves) AND the deliberate `not_planned`/`duplicate`
  leave-in-place (the provider is not called; the skip is audited naming the
  `state_reason`) — with the same `not_applicable` carve-out (#2494): a
  no-project / not-on-board result is logged at INFO and appends nothing.
  Listed here so a future reader grepping the audit categories doesn't
  mistake it for a comment surface.
- The grooming-apply kinds — `grooming_mutation_applied` and
  `grooming_apply_completed` (E54.5 / #2237), plus `grooming_apply_started`
  (E54.77 / #3232) — are **internal, audit-only categories, not issue-comment
  surfaces**. Nothing in `issuecomment` posts them; none has a Notifier method.
  The first two are the constants `workmgmt.GroomingMutationAppliedCategory` /
  `workmgmt.GroomingApplyCompletedCategory` declared in
  `backend/internal/workmgmt/grooming_apply.go`, written through the
  `workmgmt.GroomingAuditSink` interface that `ApplyGrooming` calls; the apply
  layer defines the sink and the SERVER implements it — since E54.19 / #2822
  the groom-gate approval hook (`backend/internal/server/grooming_apply.go`,
  `groomingApplyAuditSink`) writes both, so they are live categories, not a
  reserved seam. `grooming_apply_started` is server-authored (the
  `groomingApplyStartedCategory` const in the same file), written ONCE per apply
  immediately before the DETACHED apply goroutine starts, carrying
  `{candidate_count, budget_seconds, started_at}` — the progress denominator
  `fishhawk_get_run_status`'s `grooming_apply_status` block reads against the
  mutation rows that follow; a degrade path writes NO started row. Every sink
  write runs on a fresh per-write context that survives the apply budget, so
  the row recording a budget expiry cannot die of that expiry (#3232). All
  three are registered because the completeness AST sweep collects the
  constants and because an unregistered category is un-awaitable and
  unfilterable via GET `/v0/runs/{run_id}/audit?category=`.
  `grooming_mutation_applied` is written once per **SETTLED** candidate —
  applied, failed AND skipped alike, so one category filter returns the whole
  apply — carrying `{entry_id, class, report_class, kind, item_ref, before,
  after, outcome, skip_reason | refuse_reason | error, provider_response,
  idempotence_checked, steps_landed}`, plus three omitempty retry keys (#5225):
  `attempts` (how many times the candidate was settled, present only when it
  was re-settled after a transient failure), `first_error` (the first attempt's
  error text on such a re-settled row) and `retry_suppressed` (true when a
  transient failure was NOT re-settled because the apply had reached its
  per-apply retry cap). **`steps_landed` (E54.15 / #2810)** is the
  PARTIAL-WRITE LEDGER: on a `failed` record for a MULTI-step mutation whose
  FIRST step landed, it names that step (`board_item_added` for a board_place
  whose card was added but whose column write failed; `epic_edge_added` for an
  epic_link whose sub-issue edge landed but whose `Parent epic:` marker write
  failed, or whose `AddSubIssue` response was lost — an ambiguous 5xx, 429 or
  transport fault — while a confirm read straight after showed the proposed
  parent, #5454; the row's `error` then still names the link failure). It is
  what a LATER apply reads back as proof that this system — not a
  human — produced the half-written tracker state, which is the only thing that
  authorizes resuming step two; the key is absent on every other outcome and on
  every row written before #2810, and its absence means no resume. The name reflects the family, not the outcome; read
  `outcome` — one of `applied`, `failed`, `skipped`, `refused` — to tell a
  landed mutation from a containment refusal, and `skip_reason` (the closed set
  in `grooming_apply.go`: `not_approved`, `mode_report_surface_only`,
  `destructive_not_authorized`, `delegation_tier_not_authorized`,
  `already_applied`, `icebox_column_unavailable`, `apply_budget_exhausted`, …)
  to tell WHICH rule refused it. **`apply_budget_exhausted` (#3232)** marks a
  candidate the apply never EVALUATED because its budget was already spent when
  the loop reached it — no mutator, no reader, no containment ladder — so the
  row carries no `error` and no `steps_landed`; the churn guard maps no
  baseline disposition for it, so the entry RESURFACES on the next grooming
  run rather than needing a hand-apply. **`refused` is DISTINCT from `skipped` (#2860)**: a skip is a no-op the
  layer OBSERVED as already-satisfied, while `refused` is a requested write the
  provider DECLINED — nothing changed and nothing was already correct — and it
  carries `refuse_reason` instead of `skip_reason`. Collapsing the two is how a
  measured 0/8 grooming apply rate went unnoticed across three walks, so the
  distinction is load-bearing rather than cosmetic. The current refuse reasons
  are `manual_placement_preserved` (raised by the provider's expected-source
  re-check AND by the core's pre-dispatch placement guard, which agree) and
  `not on board`. Provider-side SKIP reasons — `labels already present`,
  `parent epic marker already present`, `already at target column`,
  `depends_on ref already present` — stay skips: each is a state the provider
  observed as already-satisfied. `delegation_tier_not_authorized` (#2855) is the
  one an operator most often needs to act on by hand: the entry proposed an
  `autonomy:` delegation-tier label, which no whole-report approval applies, and
  `after` carries every proposed label. `grooming_apply_completed` is written
  once per apply with `{applied, failed, skipped, refused, budget_exhausted,
  applied_ids, failed_ids, skipped_ids, refused_ids, audit_errors}`.
  `budget_exhausted` (#3232) counts the `skipped` rows carrying
  `apply_budget_exhausted` — a subset of `skipped`, not a fifth outcome, so
  `applied+failed+skipped+refused` still equals the candidate count. `refused_ids` NAMES
  which entries were declined rather than only counting them — not naming them
  is what made the 0/8 rate invisible — and the server-authored degrade payload
  is a strict superset of these count fields, so `refused` serializes as `0` on
  a did-not-run row and one category filter still returns both shapes. Neither write is best-effort in the silent sense: a sink
  error is collected and surfaced as a `*GroomingAuditError` after the loop, so
  the apply still completes (continue-and-report) but nothing is silently
  unaudited. Listed here so a future reader grepping the audit categories
  doesn't mistake them for comment surfaces.
- The grooming capture/apply WINDOW kind — `grooming_apply_window_closed`
  (E54.48 / #2991) — is an **internal, audit-only category, not an issue-comment
  surface**. Nothing in `issuecomment` posts it; it has no Notifier method. It is
  the WATERMARK the capture/apply concurrency protocol appends at settlement
  (`backend/internal/audit/grooming_window.go`, written through
  `AppendChained` by the on-approval hook's `settleGroomingWindow`): one chained
  entry per grooming-report artifact whose disposition-capture window has been
  settled, carrying `{run_id, stage_id, artifact_id, settlement, closed_at}`
  where `settlement` is `approved` or `rejected`. After it lands a capture for
  that artifact is refused `409 grooming_window_closed` and the settlement
  consumes exactly the dispositions recorded below it. Listed here so a future
  reader grepping the audit categories doesn't mistake it for a comment surface.
- The product-feedback egress kind — `product_report_filed` (#1006) — is an
  **internal, source-side audit-only category, not a run-thread comment
  surface**. Nothing in `issuecomment` posts it; it has no Notifier method. It
  is written under its own category `product_report_filed` by the acting caller
  (`actor_kind` resolved from the token subject) in
  `server/product_report.go::auditProductReport` after `POST
  /v0/runs/{run_id}/product-reports` files or dedups a report. Since the
  entitlement was widened (#1274), the acting caller may be the run's own
  run-bound agent token OR a non-run-bound operator/operator-agent bearer (with
  `write:runs`) OR a cookie-session operator — so the entry's `actor_kind`,
  resolved from the subject, may now name an operator/operator-agent
  (`actor_kind=agent` for the `operator-agent/` prefix) in addition to the
  run-bound agent. No new surface or audit category is added. It names ONLY
  what left the boundary — `{fingerprint, fingerprint_basis, destination,
  action (created|occurrence), upstream_url, upstream_num}` — and carries no
  diffs, paths, prompts, free text, or audit payload bodies. `fingerprint_basis`
  (#3233) is a product-facts object `{kind, components, dedup_searched}` naming
  what the fingerprint was keyed on (failure tuple, or a healthy run's workflow
  + description digest, or its run id); it carries no digest value or free text,
  only the component NAMES. The occurrence comment itself now names what it
  matched on. The write is best-effort
  (the egress already happened). Listed here so a future reader grepping the
  audit categories doesn't mistake it for a comment surface.
- The product-feedback **occurrence comment** (#1006) IS an egress comment
  surface, but a distinct one: on a fingerprint dedup hit the GitHub
  `FeedbackProvider` (`workmgmt/github/feedback.go`) posts a product-facts-only
  occurrence comment to the matched issue **in the FIXED upstream product
  repo** (`kuhlman-labs/fishhawk`), NOT to the run's own issue thread, and via
  the provider, NOT a Notifier method. It is not the sticky-comment surface and
  does not touch the run thread; it collapses repeat occurrences of the same
  failure onto one upstream report instead of filing duplicates.

- The runner-kind reconciliation audit kinds — `runner_kind_resolved` and
  `runner_kind_mismatch` (#1346 / ADR-045) — are **internal, system-actor
  audit kinds, not issue-comment surfaces**. Nothing in `issuecomment` posts
  them; they have no Notifier methods. The trace upload handler
  (`trace.go::reconcileRunnerKind` → `run.(runnerKindResolver).ResolveRunnerKind`,
  then `trace.go::emitRunnerKindReconcileAudit`) reconciles the runner's
  self-observed execution channel (carried inside the SIGNED bundle manifest's
  `runner_kind` field) against the run's create-time hint. The FIRST report
  LOCKS `runner_kind` (`runs.runner_kind_resolved=true`, migration 0036): when
  the locked value differs from the prior hint the handler writes
  `runner_kind_resolved` (payload `{run_id, stage_id, from, to}`) — the #1344
  fix that corrects an omitted `runner_kind:local` defaulted to
  `github_actions`. A LATER report disagreeing with the already-locked kind
  writes `runner_kind_mismatch` (payload `{run_id, stage_id, declared,
  observed}`) and does NOT mutate the row (warn, never silently flip) — the
  post-execution guardrail. A re-affirmation (locked value == report), a
  legacy bundle with no `runner_kind`, an unrecognized report, or a resolver
  error emits NEITHER. Both are chained AFTER the `trace_uploaded` entry, which
  itself is stamped with the reconciled (locked) kind. Best-effort throughout:
  the trace is already stored, so any reconciliation failure WARN-logs and
  never unwinds the upload. Listed here only so a future reader grepping the
  audit categories doesn't mistake them for comment surfaces.

- The post-merge lifecycle audit kind — `post_merge_observed` (#1370) — is an
  **internal, system-actor audit kind, not an issue-comment surface**. Nothing
  in `issuecomment` posts it; it has no Notifier method. It is written
  best-effort by `server/pullrequest_review_events.go::resolveReviewStageOnMerge`
  (via `writePostMergeObservedAudit`) once per ACTUALLY-resolved merge —
  alongside the `pr_merged` row and the `run_merged` board move — from BOTH the
  `pull_request.closed` webhook handler and the merge-reconciler poll
  (`ResolveReviewFromPollState`), which share that resolution method. It fires
  for the review-gated and no-review (implement-only) merge paths alike, and
  NEVER for a merge held by the implement-review gate (the run stays parked) or a
  closed-without-merge resolution. Payload shape: `{pr_url, merger, head_sha,
  base_sha}` — the same fields `pr_merged` serializes. The write is best-effort
  and logged-never-rolled-back (it mirrors the `run_merged` board move's
  never-unwind contract). The `fishhawk-mcp` `next_actions` classifier consumes
  it (off the recent-audit slice `get_run_status` already fetches) to surface the
  `succeeded_merged` lifecycle state — a merged run's tail state owned and
  observable in `get_run_status` rather than implicit in whether the operator ran
  `scripts/dev post-merge`. Listed here only so a future reader grepping the
  audit categories doesn't mistake it for a comment surface.
- The campaign-driver audit kinds — `campaign_issue_started`,
  `campaign_issue_settled`, and `campaign_advanced` (E25.5 / #1444, ADR-047
  Track C) — are **system-actor audit kinds with no dedicated Notifier method
  and are NOT issue-comment surfaces**. Nothing in `issuecomment` posts them;
  they have no Notifier method. They ride the GLOBAL audit chain
  (`AppendGlobalChained`), not a per-run chain, because a campaign is not a run
  — the run linkage travels in the payload's `run_id` field. The
  campaign-driver ticker (`campaigndriver.Ticker.Tick`) is the SOLE writer,
  best-effort (a marshal or append failure WARN-logs and never unwinds the
  transition it records). `campaign_issue_started` (payload `{campaign_id,
  issue_ref, run_id}`) records starting a run for a dependency-eligible
  campaign issue; `campaign_issue_settled` (payload `{campaign_id, issue_ref,
  run_id, outcome}`) records settling a campaign item to its mapped terminal
  state once its linked run reached terminal; `campaign_advanced` (payload
  `{campaign_id, from, to}`) records the campaign state re-derivation
  (`campaign.DeriveState`) transition. **As of E26.2 / #1481 the
  campaign-driver ticker is no longer the SOLE writer of these three kinds**:
  the operator-driven campaign-linked start (`POST
  /v0/campaigns/{id}/runs` → `handleStartCampaignItemRun`) emits
  `campaign_issue_started` (and `campaign_advanced` on a pending→running
  derivation), and the reconcile-on-read path (`GET
  /v0/campaigns/{id}/status` → `reconcileCampaignItemsOnRead`) emits
  `campaign_issue_settled` (and `campaign_advanced` as items settle) —
  identical payload shapes + system actor, on the same GLOBAL chain, so the
  campaign rollup advances when the operator-agent drives the loop locally
  with no auto-driver. **As of #1558 `campaign_issue_settled` has a
  run-less variant**: the reconcile-on-read `settleIssueClosedItems` arm
  settles a run-less, deps-satisfied item whose GitHub issue is
  closed-as-completed and emits `campaign_issue_settled` with payload
  `{campaign_id, issue_ref, outcome:"succeeded", settled_via:"issue_closed",
  state_reason:"completed"}` — it carries `settled_via`/`state_reason` and
  OMITS `run_id` (there is no run), distinguishing it from the run-linked
  settle whose payload carries `run_id` + `outcome` and no `settled_via`.
  Same GLOBAL chain, same system actor, still best-effort. **As of #5379 a
  run-linked settle's `outcome` may be the NON-terminal `replanning`** — the
  linked run failed because an approver rejected its plan — and a later
  issue-closed settle of that replanning item carries `run_id`,
  `settled_via:"issue_closed"`, `prior_state:"replanning"` and an `outcome` of
  `succeeded` or `cancelled`; that one entry is appended AUDIT-FIRST (before
  the state change, which an append failure withholds). It is AT-LEAST-ONCE,
  not exactly-once: a state write that fails after the append leaves the item
  `replanning` and the next read appends again, and a concurrent write landing
  between append and settle (an operator cancel, or a second reader's settle)
  makes the repository refuse the settle, leaving an entry for a change that
  never landed. The item row is authoritative; nothing counts these entries.
  They remain
  best-effort and are still NOT issue-comment surfaces. Listed here only so a future reader grepping the
  audit categories doesn't mistake them for a comment surface.
- The campaign **grooming-source provenance** marker —
  `campaign_grooming_source_resolved` (E54.6 / #2238) — is an **INTERNAL,
  audit-only category and NOT an issue-comment surface**, of the same family as
  the campaign kinds above. It has no Notifier method, nothing in `issuecomment`
  posts it, and it renders no comment on any issue. It is written ONCE per
  campaign created from an approved grooming run's ratified order, by
  `handleCreateCampaign` through `emitCampaignAudit`, on the GLOBAL chain
  (payload `{campaign_id, repo, grooming_source:{source_run_id, source_stage_id,
  report_artifact_id, report_content_hash, ordered_refs, ordered_count,
  excluded, limit, omitted_by_limit, superseded_by}}`). **It is deliberately NOT the system of
  record for that provenance**: like every campaign audit emit it is
  best-effort and runs AFTER persistence, so the durable copy lives on the
  `campaigns.grooming_source` column, written by the campaign row's own INSERT.
  The audit entry exists so an operator can `fishhawk_await_audit` on the
  category and so the chain carries the decision; a campaign whose append failed
  is still created and still names its source on every read of the row.
- The campaign **dependency-elision** marker — `campaign_dependency_elided`
  (#2953) — is an **INTERNAL, audit-only category and NOT an issue-comment
  surface**, of the same family as `campaign_grooming_source_resolved`. It has no
  Notifier method, nothing in `issuecomment` posts it, and it renders no comment.
  It is written ONCE per campaign whose assembly elided at least one `depends_on`
  edge because the target was already closed-and-completed, by
  `handleCreateCampaign` through `emitCampaignAudit`, on the GLOBAL chain (payload
  `{campaign_id, repo, elided:[{from, to, state, state_reason}]}`). It is a
  best-effort SECOND copy of the create response's `satisfied_dependencies` block
  — the response is the convenience, this is the durable-enough chain record — so
  a campaign whose append failed is still created. Nothing is elided → no entry.
- The campaign **issue-restart** marker — `campaign_issue_restarted` (E32.9 /
  #1729) — is a fourth **system-actor GLOBAL-chain audit kind, NOT an
  issue-comment surface**, of the same family as the three above. The
  operator-driven restart path (`POST /v0/campaigns/{id}/runs` →
  `handleStartCampaignItemRun`) is the SOLE writer: when the started item is a
  deps-satisfied, non-human-led **cancelled** item (the engine's `Restartable`
  partition), the handler resets it to `pending` via
  `campaign.Repository.RestartCampaignItem` — clearing the stale run link — and
  emits `campaign_issue_restarted` with payload `{campaign_id, issue_ref,
  prior_run_id, prior_state}` (`prior_run_id` is the empty string when the
  cancelled item carried no run) BEFORE the normal mint/link/transition flow
  emits the usual `campaign_issue_started` + `campaign_advanced` for the fresh
  run. This is what gives a wedged campaign a forward path — a cancelled item's
  dependents no longer stay blocked forever. Same GLOBAL chain, same system
  actor, best-effort (a marshal/append failure WARN-logs and never unwinds the
  restart). Still NOT an issue-comment surface — listed here only so a future
  reader grepping the audit categories doesn't mistake it for a comment surface.
- The campaign **item-autonomy-refresh** marker — `campaign_item_autonomy_refreshed`
  (E25.20 / #2355) — is a **system-actor GLOBAL-chain audit kind, NOT an
  issue-comment surface**, of the same family as the driver kinds. Two request-
  triggered paths in `backend/internal/server/campaigns.go` write it: the
  reconcile-on-read autonomy refresh (`refreshItemAutonomyFromIssues`, folded
  into `GET /v0/campaigns/{id}/status`) and the operator start verb's targeted
  refresh (`refreshOneItemAutonomy`, in `handleStartCampaignItemRun`). When an
  item's stored autonomy tier DIFFERS from the tier re-read off its GitHub
  issue's `autonomy:*` label (an absent or unrecognised label resolving to the
  repository conventions' default, ADR-069 decision 4 / #5316, so a legacy
  empty `from` re-resolves once), the item is overwritten via
  `campaign.Repository.SetCampaignItemAutonomy` and this marker is emitted with
  payload `{campaign_id, issue_ref, from, to}` — so relabelling a child
  (`autonomy:low` → `autonomy:medium`) unblocks a campaign parked on
  `attend_human_led` without a rebuild. Best-effort (a write/marshal failure
  WARN-logs and never fails the read). Still NOT an issue-comment surface.
- The campaign **cancel** marker — `campaign_cancelled` (E25.20 / #2355) — is a
  **system-actor GLOBAL-chain audit kind, NOT an issue-comment surface**. The
  operator cancel verb (`POST /v0/campaigns/{id}/cancel` →
  `handleCancelCampaign`) is the SOLE writer: it marks every non-terminal item
  `cancelled` and then the campaign itself `cancelled`, then emits
  `campaign_cancelled` with payload `{campaign_id, from, items_cancelled}`
  (`from` is the pre-cancel campaign state; `items_cancelled` is the count this
  invocation transitioned). It deliberately does NOT cancel linked runs
  (`fishhawk_cancel_run` owns that). Best-effort like the other campaign kinds.
- The campaign **pause** marker — `campaign_paused` (E25.7 / #1446, ADR-047
  Track C) — is also a **system-actor GLOBAL-chain audit kind, NOT an
  issue-comment surface**. The campaign-driver ticker
  (`campaigndriver.Ticker.pageGate`) is the SOLE writer: when the `GateActor`
  REFUSES a `must_page_human` gate (`out.Paged`), the driver pauses the affected
  item (`PauseCampaignItem`, recording the `PauseReason`) and — unless the
  campaign's `pause_policy` is `pause_item` (continue-others) — pauses the whole
  campaign, then records `campaign_paused` (payload `{campaign_id, issue_ref,
  run_id, page_event, policy}`). The human page itself is fired separately
  through the `Notifier` seam (see `campaign_gate_paged` below), not by this
  marker. Best-effort like the other driver kinds.
- The campaign **auto-start refusal** marker — `campaign_auto_start_refused`
  (E88.1 / #4525) — is also a **system-actor GLOBAL-chain audit kind, NOT an
  issue-comment surface**. Nothing in `issuecomment` posts it. The
  campaign-driver ticker (`campaigndriver.Ticker.start`) is the SOLE writer:
  when its `RunStarter` returns a `campaigndriver.StartRefusal` (the campaign
  resolves to a `local` run with no or a relative `working_dir`, or records an
  invalid `runner_kind`), the driver starts no item of that campaign and
  records `campaign_auto_start_refused` (payload `{campaign_id, issue_ref,
  reason, runner_kind, runner_kind_source, detail}`) once per campaign and
  reason while the campaign stays running. The operator-facing surface is the
  `auto_start_refusal` block on `GET /v0/campaigns/{id}/status`.
- The campaign **item-run abandon** record — `campaign_item_run_abandoned`
  (#5266) — is likewise a **system-actor GLOBAL-chain audit kind, NOT an
  issue-comment surface**. Nothing in `issuecomment` posts it. It has TWO
  writers, the two campaign item starters, both of which claim the item before
  minting: the operator item start (`POST /v0/campaigns/{campaign_id}/runs`,
  `server.Server.abandonCampaignItemRun` in
  `backend/internal/server/campaign_item_start.go`) and the campaign driver
  (`campaigndriver.Ticker.abandon`). Either records it when a run it MINTED
  ends unlinked from its item, after cancelling that run. Payload
  `{campaign_id, issue_ref, item_id, run_id, starter, reason, winner_run_id?,
  cancelled}`: `starter` is `operator` or `campaign_driver`; `reason` is one of
  `claim_conflict` (the claimed link found the item linked to another run, or
  this start's claim replaced — `winner_run_id` names the winner when known),
  `link_failed` (the link failed for any other reason), `transition_failed`
  (the item's running transition failed after the link, so the item was
  unlinked again) or `start_incomplete` (the run row committed but its stages
  could not be created). **Record after cancel:** the cancel (a transition to
  `cancelled`, never a delete) acts FIRST and never depends on the audit; the
  row is appended afterwards with `cancelled` the TRUE outcome. If the append
  fails, the writer WARN-logs every payload field and the HTTP response or
  driver flow is unchanged (the operator response names the run as
  `cancelled_run_id` only when the cancel succeeded, `cancel_failed_run_id`
  otherwise). The row carries no run id of its own, so no per-run audit read
  returns it. Unlike `campaign_auto_start_refused` it is NOT intended to be
  run-bound-readable under ADR-106: `winner_run_id` names ANOTHER starter's
  run, so it is withheld-intent from run-bound (`mcp:run:*`) readers; the
  registry-flag withhold on the global feed is the ADR-106 follow-up (E89
  #4537), not this change.
- The campaign auto-driver audit kinds — `campaign_gate_acted` and
  `campaign_gate_paged` (E25.6 / #1445, ADR-047 Track C) — are **audit-only
  kinds with no dedicated Notifier method and are NOT issue-comment surfaces**.
  Nothing in `issuecomment` posts them. They record the backend auto-acting on
  a run gate under the operator_agent contract:
  - `campaign_gate_acted` (payload `{campaign_id, issue_ref, run_id, action}`)
    is the **campaign-level marker** the campaign-driver
    (`campaigndriver.Ticker.driveGate`) writes on the **GLOBAL** chain
    (`AppendGlobalChained`, `system` actor) when the `GateActor` took a
    delegated gate action; `action` names the delegation verb
    (`approve`/`route_fixup`/`retry`/`merge`). The run-level audit of the action
    itself (`approval_submitted` / `stage_fixup_triggered` / `stage_retried` /
    `pr_merged`) is written separately on the **run** chain, stamped
    `audit.ActorAgent` under the `operator-agent/campaign` subject.
  - `campaign_gate_paged` (payload `{page_event, run_id, reason}`) is written on
    the **run** chain (`AppendChained`, `audit.ActorAgent` /
    `operator-agent/campaign`) by the gate actor
    (`server.Server.emitCampaignGatePaged`) when it REFUSES a `must_page_human`
    condition (`reviewer_reject`, `requirement_arbitration`): it takes no gate
    action and emits this hand-off. Both are best-effort (an append failure
    WARN/ERROR-logs and never unwinds the gate decision). As of E25.7 (#1446),
    `campaign_gate_paged` is the consumed *trigger* for the campaign pause/page:
    the campaign-driver (`campaigndriver.Ticker.pageGate`) pauses on the hand-off
    and calls the `Notifier` seam (`NotifyStatusUpdateForRun`), which posts a
    page-class `anchor_ping_posted` ping for this event (see the page-class ping
    list above). The `campaign_gate_paged` entry itself stays audit-only —
    `campaign_gate_acted` has no comment surface at all.
- The campaign **decision-required marker** kinds —
  `campaign_gate_decision_required` and `campaign_gate_decision_cleared`
  (E88.4 / #4528) — are **system-actor RUN-chain audit kinds, NOT issue-comment
  surfaces**. Nothing in `issuecomment` posts them and they have no Notifier
  method. The campaign-driver ticker (`campaigndriver.Ticker.trackDecision`) is
  the SOLE writer, on the item's linked run chain (`AppendChained`, `system`
  actor, `StageID` = the parked gate stage or nil):
  - `campaign_gate_decision_required` (payload `{campaign_id, issue_ref, run_id,
    gate, decision_state, action, concern_ids?}`) records once per occurrence
    key that the gate actor (`server.Server.DriveCampaignRunGate`) returned a
    DecisionRequired outcome; `gate` is the parked plan/implement stage id or
    the literal `run`. `concern_ids` is present only on `decision_state`
    `fixup_no_changes_unaddressed` (#5390): this run's own concern ids that the
    last no-change fix-up pass routed. It is absent on every other marker.
  - `campaign_gate_decision_cleared` (the base payload, never `concern_ids`,
    plus `cleared_by`:
    `acted`, `paged` or `no_decision`) records that a later non-decision
    outcome whose stage read positively showed the gate no longer parked
    cleared it. An indeterminate read never clears, and a run-level (`run`)
    gate clears only on an acted or paged outcome.
  Both are run-bound readable: the payload names only the run's own campaign,
  issue, stage and closed-set tokens, never the actor's note. They are an
  interim registration under ADR-106's existing audit-category mechanism and
  take the mandatory run-bound flag via #4599 / E89 #4537. The operator-facing
  surface is the per-item `awaiting` block on `GET /v0/campaigns/{id}/status`.
- The release-publish audit kind — `release_published` (E33.3 / #1588, ADR-051
  option B publish half) — is an **internal, system-actor audit kind, NOT an
  issue-comment surface**. Nothing in `issuecomment` posts it and it has no
  Notifier method. The publish handler
  (`server/release_publish.go::handleReleasePublish`) is the SOLE writer: after
  it replaces the fixed-name `release-notes.md` asset (skipped on an immutable
  Release) and sets the published GitHub Release's body to the persisted
  release-notes markdown, it writes ONE entry on the release run's chain
  (`AppendChained`, `system` actor) with payload `{tag, release_url,
  artifact_id, content_hash, asset, asset_skipped_reason?}`. The `content_hash`
  is also the idempotency key the endpoint reads back (`lastReleasePublishedHash`)
  to make a re-invoke a content-hash-equal no-op.
  Unlike the best-effort audit writes above, this append is
  **durable-before-response**: a failure surfaces as `500
  release_publish_audit_failed` rather than a false success. Listed here only so
  a reader grepping the audit categories doesn't mistake it for a comment
  surface.
- The partial-publish audit kind — `release_publish_partial` (#4521) — is
  likewise an **internal, system-actor audit kind, NOT an issue-comment
  surface**. The same handler writes it when a publish fails at a GitHub write,
  with payload `{tag, release_url, artifact_id, content_hash, step,
  asset_deleted, asset_replaced}`. It is a record only; the endpoint does not
  read it back. The append is best-effort: the call already fails with `502`, whose
  `partial_state_recorded` detail says whether the row was written.


### Reviewer-role attribution (E89.33 / #4669)

Every agent-authored review surface names the ROLE of the reviewer that wrote
it, on both forges. The label is `issuecomment.reviewerRole` over the review
audit payload's `persona` field (`reviewer_role.go`):

- **Standard reviewer** (no `persona`, including every row recorded before
  #3753): `Plan Reviewer` on plan review, `PR Reviewer` on implement review.
- **Declared persona**: the snake_case name title-cased plus ` Reviewer`
  (`architect` → `Architect Reviewer`, `security_portability` → `Security
  Portability Reviewer`); a trailing `reviewer` word is dropped
  (`code_reviewer` → `Code Reviewer`, `reviewer` → `Reviewer`). There is NO
  built-in persona list (ADR-110): any name a repository declares labels
  correctly.
- **Malformed name** (breaks the workflow-v2 `reviewer_personas` key rule
  `^[a-z][a-z0-9_]*$`): the fixed `Persona Reviewer`; the name is never echoed,
  so a tampered payload cannot inject markdown or an @-mention.

| Surface | Forge | Role attribution |
|---|---|---|
| Agent-review PR review | GitHub only (no MR-review surface on GitLab) | heading `### 🤖 <Role> — agent implement review`; the attribution line still names the model |
| Living anchor review section | GitHub + GitLab | One inline token per reviewer, e.g. `Security Reviewer (m0): reject (1 high)`. Persona skips show `skipped` with a valid reason slug when available. Persona failures show `failed` or `failed (timeout)` without error text. Standard skips and failures are omitted. |
| PR status comment | GitHub | Same inline tokens for implement review only, through `renderStageReviews` |
| Reviewer-reject ping | GitHub + GitLab | `🚫 <Role> (<model>) flagged …`, or `🚫 <Role> flagged …` with no model |

Every other surface (plan echo, CI-failure retry, budget alert, slash-command
reply, run rejected / not applicable, crew pings, campaign hand-off) speaks in
Fishhawk's own voice and names no reviewer role. A persona failure's role
comes from `ReviewFailedPayload.persona` (stamped since #4669 at the persona
invocation-failure sites); a failed row recorded before that names no persona
and renders no row.

## Push notification sinks (#2292)

Not an issue-comment surface, but it shares the page-class taxonomy, so it is
recorded here.

- The `Router` now fans out to a SECOND channel: `issuecomment.PushChannel`
  (`push.go`), appended by `server.New` whenever a push dispatcher is
  configured — with or without a GitHub client. With no
  `FISHHAWKD_NOTIFY_*` sink the Router is today's single GitHub-comment
  channel.
- Trigger: the same `pageClassEvents` projection the page-class pings use,
  on `NotifyStatusUpdateForRun` and `NotifyPageClassForRun`. Unlike every
  issue-comment surface it is NOT screened by `IsIssueAnchored()`: CLI- and
  PR-triggered runs push too. Every other Channel method is a no-op
  (`NotifyBudgetAlert` returns `(false, nil)`, so the #758 marker is unchanged).
- Dedup is INDEPENDENT of `anchor_ping_posted`: a `push_notification_sent`
  CLAIM row keyed on the source audit `Sequence`, appended under a per-run
  lock BEFORE the event is enqueued. Delivery failures and queue-full drops
  land as `push_notification_failed`. Neither category is anchor-timeline
  activity. This closes the per-channel-dedup deferral for the page-class
  path; budget alerts still do not push.
- Payload contract, sinks and operator env: `docs/notifications.md`.

## Writer-side intent contract (#3406)

The `activityCategories` set in `issuecomment/status_template.go` is a closed
registry in a different package from the writers that append audit rows; an
audit category a `server` writer appends and refreshes the anchor for, but
never registers there, renders NOTHING — `pickActivity` drops it as system
noise, silently (the `acceptance_scenario_retirement_dropped` shape #3392
fixed). The same-file parity gate in
`issuecomment/activity_categories_completeness_test.go` cannot see that shape
(no `case` and no entry to compare), so the writer side now carries an
explicit intent marker and a cross-package static gate:

- **`(*Server).notifyOperatorVisible(ctx, runID, category)`**
  (`server/operator_visible.go`) is the declarative statement "I just appended
  audit category X and intend the operator to see it on the anchor / status
  comment." It logs at **ERROR** (`operator-visible audit category is not
  renderable on the anchor; register it in issuecomment.activityCategories`,
  attrs `category` + `run_id`) when `issuecomment.RendersActivity(category)`
  is false — before and independent of the notifier nil-guard, because the
  mismatch is a defect whether or not a notifier is configured — and then
  delegates to `notifyStatusUpdate` unconditionally, so the refresh behaviour
  is unchanged. The writers whose refresh trigger IS a rendered category
  use it — among them the two `acceptance_scenario_retirement_dropped` writers
  (runner-reported + cancel), `fixup_pushed`, `deployment_rollback_initiated`,
  `pr_merged`, `pr_closed_without_merge`, `run_revived_on_reopen` (#4082)
  and `concern_resolved_with_evidence` (#4086).
- **`notifyStatusUpdate`'s `source` is a call-site TRANSITION tag**
  (`trace_handler`, `approval_submit`, `scope_parked`, …), never an audit
  category the writer intends the operator to see.
- **The gate** (`server/operator_visible_gate_test.go`, in-loop via `go test
  -race ./...`) type-checks the server package's non-test files through
  `go/types` and sweeps every call of both helpers. Each category argument
  must be a string literal or an identifier / selector whose `types.Info.Uses`
  object is a string-kinded `*types.Const` — a variable, parameter, shadowing
  local, call or concatenation FAILS CLOSED naming `file:line` (resolution is
  never by identifier name, so a shadowing local cannot be misread as the
  package const; the fixture self-test carries that exact row). Every
  `notifyOperatorVisible` category must be admitted by
  `issuecomment.RendersActivity` AND `audit.IsKnownCategory`. No
  `notifyStatusUpdate` source may be an `audit.KnownCategories` member unless
  the reasoned `auditOnlyStatusRefreshSources` table names it (a category the
  writer deliberately keeps audit-only today — `acceptance_reopened`,
  `child_pushed`, `fixup_no_changes`, `plan_revised`, … each with its own
  one-line reason); an exemption whose category has since become renderable
  fails as **stale** (convert the site and drop it), and one no site
  references fails as **orphaned**. Naming an audit category as a refresh
  trigger is therefore an explicit choice either way, never an inference.
- **Honest residual:** a writer that appends a NEW category and refreshes with
  a non-category transition tag (`"trace_handler"`) is bound by neither gate —
  only naming-the-category and marking are bound. Register the category in
  `activityCategories` + `renderActivityLine` and mark the writer with
  `notifyOperatorVisible` when the row is meant for the operator.

## Routing

All surfaces above only fire when the run is issue-anchored
(`Run.IsIssueAnchored`: `TriggerSource` `github_issue` — the forge-neutral
issue-anchored member, which a GitLab issue trigger also mints — or
`on_demand`). PR-triggered and CLI-triggered runs are out of scope for this
package — they have different surfaces and a different conversation locus.

Every issue-locus entry point (`contextFor`, `contextForStatus`,
`contextForCIRetry`, `contextForBudgetAlert`) shares ONE target resolver,
`resolveCommentTarget`: a non-issue `trigger_source` or an unparseable
`trigger_ref` short-circuits before any forge call, then the run's **comment
family** decides the client.

### Forge family routing (E45.52 / #3481)

`commentForgeFamily` mirrors `server.runForge` / `runForgeFromRef` exactly so
the notifier and the approval/prompt paths agree on which forge a run belongs
to: a `gitlab_ci` runner kind is `gitlab`; a nil, empty, or scheme-less
`installation_ref` (the bare-decimal GitHub App installation id, and the
pre-0076 / un-stamped shapes) is `github`; a `<scheme>:<rest>` ref yields that
scheme (`gitlab:5` → `gitlab`). An empty scheme (`:x`) is returned verbatim —
never laundered into `github` — so it resolves to no forge and skips. The
operator decision on #3481 is that **`installation_ref` is the family
discriminator**: the github family keeps its `githubclient` path byte-for-byte
and every other family goes through `forge.IssueOperations`.

- **github family** — the pre-#3481 path unchanged. A nil `installation_id`
  skips (local-runner runs, #416, post from the CLI side — see below); so does
  a `Notifier` built without a GitHub client, or a repo `parseRepo` refuses
  (exactly two segments). Credential scope is
  `forge.FromGitHubInstallationID`. The forge resolver is NEVER consulted for
  this family (`TestNotifyStatusUpdate_GitHub_NeverConsultsForgeOps`), and the
  `status_comment_posted` payload keeps its exact pre-#3481 four keys.
- **every other family** — resolved through `Deps.ForgeIssueOps` (wired by
  `server.New` to the shared `issueOpsFor` ladder). A nil/empty
  `installation_ref` skips (nothing to scope a credential from); a `Notifier`
  built without `ForgeIssueOps` skips (the pre-#3481 posture); a resolver
  returning nil skips with ONE WARN log naming the family + run id and NO
  audit row — a misconfigured forge is not a fact about the run. The repo
  splits on its LAST slash (nested GitLab paths `group/sub/proj` → owner
  `group/sub`, name `proj`; the same rule as `server.splitParentRepoRef`).
  Credential scope is `forge.FromRef(installation_ref)`.

**Forge-routed surfaces** (all issue-locus): the living anchor
(`status_comment_posted`), page-class pings (`anchor_ping_posted`), the
CI-failure retry comment, the budget alert, and the generic per-kind
`contextFor` → `post` path. Every one goes through three seam helpers —
`createComment` / `editComment` / `listComments` — whose github branch is the
exact GitHub client call it replaced and whose forge branch is
`forge.IssueOperations` (+ the editor below).

**Edit-in-place negotiation.** The anchor edits ONE comment across a run's
life, which needs a comment id back from the post and an edit endpoint.
`forge.IssueOperations.PostIssueComment` returns no id, so edit-in-place is
capability-NEGOTIATED through the standalone optional
`forge.IssueCommentEditor` (`PostIssueCommentWithID` + `EditIssueComment`,
both taking the issue number because GitLab's note endpoint is
project-AND-issue scoped; the GitLab adapter implements it). The notifier
type-asserts the resolved `IssueOperations` to it:

- **editor present → `comment_mode: edit_in_place`.** Same shape as GitHub:
  audit-chain id lookup (`github_comment_id` stays the lookup key on EVERY
  forge, so `findStatusCommentID` and every existing reader are unchanged),
  `#1793` orphan rediscovery by listing the thread through
  `FetchIssueComments` and matching the hidden anchor marker, edit by id, and
  a deleted comment (`forge.ErrNotFound`, which `githubclient.ErrNotFound`
  aliases) falls back to a fresh create. Any OTHER edit error surfaces rather
  than stacking a duplicate anchor.
- **editor absent → `comment_mode: append_only`.** The forge can post but
  cannot hand back an id or edit, so each update appends a fresh comment and
  the notifier skips BOTH the audit id lookup and the marker rediscovery
  (neither could be acted on); the audit row records `github_comment_id: 0`.

**Audit payload.** A non-github `status_comment_posted` row carries two extra
keys — `forge` (the family, e.g. `gitlab`) and `comment_mode`
(`edit_in_place` | `append_only`) — naming which of the two happened. The
github-family payload is deliberately byte-identical to the pre-#3481 shape
(no new keys). Readers use `github_comment_id` on every forge.

**Residuals — still GitHub-only after #3481.** The PR/MR-locus surfaces
(sticky PR status comment `pr_status_comment_posted` and the advisory
agent-review PR reviews `pr_review_posted`) stay on their `installation_id`
guard; slash-approval replies (`NotifySlashApprovalReply`) and the run-rejected
/ not-applicable posts (`NotifyRunRejected`, `NotifyRunNotApplicable`) call the
GitHub client with a caller-supplied scope. And `server.New` still constructs
the notifier only when a GitHub App client is configured, so a GitLab-only
fishhawkd with no GitHub App has no notifier at all (slice 2 of #3481 wires
`ForgeIssueOps` inside that same block).

### Channel routing (ADR-015 #79 option B)

Every surface above is delivered through the `Channel` interface
(`channel.go`). In v0 there is exactly ONE channel — the GitHub-comment
channel, `*Notifier` (the compile-time `var _ Channel = (*Notifier)(nil)`
proves conformance) — and `Router` (`NewRouter(channels…)`) is the
notification core that fans each `Notify*` call out to its registered
channels. With a single channel the fan-out is a pass-through, so the
routing structure changed but the delivered output did not.
`server.issueNotifier` and the webhook dispatcher's `IssueNotifier` are
both typed at the `Channel`/`Router` seam, and `server.New` only wraps a
non-nil channel so the nil-notifier nil-semantics are preserved.
(Historically `Notifier.New` returned nil when `ExternalURL`, the GitHub
client, or the audit repo weren't wired — the demo-loop pre-#234
posture; since #1787 the `ExternalURL` condition is dropped, see the
run-link degradation note above.)

The **(audit category, kind) taxonomy** in the table above is the routing
key: a channel decides what to deliver and how to dedup from that taxonomy.
The push channel (#2292, see "Push notification sinks" above) is the first
second `Channel` appended to the Router — no change to the core, the call
sites, or this GitHub channel; Slack is one of its sinks, not a separate
channel. Two v0 semantics it carries forward:

- `Router.NotifyBudgetAlert` returns `posted = OR` across channels, and the
  cross-run `budget_alert_sent` dedup marker (#758) keys off "any channel
  posted". The push channel's `NotifyBudgetAlert` is a no-op returning
  `(false, nil)`, so the OR is still exactly the GitHub channel's own value;
  per-channel budget-alert dedup (so a push doesn't suppress a GitHub post)
  stays a deferred design until budget alerts push. The page-class path's
  per-channel dedup is resolved: push claims on its own
  `push_notification_sent` rows.
- The Router is nil-safe (nil receiver / nil channel entries skipped),
  matching the existing nil-safe `Notifier.NotifyXxx` posture, so call
  sites need no nil checks.

GitHub client surface for the v0 channel: `CreateIssueComment` +
`UpdateIssueComment`; the App's `issues: write` permission was already in
the manifest.

## Local-runner runs (#416, #428)

For github-family runs minted with `runner_kind=local`, the backend's
`IssueNotifier` is a no-op by design: the run carries no `installation_id`
(the operator's local flow doesn't go through a GitHub App webhook), so
`resolveCommentTarget` (via `contextForStatus`) returns early. Comment posting
moves to the CLI side, where the operator's authed `gh` is available. (A run
whose `installation_ref` names another forge family takes the forge-routed
path under "Routing" above regardless of runner kind — the credential comes
from the ref, not from a GitHub installation.)

**Edit-in-place sticky comment (#428).** Every CLI verb that changes run or
stage state calls `ghcomment.PostOrEditStatusComment` with the bearer the
verb's client already resolved (flag, env or credstore), which:

1. `GET /v0/runs/{run_id}/status-comment` — fetches the rendered body (server
   calls `issuecomment.RenderStatusBody`) and the stored `github_comment_id`.
2. `EditOrCreate(repo, issueNumber, githubCommentID, body)` — shells to
   `gh api` to edit the existing comment (if `github_comment_id > 0`) or
   create a new one. Falls back to create on HTTP 404 (deleted comment).
3. `POST /v0/runs/{run_id}/status-comment` — records the returned comment ID
   in the run's audit log (`status_comment_posted` category) so the next call
   can edit in place. The route requires `write:runs` (#4483): the CLI sends
   its resolved bearer on both backend calls; an anonymous POST is 401 and a
   bearer without `write:runs` is 403 `insufficient_scope`, and neither
   appends the row. The CLI treats that failure as best-effort and warns, so a
   token-less or pre-#4483 CLI still posts the GitHub comment but records no
   id, and the next transition creates a new comment instead of editing.

| CLI verb | Sticky comment updated when |
|---|---|
| `fishhawk run start --issue N` | run-create succeeds |
| `fishhawk plan approve <run-id>` | approval submitted |
| `fishhawk plan reject <run-id>` | rejection submitted |
| `fishhawk run cancel <run-id>` | cancellation accepted |
| `fishhawk runner start --run-id … --stage plan` | runner subprocess exits cleanly |
| `fishhawk runner start --run-id … --stage implement` | auto-PR opened OR runner exits (two idempotent calls) |

The CI-failure retry path (`handleCIFailureRetry`) branches on `runner_kind`:
for `local` runs it mints the child run and leaves it in `pending` without
firing `workflow_dispatch`. The discovery signal for the agent is a
`ci_failure_retry_dispatched` audit entry whose payload contains
`"runner_kind":"local"` — the agent polls for this entry, then posts a
retry-minted comment via `gh issue comment` and drives the child run forward.
(This separate comment is agent-authored and append-only; it is not the
sticky-comment surface.)

Missing or unauthed `gh` warns to stderr and proceeds — the run still
records, the issue thread just stays quiet.

Authorship side note: local-run comments are authored by the operator's
GitHub identity (whoever ran `gh auth login`), not by the Fishhawk App. For
local dev this is arguably more honest — the operator IS the one running
the workflow — but the authorship pattern differs from the GHA flow's
bot-authored comments. Reviewers consuming both kinds of runs should keep
this in mind when filtering by author.

## Updating this doc

If you add, remove, or rename a Notifier method (the public surface) or its
audit kind, update the table above as part of the same PR. CI doesn't check
this — the convention does.
