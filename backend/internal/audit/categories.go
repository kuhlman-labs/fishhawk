package audit

import "sort"

// KnownCategories is the curated registry of canonical audit-log category
// strings (#1764, extended #1850). It is the validation authority behind
// fishhawk_await_audit and GET /v0/runs/{run_id}/audit: a wait armed on a
// category NOT in this set is almost always a misspelling or a
// wrong-surface string (e.g. the runner-log event "scope_amendment_pending"
// instead of the audit category "scope_amendment_requested"), which would
// otherwise block the full timeout on an unsatisfiable wait while the real
// entry sits undecided.
//
// The registry lives in package audit — NOT package server — deliberately:
// backend/internal/server already imports backend/internal/audit, so
// importing the server-side category constants back here would be an import
// cycle. The strings are therefore hardcoded rather than referenced from
// their emit sites; SuggestCategories's reproduction test and the
// IsKnownCategory sampled-membership test guard against drift, and the
// allow_unknown escape hatch bounds the cost of any omission.
//
// Seeded from the full backend/internal inventory: the run/plan/implement/
// acceptance/deployment lifecycle, the review-lifecycle literals, the
// scope-amendment + scope-completeness gates, PR/lineage events, the
// budget/cost/CI signals, and the token/policy/status surfaces. #1850
// closed the remaining gaps — the registry now also covers the API-token
// issue/revoke events, the board/work-item filing + transition family, the
// refinement-draft approve/reject decisions, the runner-kind resolution
// events, the deployment-dispatch failure, and the campaign-lifecycle
// markers (advanced / gate-acted / issue-started / issue-settled /
// issue-restarted / paused) written via audit.AppendGlobalChained. #1941
// added the failed-run revive audit kind (run_revived, #1915). E53.4 / #2227
// added escalation_fired, written at the ONE server-side escalation resolver
// both enforcement seams reach; E55.9 / #3754 added escalation_persona_attached,
// written once per review round whose fired escalations attach reviewer
// personas (server/escalation_persona.go) — INTERNAL like escalation_fired. E75.4 / #3732 added precedent_surfaced, the
// record of exactly what precedent a captain-facing surface showed at an open
// human gate (server/gate_precedent.go) — fingerprint-deduped like
// escalation_fired, INTERNAL (never its own issue-thread activity line), and
// never a gate input. E75.5 / #3733 added precedent_divergence (a captain's
// waive / defer / plan reject went against clear precedent —
// server/gate_divergence.go, shipped disabled) and
// precedent_divergence_answered (the captain's one_off / doctrine_change
// answer to it); both INTERNAL like precedent_surfaced. E53.5 / #2228 added stage_permissions_declared,
// written ONCE per run at run creation when the workflow declares any stage
// `permissions` or `egress` block (declaration-only, enforced: false). E66.37 /
// #2474 added acceptance_triage_arbitrated, the operator-only discharge of a
// paged acceptance triage (server/acceptance_arbitration.go). E48.101 /
// #2548 added parent_awaiting_child_scope_decision, the parent-side signal
// for a decomposition child parked in awaiting_scope_decision on a
// build-required scope-drift shortfall — emitted from BOTH the park-time
// handler (server/pullrequest.go) and, de-duplicated, from
// orchestrator.maybeAdvanceDecomposedParent when a sibling settles. E32.44 /
// #2412 added split_filing_refused, the on-approval hook's refusal marker when a
// split_proposal has a phase whose own declared scope.files count exceeds the
// resolved implement cap (the hook files ZERO children rather than emit a lead
// phase that would itself fail the implement cap). E50.6 / #2062 added
// split_parent_closed, the parent-close watcher's OBSERVATION of what an
// `issues.closed` delivery for a filed split's contract child did to the parent
// (server/split_parent_close.go) — recorded on the global chain and read by
// nothing: it gates no behavior, the forge's own state does. E67.24 / #2621 added
// approval_comment_refused, the issue-comment approval channel's marker for an
// over-cap approve comment refused before Submit — the breadcrumb that makes the
// deliberately SILENT reply-comment refusal (no reply, no approval row) visible
// in the run record. E32.45 / #2415 added plan_scope_cap_override_refused, the
// plan-gate marker for a --override-scope-cap approve REFUSED because the scope's
// minimum physical changed-file count already exceeds the run-immutable
// max_files_changed cap — the override cannot authorize a landing the implement
// stage re-check will reject, so the gate fails fast at approval instead of after
// a full implement run. E67.35 / #2660 added the required-tests plan gate's three
// markers — plan_missing_required_tests (an approve refused because the effective
// scope declares no test-shaped path while the implement stage requires
// tests_added_or_updated), plan_comment_only_override_refused (a --comment-only
// approve refused because the scope carries a non-.go testable-source path the
// comment-only exemption provably cannot cover), and
// plan_comment_only_override_acknowledged (the honored override, recording that
// the implement stage re-derives the verdict from the REAL diff). E48.103 /
// #2551 added concern_resolution_vetoed, the implement re-review's marker for a
// `confirmed` delta-verification resolution REFUSED because the evidence
// contradicts it (the raising reviewer rejected in the same round, the operator
// routed the concern with executed reproduction evidence, the fix-up pass landed
// no changes, or the evidence lookup itself failed). E67.18 / #2591 added
// scope_completeness_amended, the operator's amend-and-resume decision on a
// parked scope-completeness shortfall — it records the paths folded into the
// stage's effective scope, and it is ALSO read as an invalidator by
// server/prompt.go::resolveHeldCommitExemption, which demotes a stale
// `exempted` decision when an amend supersedes it.
// E64.2 / #3083 added stage_superseded_by_merge, the merge-supersede sweep's
// per-stage marker: one chained entry per stage a merge terminalized as
// `superseded` because the merge made it unreachable, naming the stage, its
// type, the state it was parked in and the reason (merge_observed |
// operator_reconcile | repair). It is APPENDED ONLY AFTER the compare-and-swap
// that moved the stage actually succeeded, so a refused sweep leaves a MISSING
// row rather than a false record of a supersession that never happened.
// E64.32 / #3136 added merge_observation_recorded, the OBSERVE half of the
// #3083 recovery pair: one chained entry per operator-invoked
// POST /v0/runs/{run_id}/record-merge-observation that read the run's pull
// request from the forge and found it merged. It carries the forge's merge
// commit SHA, the forge's merged_at (WHEN the merge happened), observed_at
// (when Fishhawk learned it) and reconciled_after_the_fact:true.
//
// It is DELIBERATELY DISTINCT from pr_merged rather than a synthetic pr_merged
// row. pr_merged carries a LIVE-observation timestamp that the latency and cost
// surfaces already read as "when Fishhawk knew", so back-dating one to the
// forge's merge time would corrupt those series and lie about how the merge was
// learned. Recording both timestamps under a separate category lets a reader
// see the gap without back-dating anything.
//
// Internal fact-record kind projected through the audit chain — NOT a new
// issue-comment surface (docs/issue-comment-surfaces.md).
// E55.1 / #2242 added the two document-injection markers written by
// backend/internal/repodoc: document_injected (one per repo-authored document
// injected into an agent prompt, naming the resolved path, the PINNED commit,
// the sha256 content hash over the resolved bytes, and the declaration site)
// and document_truncated (written IN ADDITION when the document exceeded the
// effective cap, naming the cap and the dropped-byte count). Both are written
// per prompt SERVE, so a retry or re-dispatch attributes again — the guarantee
// is that every injection is attributed. E55.7 / #3746 added the third,
// document_injection_degraded: written per served prompt that WITHHELD
// run-admission declarations because the run recorded no admission commit,
// naming the reason, the paths and the declaration sites.
// E54.3 / #2235 added grooming_report_recorded, written once per ingested
// grooming_report artifact on POST /v0/runs/{run_id}/plan (the plan-stage
// discriminator's second additive sibling) carrying the artifact's content hash
// and the per-class entry counts #2240's churn guard reads. E54.5 / #2237 added
// the grooming APPLY pair — grooming_mutation_applied (one row per SETTLED
// grooming mutation: applied, failed AND skipped alike, so one category filter
// returns the whole apply) and grooming_apply_completed (the once-per-apply
// summary) — declared as "…Category" constants in
// backend/internal/workmgmt/grooming_apply.go, the shape the completeness AST
// sweep collects. E54.8 / #2240 added grooming_churn_filtered, written once per
// CHURN GUARD pass on the same ingest path: it carries the proposed/suppressed/
// resurfaced counts and entry ids, the charter_changed flag, and the
// no_changes_proposed flag that IS #2240 AC1's visible "no changes proposed"
// outcome — so an operator awaits this one category to learn what a grooming
// run actually proposes, as distinct from what the agent emitted.
// E54.30 / #2843 added grooming_disposition_recorded, written once per
// DISPOSITION an operator records against an individual grooming-report entry
// on POST /v0/runs/{run_id}/grooming-dispositions. It is a DIFFERENT FACT from
// grooming_mutation_applied and the two must not be conflated: this row is what
// the OPERATOR DECIDED (approved / rejected / amended, with an optional
// close_target) about one entry id; a grooming_mutation_applied row is what was
// APPLIED, and the second derives from the first. Capture is operator-only; as
// of E54.48 / #2991 these rows are CONSUMED by the on-approval apply hook, which
// settles the artifact's window (grooming_apply_window_closed) and applies the
// recorded verdicts.
// E54.48 / #2991 added grooming_apply_window_closed, the WATERMARK the
// capture/apply concurrency protocol appends at settlement
// (audit/grooming_window.go): one chained entry per grooming-report artifact
// whose disposition-capture window has been settled, carrying the artifact id
// and the settlement (approved / rejected). After it lands a capture for that
// artifact is refused (409 grooming_window_closed) and the settlement consumes
// exactly the dispositions recorded below it. It is INTERNAL, audit-only — it
// renders no issue comment.
// E54.77 / #3232 added grooming_apply_started, written ONCE per apply by the
// server's on-approval hook (server/grooming_apply.go) immediately BEFORE the
// detached apply goroutine starts, carrying {candidate_count, budget_seconds,
// started_at}. It is the progress DENOMINATOR fishhawk_get_run_status reads
// against the grooming_mutation_applied rows that follow it, so an over-budget
// apply is visible while it runs rather than only once grooming_apply_completed
// lands. A degrade path (nothing dispatched) writes NO started row. It is
// INTERNAL, audit-only: it renders no issue comment.
// #3649 added campaign_admission_screened, written once per POST
// /v0/campaigns create whose ADVISORY admission screen found at least one
// candidate declared `runnable:no` or naming an implement-stage forbidden path
// (the create response's admission_screen block is the operator surface; this
// is the best-effort chain copy). It is INTERNAL, audit-only: it renders no
// issue comment.
// E54.6 / #2238 added campaign_grooming_source_resolved, written once per
// campaign created from an approved grooming run's ratified order (the third
// POST /v0/campaigns source): it carries the campaign id, the source
// run/stage/artifact ids, the report's content hash, the rank-ordered issue
// refs, the named exclusions, the applied limit and any acknowledged
// supersession. It is a SECOND copy of that provenance and deliberately NOT the
// system of record — the durable one is the campaigns.grooming_source column,
// written by the campaign row's own INSERT, because this emit (like every
// campaign audit emit) is best-effort AFTER persistence. It is an INTERNAL,
// audit-only category: it renders no issue comment.
// E67.96 / #2862 added plan_budget_calibration_crossing, the plan-gate marker
// written when the planner's PRE-calibration runtime estimate
// (raw_predicted_runtime_minutes) and its calibrated predicted_runtime_minutes
// straddle the resolved implement-stage budget — i.e. the fleet calibration
// factor moved the estimate ACROSS the threshold. It records both estimates,
// the number the gate actually read (max of the two), the implied factor, the
// fleet ratio, the resolved budget and the gate outcome, so a decision the
// factor influenced is reconstructable from the trail. A crossing is always
// OVER budget by construction (the gate takes the maximum), so gate_outcome is
// one of refused / decomposition_satisfied / override_acknowledged and NEVER
// within_budget. It is written on EVERY one of those branches — including the
// two that let the approval proceed — and is INTERNAL, audit-only: it renders
// no issue comment and gates nothing. E72.11 / #3447 added
// acceptance_verdict_unshipped, the stage-scoped marker reap-failure appends
// when an acceptance stage settled succeeded but its verdict upload never
// landed (server/reap_failure.go); its liveness is decided by sequence against
// the stage's newest acceptance_dispatched/acceptance_reopened anchor and any
// later acceptance_outcome_recorded entry, and fishhawk_await_audit reads it.
// E45.84 / #3619 added
// concern_auto_closed, the implement re-review's marker for a routed concern
// (addressed_pending) CLOSED because a COMPLETE, unanimously non-reject review
// round re-judged the post-fix-up tree and said nothing about it — the case no
// reviewer `confirmed` entry covers, which previously left the concern open
// forever. It is INTERNAL and advisory (system actor, no issue comment, no
// Notifier method): it carries the closing round's reviewer models and review
// sequences plus the basis (clean_re_review_round), so an operator reading the
// settled ledger can tell an auto-close from a reviewer confirm. When a new
// canonical category is introduced, add it here so
// operators can await it without the allow_unknown escape hatch;
// categories_completeness_test.go's AST sweep fails the build if a
// non-test backend audit-write emits a category absent from this map.
// E75.6 / #3734 added digest_marked_read, the GLOBAL-chain record of a
// captain advancing their per-repository digest read watermark
// (server/digest.go, POST /v0/digest/mark-read). It is appended BEFORE the
// watermark moves, belongs to no run, is not decision-bearing, and is
// deliberately NOT an issue-comment activity category (there is no run thread
// to render it on).
// E76.2 / #3765 (ADR-083 #3751) added the five captain-record categories —
// captain_assigned, captain_claimed, captain_handover_offered,
// captain_handover_withdrawn and captain_relinquished — written by
// backend/internal/captain's Store.Apply via AppendGlobalChainedTx. They are
// repo-keyed GLOBAL-chain entries (payload.repo) belonging to no run; the
// current captain is DERIVED from them (captain.Derive), never stored. They
// are not decision-bearing (decisionindex is untouched) and, like
// digest_marked_read, are deliberately NOT issue-comment activity categories:
// a handover is repo-scoped and has no run thread to render on.
// E77.2 / #3736 (ADR-081 #3727 D2/D3) added the three crew-message categories
// — crew_message_sent, crew_message_disposed and crew_message_escalated —
// written by backend/internal/crewmessage's Mailbox via AppendChainedTx (run
// anchor) or AppendGlobalChainedTx (issue / decision-record anchor). The chain
// is authoritative; the crew_messages table (0090) is rebuilt from them. They
// are INTERNAL, not issue-comment activity categories: no delivery surface and
// no server writer exists yet (docs/issue-comment-surfaces.md).
// E76.5 / #3768 (ADR-083 #3751 rule 7) added delegation_confirmed and
// delegation_lower_proposed, written by backend/internal/delegationconfirm's
// Store.Append via AppendGlobalChainedTx under the captain record's lock. Like
// the captain_* categories they are repo-keyed GLOBAL-chain entries
// (payload.repo + payload.workflow) belonging to no run, are not
// decision-bearing, and are deliberately NOT issue-comment activity
// categories.
// E79.1 / #3725 added scheduled_run_started, scheduled_run_skipped and
// scheduled_run_refused, written by backend/internal/scheduler's Ticker once
// per due schedule window it decides (a new run, an Idempotency-Key replay of
// an existing one, or an admission refusal carrying its code). They ride the
// GLOBAL chain because a refusal has no run; the run linkage travels in
// payload.run_id. Like the captain_* categories they are not issue-comment
// activity categories (docs/issue-comment-surfaces.md is untouched).
// #3921 (E79 / #3726) added the four upkeep categories. upkeep_report_recorded
// is written once per ingested upkeep_report artifact on
// POST /v0/runs/{run_id}/plan (the plan-stage discriminator's third additive
// sibling), carrying the content hash, per-source entry counts and the dedupe
// duplicates. upkeep_disposition_recorded, upkeep_finding_filed and
// upkeep_finding_skipped are emitted by the later upkeep children (#3923 /
// #3924: the captain's per-finding disposition and the apply step's
// filed/skipped outcome); registering them now lets fishhawk_await_audit arm
// on them before their writers land. Like grooming_report_recorded they are
// INTERNAL, not issue-comment activity categories
// (docs/issue-comment-surfaces.md is untouched).
// #3923 added upkeep_apply_window_closed, the upkeep family's WATERMARK
// (audit/grooming_window.go): the #3924 apply appends one per upkeep-report
// artifact it settles, on approve AND reject, after which a capture for that
// artifact is refused (409 upkeep_window_closed). INTERNAL, audit-only.
// #3924 added upkeep_apply_completed: the on-approval upkeep apply's ONE
// summary row per apply (filed / skipped / failed / budget_exhausted counts,
// or degraded:true with a named degrade_reason when the apply did not run).
// INTERNAL, NOT an issue-comment activity category — like the other upkeep
// rows it is read through GET /v0/runs/{id}/audit only
// (docs/issue-comment-surfaces.md is untouched).
// #3763 (E80.6) added upkeep_inflight_pass_completed: the in-flight advisory
// pass's ONE summary row on the scan run (sent / already_sent / per-run skip
// counts, or degraded:true with a named degrade_reason). INTERNAL, audit-only,
// NOT an issue-comment activity category, like the other upkeep rows.
// E82.2 / #3779 (ADR-085 rules 3 and 6) added the two post-merge OUTCOME fact
// records written by backend/internal/mergeoutcome under the system actor
// "merge-outcome-observer": run_merge_reverted (a default-branch push whose
// revert signal resolves to a run's forge-confirmed merge, with the
// forge-diff attestation inverse_diff | partial_inverse | signal_only) and
// run_merge_ci_observed (the merge commit's CI conclusion fixed at maturity).
// Both are deduped per (run, reverting commit / merge commit), carry only
// forge-attested facts (no commit message, PR body or other prose), and are
// INTERNAL fact records, NOT issue-comment surfaces
// (docs/issue-comment-surfaces.md is untouched).
// E82.1 / #3778 (ADR-085 rule 4) added delegation_shadow_evaluated, the
// record-only BLIND shadow stamp: server/delegation_shadow.go appends one,
// actor system, after a HUMAN's decision on a delegable class (approve,
// route_fixup, waive, retry, merge), recording what delegation would have done
// on the pre-decision state. It grants nothing, is INTERNAL, and must never be
// an issue-comment activity category (docs/issue-comment-surfaces.md records
// it as deliberately not a surface).
// #3964 (ADR-087) added stage_concurrency_queued and
// stage_concurrency_admitted: server/stage_concurrency.go appends one queued
// row per queue episode when the host-dispatch marker queues a grouped local
// stage behind its group's holders, and one admitted row on every grouped
// admission. Best-effort, actor system, INTERNAL — deliberately NOT
// issue-comment activity categories (read through GET /v0/runs/{id}/audit).
// #4191 added stage_concurrency_promoted: server/stage_concurrency_promote.go
// appends it INSIDE the promotion transaction (an append failure rolls the
// promotion back) when an operator moves a queued waiter to the front of its
// group. Actor = the operator subject (user, or agent for a delegated
// operator-agent token). INTERNAL — NOT an issue-comment activity category,
// so docs/issue-comment-surfaces.md is untouched. The merge-candidate queue's
// promote is ADR-093 D7's merge_queue_promoted (#4297), a distinct category.
// #4012 (E3775.2) added the seven comms categories as FORWARD registrations,
// the #3921 upkeep precedent: comms_report_recorded, comms_disposition_recorded
// and comms_apply_window_closed are the comms window family's report, capture
// and watermark rows (audit/grooming_window.go, reached through the generic
// FamilyWindowAppender), and comms_scan_gathered, comms_draft_filed,
// comms_draft_skipped and comms_apply_completed are the gather and apply rows.
// Nothing emits them yet — their writers are the later #3775 comms phases —
// and registering them now lets fishhawk_await_audit arm on them before those
// writers land. INTERNAL, NOT issue-comment activity categories
// (docs/issue-comment-surfaces.md is untouched).
// E35.4 / #1601 (ADR-053 option A) added alert_incident_filed and
// alert_incident_occurrence, written by the HMAC-authenticated
// POST /v0/triggers/alert ingress (server/alert_trigger.go) for an ACCEPTED
// alert only — a rejection is never audited, so an unauthenticated caller
// cannot append to the chain. They ride the GLOBAL chain because an incident
// belongs to no run (an auto-started run travels in payload.auto_start.run_id),
// and they are NOT issue-comment activity categories: the incident issue and
// its occurrence comments are their own egress surfaces
// (docs/issue-comment-surfaces.md).
// E72.59 / #4077 added review_round_redispatched, written by the boot sweep
// (server/review_redispatch.go) once per ADVISORY plan/implement review round
// orphaned by a daemon restart that it re-dispatches against the same plan
// artifact or reviewed head instead of synthesizing *_review_failed. It names
// the orphaned round's *_review_started sequence, which is also the cross-boot
// crash-loop guard: a round already named by one is never re-dispatched again.
// INTERNAL, actor system, NOT an issue-comment activity category
// (docs/issue-comment-surfaces.md is untouched).
// E83.92 / #4219 added review_round_rerun_requested, written by the operator
// re-run verb POST /v0/runs/{run_id}/reviews/rerun (server/review_rerun.go)
// synchronously and before any dispatch, once per verdict-less implement-review
// round an operator re-runs. It names the re-run round's
// implement_review_started sequence (rerun_of_sequence) and the operator
// subject. NOT an issue-comment activity category
// (docs/issue-comment-surfaces.md is untouched).
// E83.64 / #4127 added scope_amendment_lapsed, written by
// scopeamendment.postgresRepo.LapseForStage / LapseForRun (the run
// repository's terminal observers and the one-shot startup backfill) once per
// pending scope amendment flipped to the terminal `lapsed` status, in the same
// transaction as the flip. INTERNAL, actor system, like its
// scope_amendment_requested / scope_amendment_decided siblings — NOT an
// issue-comment activity category (the startup backfill would otherwise
// re-render activity lines onto every stale run's anchor).
// E89.40 / #4679 added scope_amendment_refused, written by the slice-ownership
// guard (server/slice_ownership.go, server/scope_amendment.go) when a
// decomposition child's mid-stage scope amendment names a path a non-ancestor
// sibling slice declares: at request time (actor agent, no row created, no
// budget spent), at an operator's approve (actor user, the row stays
// pending), or (#4798) on the resume and scope-completeness amend channels,
// phases resume and scope_completeness_amend (actor user, no row created).
// INTERNAL like its scope_amendment_* siblings — NOT an
// issue-comment activity category. It is WITHHELD from run-bound audit reads
// by an interim deny-list entry in server/reads.go's
// withholdScopeOverlapFromRunBound, the same deliberate interim deviation from
// ADR-106 as escape_recorded, owned by E89 #4537, that MUST migrate to
// ADR-106's per-category registry flag when that lands.
// E94.3 / #4694 (ADR-117 D3 + Amendment A1, ratified) added escape_recorded,
// written by POST /v0/runs/{run_id}/escapes (server/escape.go): a birth row
// or the single closure row that supersedes it, one row per state change
// (A1.1). INTERNAL — no issue-comment activity line. It is WITHHELD from
// run-bound audit reads (A1.6) by an interim deny-list entry in
// server/reads.go's withholdScopeOverlapFromRunBound — a deliberate interim
// deviation from ADR-106, owned by E89 #4537, that MUST migrate to ADR-106's
// per-category registry flag when that lands.
// E83.61 / #4119 added merge_overlap_overridden, the operator's audited
// override of the merge overlap guard (server/merge_overlap_guard.go),
// appended record-before-commit — INTERNAL, not an issue-comment surface.
// E89.9 / #4582 added delegated_merge_overlap_refused, the delegated may_merge
// arm's record of a refusing merge overlap guard (server/autodrive.go
// mergeOverlapAutoDriveHold), carrying counts plus code, reason and head only
// and deduped per decision — INTERNAL, not an issue-comment surface.
// E87.5 / #4296 added merge_queue_advanced, merge_queue_verified,
// merge_queue_merged and merge_queue_overlap_refused, the ADR-093 D3
// merge-on-pass rows (server/merge_queue_merge.go, merge_candidate_queue.go),
// plus merge_dispatch_settled, the D1 dispatch-ledger outcome row —
// INTERNAL, not issue-comment surfaces. Since #5604 merge_queue_overlap_refused
// names the blocking/undetermined runs and shared paths, so it is WITHHELD
// from run-bound audit reads by an interim deny-list entry in
// server/reads.go's withholdScopeOverlapFromRunBound — the same deliberate
// interim deviation from ADR-106, owned by E89 #4537, that MUST migrate to
// ADR-106's per-category registry flag when that lands.
// E87.6 / #4297 (ADR-093 D4) added merge_queue_ejected, the ONE ejection
// record per ejected merge-queue entry naming its reason and a closed
// next_step (server/merge_queue_eject.go), and FORWARD-registered
// merge_queue_promoted, ADR-093 D7's promote row whose writer is a later
// slice of the same issue (server/merge_queue_promote.go) — both INTERNAL,
// actor system / operator, not issue-comment surfaces.
// E87.7 / #4298 (ADR-093 D8) added merge_queue_resumed, the restart resume's
// record of what it did with a live head-of-line entry it found at its last
// recorded step (server/merge_queue_resume_verifying.go). Its payload names
// only THIS run's own entry, claim and head, so it is run-bound-readable
// under ADR-106 (no ADR-106 registry flag exists yet) — INTERNAL, actor
// system, not an issue-comment surface.
// E87.17 / #4685 (ADR-112 R3) added merge_queue_intent_withdrawn, the
// withdraw-intent verb's row: the operator withdrew a YIELDED entry's merge
// intent, settling it dropped intent_withdrawn, appended INSIDE the
// withdrawal transaction (server/merge_queue_withdraw.go; an append failure
// rolls the withdrawal back). Its payload names only THIS run's own entry,
// repo, base ref, head, intent and yield reason, and NO yield_detail (the
// untrusted forge text), so it is run-bound-readable under ADR-106 (no
// ADR-106 registry flag exists yet) — INTERNAL, actor = the operator, not an
// issue-comment surface.
// E115.3 / #5646 (ADR-150 D4, D7) FORWARD-registered
// merge_queue_candidate_invalidated, the speculative train's record that a
// live candidate was invalidated: one row per invalidated candidate, appended
// on the INVALIDATED candidate's own run chain inside the same transaction as
// the invalidating store write (mergequeue's InvalidationHook; its writer is
// #5648, so a hook error rolls the mutation back). Its payload names only
// that run's own candidate_id, entry_id, run_id, repo, base_ref, position,
// creation train_revision, its own head_sha and the closed-vocabulary D4
// cause. It never names the triggering entry, run or head, and never the
// C(k-1) or C(k) SHAs (which carry other runs' content), so it is
// run-bound-readable under ADR-106 (no ADR-106 registry flag exists yet) and
// withholdScopeOverlapFromRunBound needs no entry for it — INTERNAL, actor
// system, not an issue-comment surface.
// E115.5 / #5648 (ADR-150 D2) registered merge_queue_candidate_built, the
// speculative train's record that a candidate commit C(k) was built for an
// entry (merge(C(k-1), H(k)) created on its fishhawk-queue/** branch with the
// exact parents checked, then marked built under the per-base lock). One row
// per built candidate, on the BUILT entry's own run chain
// (server/merge_queue_train_build.go). Its payload carries OWN-RUN fields
// only — candidate_id, run_id, position, head_sha (the entry's own H(k)),
// base_ref and train_revision — never C(k-1), C(k) or another run's id or
// head (ADR-106), so it is run-bound-readable (no ADR-106 registry flag
// exists yet) — INTERNAL, actor system, not an issue-comment surface.
// E88.1 / #4525 added campaign_auto_start_refused, the campaign driver's
// global-chain record that a running campaign cannot be auto-started (its
// RunStarter returned a campaigndriver.StartRefusal, e.g. a local resolution
// with no working_dir binding), written once per (campaign, reason) while the
// campaign stays running (campaigndriver/driver.go). It is run-bound-readable
// under ADR-106 (no ADR-106 registry flag exists yet): it is campaign-scoped
// and names no run at all, carrying only the campaign id, the refused item's
// issue ref and server-constant reason, runner kind and detail, never a
// working_dir or other run's data — INTERNAL, actor system, not an
// issue-comment surface.
// #5266 added campaign_item_run_abandoned, the global-chain record that a
// campaign item start (the operator item start in server/campaign_item_start.go
// or the campaign driver) minted a run it could not link and cancelled it:
// reason claim_conflict (another starter won the item), link_failed,
// transition_failed or start_incomplete, with `cancelled` the TRUE outcome of
// the cancel, which runs FIRST (the row is appended after it; an append
// failure WARN-logs every payload field). It is a GLOBAL-CHAIN INTERNAL kind,
// actor system, not an issue-comment surface (the campaign_auto_start_refused
// precedent). Unlike campaign_auto_start_refused it is NOT run-bound-readable
// under ADR-106: its payload names winner_run_id, ANOTHER starter's run, so it
// is intended WITHHELD from run-bound (mcp:run:*) readers. It carries no run
// id on the row itself (RunID nil), so no per-run audit read returns it; the
// only read that could reach it is the global feed, whose interim run-bound
// deny-list (server/reads.go withholdScopeOverlapFromRunBound) does not yet
// name it. That file is not edited here (#5266 approval condition X5); the
// ADR-106 registry-flag follow-up (E89 #4537) owns the withhold.
// E88.4 / #4528 added campaign_gate_decision_required and
// campaign_gate_decision_cleared, the campaign driver's RUN-chain record that
// its gate actor returned a DecisionRequired outcome (once per occurrence key:
// run, decision_state, action, gate stage or "run") and that a later
// non-decision outcome whose stage read positively showed the gate no longer
// parked cleared it (campaigndriver/driver.go). Actor system, INTERNAL, not an
// issue-comment surface. Both are run-bound READABLE: the payload names only
// this run's own campaign_id, issue_ref, run_id, gate stage and closed-set
// tokens (never the actor's note, so no cross-run identifier). This comment is
// an INTERIM registration under ADR-106's existing audit-category mechanism —
// not ADR-106 registry option B, and no new ADR is needed; both take the
// mandatory run-bound flag when #4599 / E89 #4537 lands.
// E80.28 / #5229 (ADR-143 Amendment A1) added the three waive-proposal rows,
// each appended through audit.GuardedChainAppender under the run-row lock
// (server/waive_proposal.go, server/waive_proposal_decide.go):
// concern_waive_proposed (actor = the proposing operator agent),
// concern_waive_proposal_rejected (actor = the human who rejected it on a Web
// UI session) and concern_waive_proposal_dropped (actor system, cause
// head_moved: the recorded run head moved off the proposal's head). All three
// are INTERNAL, not issue-comment activity, like concern_labelled. They are
// INTENDED run-bound READABLE, so server/reads.go's
// withholdScopeOverlapFromRunBound carries no deny-list entry for them: the
// payload names only this run's concern id, proposal and entry sequences, head
// SHAs, the server-written check_key, category and severity, and the operator
// agent's reason, evidence and tradeoff text. That text is credential-scanned
// on write but the scan is BEST EFFORT (redaction.RedactDefault refuses only
// its DefaultPatterns), and the run's own agent can read the operator agent's
// reasoning about its flagged diff. That is the same posture as
// concern_waived and concern_labelled, which carry the same class of reason
// text and are not withheld. This comment is an INTERIM registration under
// ADR-106's existing audit-category mechanism, not ADR-106 registry option B;
// all three take the mandatory run-bound flag when #4599 / E89 #4537 lands.
// #5308 added acceptance_reopen_awaiting_operator, the stage-scoped system row
// server/acceptance.go appends when a fix-up push re-opened a settled
// acceptance stage that no dispatcher will run. It is a PAGE-CLASS marker
// projected by issuecomment.pageClassEvents (pings-only: no activityCategories
// entry, no Notifier method). It is INTENDED run-bound READABLE, because its
// payload names only this run's own stage id, stage state, head SHA, runner
// kind, auto_dispatch flag and a server-written reason, so
// withholdScopeOverlapFromRunBound needs no entry for it. It takes the
// mandatory run-bound flag when #4599 / E89 #4537 lands.
// #5562 added campaign_driver_act_awaiting_operator, a stage-scoped system row
// server/campaign_gate_outcome.go appends when a campaign-driver act leaves a
// stage parked at awaiting_host_dispatch on a run no dispatcher will spawn. It
// is a pings-only PAGE-CLASS marker projected by issuecomment.pageClassEvents
// (no activityCategories entry, no Notifier method). It is INTENDED run-bound
// READABLE because its payload names only this run's own stage id, type and
// state, the park episode key, the driver's delegation verb, runner kind, the
// auto_dispatch flag, a closed next_action and a server-written reason. It is
// an interim ADR-106 registration that takes the mandatory run-bound flag with
// #4599 / E89 #4537.
// E110.50 / #5486 added run_dispatch_hold_set and run_dispatch_hold_cleared,
// the operator per-run dispatch hold verb's pair (POST
// /v0/runs/{run_id}/dispatch-hold, server/run_dispatch_hold.go). Since #4762
// the pair forms EPISODES: a cleared row stamped clears_set_sequence ends
// exactly the set row it observed (a legacy cleared row with no stamp ends
// any older set, latest-wins), and the active episode decides whether the run
// (and, through the DecomposedFrom / ParentRunID ancestry walk, its
// descendants) is held at the host-dispatch marker. Both are INTERNAL, not
// issue-comment surfaces (no Notifier method, no activityCategories entry).
// run_dispatch_hold_set is WITHHELD from run-bound (mcp:run:) readers as a
// WHOLE category, whatever its payload (ADR-106 per-category readability, no
// category split): a set row may carry the until_merged list, other runs'
// ids and PR numbers. run_dispatch_hold_cleared stays run-bound READABLE: its
// payload is the action, a reason, the actor and clears_set_sequence, never a
// target id; its actor is the operator, or system:dispatch-hold for an
// until_merged auto-release (reason until_merged_satisfied).
// run_dispatch_hold_until_merged_unsatisfiable (#4762) is the guarded, one
// per (set_sequence, target) notice that an until_merged target can no longer
// merge: an INTERNAL page-class marker (issuecomment/ping.go projects it),
// system actor system:dispatch-hold, WITHHELD from run-bound readers (its
// payload names the target run and PR). The cross-run projections of the set
// row are the dispatch_hold blocks that can carry an ANCESTOR's hold
// (inherited true, held_run_id the ancestor): GET /v0/runs/{id}, the
// host-dispatch marker's 409 run_dispatch_held details, the hold verb's
// post-act 200, the campaign status awaiting block, and the watch status
// runs[] and items[].awaiting blocks. Each is projected through the
// server's forViewer (#6198): an inherited hold whose held ancestor the
// caller could not GET directly (a watch seat: exact account and the seat's
// repository; any other caller: account ownership plus repository
// visibility, a fault reads hidden) renders as exactly
// {"held":true,"inherited":true}, naming no ancestor, reason or holder. The
// host dispatcher's refusal detail never names an inherited hold's ancestor.
// For a run-bound mcp:run: caller handleGetRun still empties a VISIBLE
// inherited block's reason and held_by, so no other run's operator text or
// actor reaches it. This comment is an INTERIM
// registration under ADR-106's existing audit-category mechanism, not ADR-106
// registry option B; all three take the mandatory run-bound flag when #4599 /
// E89 #4537 lands.
// #5714 (E116.5, ADR-151 D2(a), watch-set holds; vocabulary in
// server/run_dispatch_hold_watch.go) adds keys and four kinds. A set row now
// carries a setter ({kind watch|operator|human, subject, seat_id,
// seat_generation, delay_threshold_minutes, campaign_id, delay_key}; a row
// with none reads as operator), expires_at, evidence_paths and
// supersedes_watch_set_sequence; a cleared row carries release
// (manual|expired|until_merged_satisfied|superseded), cleared_setter_kind,
// superseded_by_set_sequence and authority {kind, basis, unverified}. The four
// added kinds are INTERNAL (no Notifier method, no activityCategories entry):
// run_dispatch_hold_renewed (an expiry replaced with a fresh reason; WITHHELD
// from run-bound readers, it carries expires_at), run_dispatch_hold_notice
// (claim / outcome of a mandatory notice; WITHHELD),
// run_dispatch_hold_delay_escalated (claim / outcome of one escalation per
// (delay_key, multiple) on the key's anchor run; WITHHELD, it names other
// runs) and
// run_dispatch_hold_clear_refused (one refused clear, renew or supersede per
// (set_sequence, actor, code); run-bound READABLE: same-run sequences, the
// actor and a closed code only). These are interim ADR-106 registrations that
// take the mandatory run-bound flag with #4599.
// #5497 added the two stall-watch pages, stage-scoped system rows
// (actor subject system:stall-watch) that server/stall_watch.go appends when a
// failed stage (stage_failed_awaiting_operator) or a dispatchable decomposition
// child (child_dispatch_awaiting_operator) has seen no operator or driver act
// past the threshold. Both are PAGE-CLASS markers projected by
// issuecomment.pageClassEvents (pings-only: no activityCategories entry, no
// Notifier method). Both are INTENDED run-bound READABLE: their payloads carry
// only this run's own stage id, stage type and state, closed-set tokens
// (failure category, run state, next action), server-computed timestamps and
// durations, the episode key and a server-written reason, never the stage's
// failure_reason or any agent text. in_flight_siblings and
// effective_max_parallel on the child row are COUNTS, not cross-run
// identifiers. parent_run_id (and next_action_target, which repeats it) on the
// child row is the ONLY cross-run field, and it equals the child run's own
// decomposed_from, which the child's run row already exposes, so
// withholdScopeOverlapFromRunBound needs no entry for either category. This
// comment is an INTERIM registration under ADR-106's existing audit-category
// mechanism, not ADR-106 registry option B; both take the mandatory run-bound
// flag when #4599 / E89 #4537 lands.
// #5473 (ADR-030 Amendment A1) added run_budget_override_bound, the run-chain
// row (actor system) binding an ADR-030 budget_override grant to the run it
// admitted (server/dispatch_budget.go bindBudgetOverride, at create and at
// recover). The host-dispatch budget evaluator walks it through DecomposedFrom
// to exempt that run and its decomposition descendants. It is INTERNAL and
// OPERATOR-ONLY, not an issue-comment surface (no Notifier method, no
// activityCategories entry), and NOT run-bound readable: its same-run payload
// carries spend figures (period, limit_usd, spent) and no run-bound reader
// needs it, so server/reads.go withholdScopeOverlapFromRunBound carries a
// deny-list entry for it. Both this comment and that entry are INTERIM under
// ADR-106's existing audit-category mechanism, not ADR-106 registry option B;
// the entry migrates into the per-category registry flag when E89 #4537
// lands. A revert of #5473 KEEPS this registration and the deny-list entry,
// because rows persisted before the revert outlive it.
// #5307 added acceptance_scenarios_not_pushed, the stage-scoped row the
// acceptance runner's signed NON-push persist report writes (persist_outcome,
// push_attempted, reason, branch, attempt_sequence, report_key). It is
// INTERNAL and chain-only, not an issue-comment surface (no Notifier method,
// no activityCategories entry), and WITHHELD from run-bound reads: its reason
// carries agent-choosable file names and git stderr (stripped, redacted and
// bounded, still untrusted), so server/reads.go withholdScopeOverlapFromRunBound
// carries a deny-list entry for it. Both this comment and that entry are
// INTERIM under ADR-106's existing audit-category mechanism, not ADR-106
// registry option B; the entry MUST migrate into the per-category registry
// flag when E89 #4537 lands. A revert of #5307 KEEPS this registration and the
// deny-list entry, because rows persisted before the revert outlive it.
// E115.18 / #5753 (ADR-156) added merge_window_opened, merge_window_in_effect,
// merge_window_wait_overdue and merge_window_closed, the operator merge
// window's lifecycle rows. Each is a GLOBAL-CHAIN INTERNAL kind appended on
// the account chain through audit.AppendGlobalChainedTx inside the store
// transaction that makes the transition (mergequeue store_window.go Record;
// writers in server/merge_window.go), not an issue-comment surface. The actor
// is the operator for opened and for closed-by-release, system otherwise.
// merge_window_closed carries reason pr_merged, pr_closed, released or
// open_bound_expired; merge_window_wait_overdue is written once per window.
// They carry no run id (RunID nil), so no per-run audit read returns them.
// Their payload names the opener and the pull request, so they are NOT
// run-bound readable: the only read that reaches them is the global feed,
// where a run-bound bearer has a nil repo filter, and server/reads.go
// withholdScopeOverlapFromRunBound carries a deny-list entry for all four,
// withholding them from run-bound and watch-seat subjects. That entry is
// INTERIM under ADR-106's existing audit-category mechanism, not ADR-106
// registry option B, and MUST be absorbed by ADR-106's per-category registry
// flag when E89 #4537 lands (X8d). A revert of #5753 KEEPS these four
// registrations and the four deny-list entries, because rows written while
// the window was live outlive the revert; a revert that drops them must
// re-add them by hand. The same change adds return_to_place to
// merge_queue_resumed's action list: the restart resume finishing a window
// refusal's return of a verifying entry to its place (ADR-156 X2).
// E115.15 / #5721 (ADR-152 D4, amended by ADR-156 D5) added
// merge_queue_external_advance: one GLOBAL-CHAIN INTERNAL row per recorded
// base advance the queue did not land, appended on the base account's chain
// through audit.AppendGlobalChainedTx inside the store transaction that
// writes the merge_queue_external_advances record (mergequeue
// store_external_advance.go Record; writer server/merge_queue_external_advance.go),
// actor system, not an issue-comment surface. It carries no run id (RunID
// nil). Its payload names a forge actor and a pull request outside any
// bearer's run, so server/reads.go withholdScopeOverlapFromRunBound carries a
// deny-list entry for it, withholding it from run-bound and watch-seat
// subjects. That entry is INTERIM under ADR-106's existing audit-category
// mechanism and MUST migrate to ADR-106's per-category registry flag with
// E89 #4537. A revert of #5721 KEEPS this registration and the deny-list
// entry, because rows written while it was live outlive the revert.
// E119.1 / #5933 (ADR-159 D1 Storage) added the five captain-request
// categories: captain_request_raised, captain_request_answered,
// captain_request_withdrawn, captain_request_dismissed and
// captain_request_retired. They are GLOBAL-chain entries (RunID nil) keyed by
// payload.repository, written by backend/internal/captainrequest's Desk via
// AppendGlobalChainedTx in the transaction that makes the transition. The
// chain is authoritative; the captain_requests table (0128) is rebuilt from
// them. They are INTERNAL, not issue-comment surfaces. The production writers
// are the captain-request routes (backend/internal/server/captain_request*.go,
// #5934) and the retirement evaluator (#5935). The generic GET /v0/audit
// feed applies two captain-request controls (server/reads.go,
// server/captainrequest_audit.go). First, a caller without read:audit
// (anonymous callers and bearers lacking it) sees NO captain_request_* entry,
// category-named reads included (withholdRestrictedAuditWithoutScope; Captain
// ruling 2026-12-24, option A). Second, #5936's containment envelopes every
// entry for every caller that passes that check, so agent and run-bound
// readers holding read:audit see ENVELOPED entries (the reference members
// plus the whole stored payload inside the CAPTAIN REQUEST envelope), never a
// question, detail, command or note as a structured member (Captain ruling
// D27 A, K3). Such a caller, run-bound included, sees the enveloped entries of
// its account plus untenanted ones; an untenanted caller is not
// account-filtered. The envelope covers injection, not confidentiality. That
// agent-feed posture is INTERIM under ADR-106; absorbing the wider
// isAgentSubject audience into E89 #4537's per-category registry needs an
// agent-reader readability dimension, which needs an ADR-106 amendment. The
// compliance export refuses every agent identity (#6009).
// #5934 added captain_request_refused: one row per refusal the captain-request
// route guards serve to an ineligible identity (run-bound, first-officer seat,
// watch seat, host dispatcher, or an operator agent on answer and dismiss).
// GLOBAL chain, in the caller's account, actor kind agent. It is NOT in
// captainrequest.AllCategories, so the Desk fold, rebuild and containment
// never read it; the read:audit withhold above does cover it. Its
// classification is run-bound READABLE to read:audit callers (payload:
// refused_actor, code, method, fixed verb label; no request text, no other run
// id). The row's actor_subject names the refused identity, which for a
// run-bound token is that run's id, so a run-bound read:audit reader in the
// same account can read another run's id there (the payload carries none; the
// sibling crew_escalation_decision_refused records the same subject). INTERIM
// under ADR-106 (E89 #4537 absorbs it). Rows are not deduplicated: each
// repeated refused call appends one (a named residual, beside #6010).
//
// plan_defect (ADR-165 D1, #6241) is internal evidence. The ordinary
// feeds withhold it from run-bound subjects, watch seats and callers
// without audit access, and contain it for other readers. This is interim
// under ADR-106 A1 (#4537). Carry the denial into the registry flag (#4599)
// and retain the reader protections on writer rollback.
var KnownCategories = map[string]struct{}{
	"acceptance_dispatched":                   {},
	"acceptance_outcome_recorded":             {},
	"acceptance_recorded":                     {},
	"acceptance_reopen_awaiting_operator":     {},
	"acceptance_reopened":                     {},
	"acceptance_scenario_regression":          {},
	"acceptance_scenario_retirement_dropped":  {},
	"acceptance_scenarios_not_pushed":         {},
	"acceptance_scenarios_pushed":             {},
	"acceptance_skipped_out_of_scope":         {},
	"acceptance_stage_omitted":                {},
	"acceptance_triage_arbitrated":            {},
	"acceptance_triage_decided":               {},
	"acceptance_verdict_unshipped":            {},
	"agent_request_failed_alert":              {},
	"alert_incident_filed":                    {}, // E35.4 / #1601: an accepted alert filed a new incident issue (global chain)
	"alert_incident_occurrence":               {}, // E35.4 / #1601: a repeat alert commented on its existing incident issue (global chain)
	"anchor_ping_posted":                      {},
	"api_token_issued":                        {},
	"api_token_revoked":                       {},
	"approval_comment_refused":                {},
	"approval_conditions_truncated":           {},
	"approval_conditions_unrecorded":          {},
	"approval_predicate_rejected":             {},
	"approval_sla_elapsed":                    {},
	"approval_submitted":                      {},
	"audit_check_publish_degraded":            {},
	"audit_check_publish_recovered":           {},
	"auto_merge_held":                         {}, // #5444 (ADR-180): the publication hold kept a check-gated run from forge auto-merge; reason, detail and next_step, once per reason in a row (server/operator_publication_hold.go) — operator-visible
	"branch_rebased":                          {},
	"branch_reset":                            {},
	"budget_alert":                            {},
	"budget_alert_sent":                       {},
	"campaign_admission_screened":             {},
	"campaign_advanced":                       {},
	"campaign_auto_start_refused":             {},
	"campaign_cancelled":                      {},
	"campaign_dependencies_dropped":           {}, // E86.95 / #4512: POST /v0/campaigns/{id}/drop-dependencies released named held depends_on edges from a pending item, recorded before commit (server/campaign_drop_dependencies.go) — INTERNAL, not an issue-comment surface; a run-less global-chain row naming the actor and carrying the operator's untrusted reason, WITHHELD from run-bound readers (server/reads.go withholdScopeOverlapFromRunBound) until ADR-106's registry flag lands (E89 #4537)
	"campaign_dependencies_refreshed":         {}, // E86.47 / #4358: the monotone tracker-edge refresh added held depends_on edges (server/campaign_dependency_refresh.go) — INTERNAL
	"campaign_driver_act_awaiting_operator":   {},
	"campaign_gate_acted":                     {},
	"campaign_gate_decision_cleared":          {},
	"campaign_gate_decision_required":         {},
	"campaign_gate_paged":                     {},
	"campaign_grooming_source_resolved":       {},
	"campaign_hold_released":                  {}, // E83.100 / #4234: a campaign dispatch hold released (hotfix_terminal | timeout) by the hotfix verb, a status read or the host-dispatch marker, recorded before commit under the system actor (server/campaign_hotfix.go) — INTERNAL
	"campaign_issue_restarted":                {},
	"campaign_issue_settled":                  {},
	"campaign_issue_started":                  {},
	"campaign_item_added":                     {}, // E83.100 / #4234: POST /v0/campaigns/{id}/hotfix added one EXPEDITED item (kind, workflow, reason, optional dispatch hold), recorded before commit (server/campaign_hotfix.go) — INTERNAL
	"campaign_item_autonomy_refreshed":        {},
	"campaign_item_run_abandoned":             {}, // #5266: a campaign item start cancelled a minted run it could not link (server/campaign_item_start.go, campaigndriver) — INTERNAL, global chain, withheld-intent from run-bound readers (names winner_run_id)
	"campaign_items_appended":                 {}, // E86.47 / #4358: POST /v0/campaigns/{id}/items appended issues to an existing campaign, recorded before commit (server/campaign_append.go) — INTERNAL
	"campaign_paused":                         {},
	"captain_assigned":                        {},
	"captain_claimed":                         {},
	"captain_handover_offered":                {},
	"captain_handover_withdrawn":              {},
	"captain_relinquished":                    {},
	"captain_request_answered":                {},
	"captain_request_dismissed":               {},
	"captain_request_raised":                  {},
	"captain_request_refused":                 {}, // #5934 (ADR-159 D2, D3): a refusal served by the captain-request route guards (server/captain_request*.go) to a run-bound, first-officer-seat, watch-seat or host-dispatcher identity, or an operator agent on answer and dismiss — INTERNAL, not an issue-comment surface; GLOBAL chain, actor kind agent; withheld from callers without read:audit; run-bound READABLE (payload: refused_actor, code, method, fixed verb label; no request text, no other run id); the actor_subject names the refused identity, for a run-bound token that run's id; not a captainrequest.AllCategories member; interim ADR-106 (E89 #4537)
	"captain_request_retired":                 {},
	"captain_request_withdrawn":               {},
	"child_dispatch_awaiting_operator":        {}, // #5497: stall-watch page for a dispatchable decomposition child nobody dispatched (server/stall_watch_children.go) — pings-only page-class marker
	"child_pushed":                            {},
	"conflict_resolution_pushed":              {},
	"conflict_resolution_review_skipped":      {}, // #4795: the conflict-resolution report's automatic review did not start a round (reason resolution_docs_only | decomposed_parent); payload is this run's ids and SHAs, a closed reason slug, validated repo paths and a count, no free text, so it is run-bound-readable under ADR-106 (server/conflictresolution_review.go) — INTERNAL
	"child_redriven":                          {},
	"children_settled":                        {},
	"ci_failure_retry_dispatched":             {},
	"ci_green":                                {},
	"ci_retry_exhausted":                      {},
	"ci_retry_skipped":                        {},
	"ci_retriggered":                          {}, // E83.49 / #4082: fishhawk_retrigger_ci re-ran the PR's failed CI at the current head (server/retrigger_ci.go) — INTERNAL
	"clarification_answered":                  {},
	"clarification_answers_truncated":         {},
	"clarification_requested":                 {},
	"comms_apply_completed":                   {}, // #4012: the comms apply's one summary row (writer: comms apply phase)
	"comms_apply_window_closed":               {}, // #4012: comms capture-window watermark (writer: comms apply phase, via audit.FamilyWindowAppender)
	"comms_disposition_recorded":              {}, // #4012: the captain disposed a comms-report entry (writer: comms capture phase)
	"comms_draft_filed":                       {}, // #4012: the comms apply filed a draft (writer: comms apply phase)
	"comms_draft_skipped":                     {}, // #4012: the comms apply skipped a draft (writer: comms apply phase)
	"comms_report_recorded":                   {}, // #4012: one per ingested comms report artifact (writer: comms ingest phase)
	"comms_scan_gathered":                     {}, // #4012: the comms gather's one scan summary row (writer: comms gather phase)
	"concern_addressed_by_condition":          {},
	"concern_auto_closed":                     {},
	"concern_defer_failed":                    {},
	"concern_deferred":                        {},
	"concern_label_failed":                    {}, // E94.8 / #4841: corrective after a failed relabel write that followed the concern_labelled intent (server/label_concern.go) — INTERNAL
	"concern_labelled":                        {}, // E94.8 / #4841 (ADR-117 D1 phase 3): a human relabelled a concern's judgement or duplicate_of, recorded before the write (server/label_concern.go) — INTERNAL, not issue-comment activity
	"concern_note_backfilled":                 {},
	"concern_rolled_up":                       {}, // E94.1 / ADR-117 D2 (#4692): child-slice HIGH/MEDIUM concerns copied into the parent ledger; written by server/concern_rollup.go; operator-visible through issuecomment's activityCategories
	"concern_relitigation_suppressed":         {},
	"concern_resolution_vetoed":               {},
	"concern_resolve_failed":                  {}, // E83.53 / #4086: corrective after a failed resolve transition (server/resolve_concerns.go)
	"concern_resolved_with_evidence":          {}, // E83.53 / #4086: a human operator resolved a routed concern as addressed on operator evidence (server/resolve_concerns.go)
	"concern_waive_failed":                    {},
	"concern_waive_proposal_dropped":          {}, // E80.28 / #5229 (ADR-143 A1): a pending waive proposal went stale (cause head_moved) and was dropped by a later confirm pre-check or proposal (server/waive_proposal.go) — INTERNAL, actor system, run-bound readable (INTERIM, see header)
	"concern_waive_proposal_rejected":         {}, // E80.28 / #5229 (ADR-143 A1): a human on a Web UI session rejected a pending waive proposal; the concern stays open (server/waive_proposal_decide.go) — INTERNAL, run-bound readable (INTERIM, see header)
	"concern_waive_proposed":                  {}, // E80.28 / #5229 (ADR-143 A1): an operator agent proposed a waive of a server_check concern for a human to confirm; clears nothing (server/waive_proposal.go) — INTERNAL, not issue-comment activity, run-bound readable (INTERIM, see header)
	"concern_waived":                          {},
	"consolidated_pr_opened":                  {},
	"consolidated_review_diff_truncated":      {},
	"cost_recorded":                           {},
	"counterfactual_observed":                 {}, // E85.3 / #4143: one runner-executed plan-declared counterfactual, recorded at raw trace upload from the signed bundle (server/counterfactual_observed.go) — INTERNAL, a GREEN one raises a server_check control_unpinned concern
	"crew_escalation_decision_refused":        {}, // #5927 (ADR-081 rule 2): the crew-escalation ruling verb refused an agent identity (crew_escalation_requires_human, or self_decision for a run-bound token), global chain (server/crewmessage.go) — INTERNAL, not an issue-comment surface; payload {refused_actor, code, method, verb, sent_sequence?} stores no raw request value. ADR-106 interim note: intended run-bound READABLE, taking ADR-106's mandatory per-category flag when that registry lands (E89 #4537); the payload names no other run, so no interim server/reads.go deny-list entry. On the run-bound arm the row's actor subject names the refused run; it stays run-bound readable on the precedent of first_officer_action_refused, which carries a seat subject and is not withheld
	"crew_escalation_page":                    {}, // E116.16 / #5769 (ADR-151 D10): the outcome of paging the sitting captain on a repository-anchored ROOT crew escalation (paged | claim_failed | queue_full | vacant | unavailable | no_channel). A RUN-LESS global-chain row written by server/crew_escalation_page.go after the page is handed to the push channel — INTERNAL, not an issue-comment surface; withheld from run-bound (mcp:run:) readers and callers lacking read:audit, and an untenanted row from tenanted readers, on GET /v0/audit, interim under ADR-106 / #4599
	"crew_finding_convert_failed":             {},
	"crew_finding_converted":                  {},
	"crew_message_delivered":                  {}, // a RUN-LESS row is withheld on GET /v0/audit as crew_escalation_page is
	"crew_message_disposed":                   {}, // a RUN-LESS row is withheld on GET /v0/audit as crew_escalation_page is
	"crew_message_escalated":                  {}, // a RUN-LESS row is withheld on GET /v0/audit as crew_escalation_page is
	"crew_message_sent":                       {}, // a RUN-LESS row is withheld on GET /v0/audit as crew_escalation_page is
	"crew_work_request_filed":                 {}, // a RUN-LESS row is withheld on GET /v0/audit as crew_escalation_page is
	"decomposition_child_cancelled":           {}, // #4186: a parent cancel or the orphan backfill cancelled this decomposition child (childcancel) — INTERNAL, not in issuecomment activityCategories
	"delegated_merge_overlap_refused":         {}, // E89.9 / #4582: the delegated may_merge arm was refused by the merge overlap guard; counts only, no other run's ids or paths (server/merge_overlap_guard.go) — INTERNAL, not an issue-comment surface
	"delegation_confirmed":                    {},
	"delegation_lower_proposed":               {},
	"delegation_shadow_evaluated":             {},
	"demand_sources_recorded":                 {}, // ADR-161 D6 / #5996: where each migrated repository demand field a stage resolved came from (spec | host_fallback | default | unreported), recorded at raw trace upload from gate_evidence.demand_sources plus an unreported entry per registered runner field the runner did not report (server/demand_sources.go) — INTERNAL, not an issue-comment activity line, read by the gate view; run-bound readable (ADR-106): the payload names only the same run's stage_id, spec field paths and deprecated variable names, never a value
	"deploy_preflight_refused":                {},
	"deploy_run":                              {},
	"deployment_dispatch_failed":              {},
	"deployment_dispatched":                   {},
	"deployment_outcome_recorded":             {},
	"deployment_rollback_completed":           {},
	"deployment_rollback_initiated":           {},
	"diff_secrets_detected":                   {}, // E80.3 / #3760: the deterministic diff secrets check raised server_check concerns for credential-shaped additions (server/diff_secrets.go) — INTERNAL, locations and pattern classes only
	"digest_marked_read":                      {},
	"dispatch_reaper_failed":                  {},
	"stage_infra_parked":                      {},
	"stage_infra_park_budget_exhausted":       {},
	"document_injected":                       {},
	"document_injection_degraded":             {}, // E55.7 / #3746: run-admission declarations withheld from a served prompt (repodoc.RecordWithheld)
	"document_truncated":                      {},
	"dispatch_watchdog_elapsed":               {},
	"escalation_fired":                        {},
	"escape_recorded":                         {}, // E94.3 / #4694 (ADR-117 D3 + A1): one append-only row per escape state change — a birth or its single-successor closure (server/escape.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound audit reads (A1.6) by an interim deny-list entry that MUST migrate to ADR-106's per-category registry flag when that lands
	"escalation_persona_attached":             {}, // E55.9 / #3754: fired escalations attached reviewer personas to a review round (server/escalation_persona.go)
	"fan_in_verify_unavailable":               {}, // #4792: a decomposed parent's acceptance was released with no consolidated fan-in verify consulted (orchestrator/fanin_verify_unavailable.go) — INTERNAL, not an issue-comment surface; a signal, never a hold
	"first_officer_action_refused":            {}, // E85.6 / #4148 (ADR-089 D2): a 403 served to a first-officer seat identity, written from writeError on the global chain (server/first_officer_identity.go) — INTERNAL, not an issue-comment surface
	"first_officer_seat_attached":             {}, // E85.6 / #4148 (ADR-089 D1): the captain attached a first-officer seat (token id, scopes; never the plaintext) — INTERNAL, not an issue-comment surface
	"first_officer_seat_retired":              {}, // E85.6 / #4148 (ADR-089 D2): a seat's tokens were revoked because its anchor is terminal/gone (server/first_officer_identity.go) or the captain detached it — INTERNAL, not an issue-comment surface
	"watch_act_notice":                        {}, // #6019 (ADR-151 D2(c)): the claim / outcome rows of one mandatory watch-act notice per (act_category, act_sequence), on the RECIPIENT run's chain (server/watch_act_notice.go) — INTERNAL, not an issue-comment surface; names the act by sequence only, WITHHELD from run-bound readers by server/reads.go's withholdDispatchHoldDetailFromRunBound and from callers lacking read:audit by withholdRestrictedAuditWithoutScope; interim under ADR-106 (#4599 registry flag follow-up)
	"watch_action_refused":                    {}, // E116.2 / #5711 (ADR-151 D1): a refusal served to a watch seat identity (the bearerAuth fence, resolveWatchSeat, or writeError's 403 hook incl. the /mcp tool gate), global chain (server/watch_seat_identity.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound audit reads (it names the seat, repository and refused route) by an interim deny-list entry in server/reads.go's withholdScopeOverlapFromRunBound, owned by E89 #4537, that MUST migrate to ADR-106's per-category registry flag when that lands
	"watch_clearance_answered":                {}, // E5717.1 / #6036 (phase 1 of #5717, dark until #6037 appends it): the watch clearance's answer row on the subject's chain, payload {run_id, trigger, amendment_id?, outcome, reason?, evidence[], code_overlaps[] and docs_only_overlaps[] as {run_id, path_count}, excluded_targets[], stale_targets[], untenanted_peers (a count), overflow, clearance_id?, hold_sequence?, overlap_key?, seat_generation}, built only by watchClearanceAnsweredFrom with no path string and no untenanted id (server/watch_clearance_audit.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound readers (it names other runs) by server/reads.go's withholdDispatchHoldDetailFromRunBound and readable by the watch seat (exact-account ids and counts only, ADR-151 D4); interim ADR-106, takes the #4599 registry flag
	"watch_seat_attached":                     {}, // E116.2 / #5711 (ADR-151 D1/D2): the sitting captain attached a watch seat (seat id, generation, token id, grant, spend cap, delay threshold, captain binding, unproven; never the plaintext), global chain (server/watch_seat.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound audit reads (it names the grant and the token id) by the same interim withholdScopeOverlapFromRunBound deny-list entry
	"watch_seat_retired":                      {}, // E116.2 / #5711 (ADR-151 D1): a watch seat retired (captain_assigned|captain_claimed|captain_relinquished|captain_changed|retired_by_human|attach_withdrawn) and its OWN token revoked, stating token_revoked (server/watch_seat_identity.go) — INTERNAL, not an issue-comment surface; global chain; payload {seat_id, generation, repository, seat_subject, reason, retired_by, token_id, token_revoked, note?, captain_event_sequence?} (note is a human's free-text retire reason, up to 1000 chars); WITHHELD from run-bound audit reads (the free-text note is an unquarantined channel into an agent) by the same interim withholdScopeOverlapFromRunBound deny-list entry
	"fixup_no_changes":                        {},
	"fixup_pushed":                            {},
	"gate_isolation_recorded":                 {}, // E51.2 / #2135: which ADR-063 gate isolation path a stage's gates ran under, recorded at raw trace upload (server/gate_isolation.go) — INTERNAL, read by the gate view
	"grooming_apply_completed":                {},
	"grooming_apply_started":                  {}, // E54.77 / #3232: once-per-apply progress denominator (server/grooming_apply.go)
	"grooming_apply_window_closed":            {},
	"grooming_churn_filtered":                 {},
	"grooming_disposition_recorded":           {},
	"grooming_mutation_applied":               {},
	"grooming_report_recorded":                {},
	"host_dispatch_refused":                   {}, // E72.13 / #3500: dev-mode host-dispatch refusal (server/devmode.go)
	"implement_review_backstop_elapsed":       {},
	"implement_review_diff_truncated":         {},
	"implement_review_failed":                 {},
	"implement_review_skipped":                {},
	"implement_review_started":                {},
	"implement_reviewed":                      {},
	"implement_security_findings":             {},
	"fixup_concern_unattempted":               {},
	"fixup_pr_body_unsatisfiable":             {},
	"fixup_report_obligations_declared":       {},
	"fixup_reporting_obligation_undelivered":  {},
	"installation_token_issued":               {},
	"signing_key_issued":                      {}, // a run signing key was issued: auth_method, caller kind and subject, peer address and the public key's sha256, never the private half (server/signing_admission.go) — INTERNAL, not an issue-comment surface
	"integration_commit_recorded":             {},
	"invariant_violation":                     {},
	"issue_commented":                         {},
	"issue_context_refreshed":                 {}, // #5219: a plan-stage issue-context refresh found the live issue's prompt-visible title/body/comments differ from the run's cached snapshot (surface plan_prompt), or the plan review rendered a different snapshot than the planner's newest issue_context_rendered row (surface plan_review; its refreshed flag tells a mid-window issue edit from a review-side fallback to the cache) (server/issue_context_refresh.go) — INTERNAL, not an issue-comment surface (not in issuecomment activityCategories; docs/issue-comment-surfaces.md unchanged); intended run-bound READABLE with a same-run-only payload (ids, booleans, counts, closed slugs and sha256 digests; no issue text), and takes the mandatory flag when #4599 lands. INTERIM, not ADR-106 registry option B.
	"issue_context_rendered":                  {}, // #5219: every signed plan-stage /prompt fetch of a run with a cached issue context records the sha256 digest of the prompt-visible snapshot it rendered (refreshed or cached); not drift-gated, never deduped against older digests (only a repeat of the stage's newest digest is skipped), newest wins — the plan review's parity reference (server/issue_context_refresh.go) — INTERNAL, not an issue-comment surface; same run-bound READABLE posture and #4599 flag follow-up as issue_context_refreshed. INTERIM, not ADR-106 registry option B.
	"issue_context_unresolved":                {},
	"lineage_violation":                       {},
	"mcp_token_issued":                        {},
	"merge_observation_recorded":              {},
	"merge_overlap_overridden":                {}, // E83.61 / #4119: an operator merge_run overrode the overlapping-implement guard with allow_overlap + overlap_reason, appended BEFORE the verdict / merge-intent append (server/merge_overlap_guard.go) — INTERNAL, not an issue-comment surface
	"merge_settle_members_refused":            {}, // E39.17 / #4132: a merge on a members-declaring review gate was HELD because no forge identity (merger / latest-APPROVED reviewer) is listed (server/merge_members.go) — INTERNAL, not an issue-comment surface
	"merge_verdict_recorded":                  {},
	"merge_candidate_queue_admitted":          {}, // E83.85 / #4200 (ADR-092 D1): a held merge-candidate pass was admitted as its base's ONE live pass (server/merge_candidate_queue.go) — INTERNAL, not an issue-comment surface
	"merge_candidate_queue_held":              {}, // E83.85 / #4200 (ADR-092 D1): a merge-candidate pass was held behind its base's live pass, consuming no runner slot (server/merge_candidate_queue.go) — INTERNAL, not an issue-comment surface
	"merge_candidate_queue_reanchored":        {}, // E83.85 / #4200 (ADR-092 D2): an active queue entry moved to a new anchored head in place, keeping its place (server/merge_candidate_queue.go) — INTERNAL, not an issue-comment surface
	"merge_candidate_queue_settled":           {}, // E83.85 / #4200 (ADR-092 D4): a queue entry left the line as merged, ejected or dropped, naming the reason (server/merge_candidate_queue.go) — INTERNAL, not an issue-comment surface
	"merge_queue_entered":                     {}, // E87.4 / #4295 (ADR-093 D2): an operator merge_run recorded merge intent and enqueued an eligible run, carrying the verdict prose for slice 2's merge-on-pass; appended BEFORE the queue write (server/merge_run.go) — INTERNAL, not an issue-comment surface
	"merge_base_occupancy_overdue":            {}, // ADR-152 D2 / #4832: stall-watch page for a merge-base occupancy past the ADR-112 approval wait, on the occupying run's own chain, closed fields only (server/stall_watch_merge_base.go) — run-bound readable; pings-only page-class marker
	"merge_base_occupancy_ended":              {}, // ADR-152 D2 / #4832: a PAGED merge-base occupancy ended, appended in the delete's transaction; resolves the overdue page (server/stall_watch_merge_base.go) — run-bound readable; INTERNAL, not an issue-comment surface
	"merge_dispatch_settled":                  {}, // E87.5 / #4296 (ADR-093 D1, first-officer ruling R1): what became of a run's merge-dispatch claim after a failed forge dispatch (released, dispatch_failed) or on reconciliation (reconciled_merged), naming path, head and reason (server/merge_queue_merge.go) — INTERNAL, not an issue-comment surface
	"merge_queue_advanced":                    {}, // E87.5 / #4296 (ADR-093 D3): a merge-intent queue entry's admission auto-advanced its branch, naming prior/new head, merge commit, clean and admission epoch (server/merge_candidate_queue.go) — INTERNAL, not an issue-comment surface
	"human_led_publication_requested":         {}, // #5444 (ADR-180 point 4): one request to open the pull request of an operator publication, written before it is sent (server/operator_publication.go). INTERNAL, not an issue-comment surface
	"human_led_publication_settled":           {}, // #5444 (ADR-180 point 4): how one operator publication ended; the merge hold reads its pr_number to bind the pull request to the publishing run (server/operator_publication_hold.go), server/operator_publication.go writes it — INTERNAL, not an issue-comment surface
	"human_led_publication_started":           {}, // #5444 (ADR-180 point 4): the recorded intent to publish an operator's branch, with the declared commits the merge hold checks (server/operator_publication_hold.go), server/operator_publication.go writes it — INTERNAL, not an issue-comment surface
	"merge_queue_authorized":                  {}, // E89.22 / #4619 (ADR-112 R4): the forge-approval fold's evidence row — qualifying approvals (review id, commit, actor, resolved permission), predicate snapshot, policy version, basis and path — appended in-lock BEFORE any merge verdict row or dispatch claim (server/forge_approval.go) — INTERNAL, not an issue-comment surface
	"merge_queue_candidate_built":             {}, // E115.5 / #5648 (ADR-150 D2): a speculative-train candidate C(k) was built for an entry and marked built, naming only its own candidate_id, run_id, position, head_sha (its own H(k)), base_ref and train_revision, never C(k-1), C(k) or another run's id or head; on the built entry's own run chain (server/merge_queue_train_build.go) — run-bound-readable under ADR-106; INTERNAL, not an issue-comment surface
	"merge_queue_candidate_invalidated":       {}, // E115.3 / #5646 (ADR-150 D4, D7): FORWARD registration — a live speculative-train candidate was invalidated by an order-changing store write, naming only its own candidate, entry, run, position, creation train revision, head and the D4 cause; appended on the invalidated run's chain inside the invalidating transaction (mergequeue InvalidationHook, writer #5648) — run-bound-readable under ADR-106; INTERNAL, not an issue-comment surface
	"merge_queue_external_advance":            {}, // E115.15 / #5721 (ADR-152 D4, ADR-156 D5): a base advance the queue did not land, on a base the queue owns or under an in-effect merge window, naming the tip, pull request or pushed commit, sanitised forge actor, attribution (fishhawk, external, unknown) and basis, global chain, RunID nil, actor system (server/merge_queue_external_advance.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound and watch-seat audit reads by the interim withholdScopeOverlapFromRunBound deny-list entry; a revert KEEPS the registration and the entry
	"merge_queue_ejected":                     {}, // E87.6 / #4297 (ADR-093 D4): ONE row per ejected merge-queue entry, written only by the settling call, naming reason (verify_failed, advance_conflict, forge_merge_refused, pass_not_startable), next_step from the closed vocabulary, fixup_routed (verify_failed), forge_reason and sanitised forge_detail (server/merge_queue_eject.go) — INTERNAL, not an issue-comment surface
	"merge_queue_intent_withdrawn":            {}, // E87.17 / #4685 (ADR-112 R3): the operator withdrew a YIELDED merge-queue entry's merge intent, settling it dropped intent_withdrawn, appended INSIDE the withdrawal transaction (server/merge_queue_withdraw.go); payload carries only this run's ids and no yield_detail, so it is run-bound-readable under ADR-106 — INTERNAL, not an issue-comment surface
	"merge_queue_merged":                      {}, // E87.5 / #4296 (ADR-093 D3): merge-on-pass merged the head of line through the forge pinned to the verified head, naming verdict_head_sha and approval basis (server/merge_queue_merge.go) — INTERNAL, not an issue-comment surface
	"merge_queue_overlap_refused":             {}, // E87.5 / #4296 (ADR-093 D3): merge-on-pass was held by the merge overlap guard; #5604: names the blocking/undetermined runs and shared paths; withheld from run-bound reads (server/reads.go); one row per distinct decision including the blocker set (server/merge_queue_merge.go) — INTERNAL, not an issue-comment surface
	"merge_queue_promoted":                    {}, // E87.6 / #4297 (ADR-093 D7; ADR-150 D4, #5646): the operator promote verb moved an unmarked held entry to the head of its base's held line, or directly behind the last entry it may not displace (a busy held position 1, the derived train head, or an entry whose candidate holds an unresolved landing reservation), appended INSIDE the promotion transaction (server/merge_queue_promote.go) — INTERNAL, not an issue-comment surface; since #6019 (ADR-151 D2(c)) a watch seat may write it, its payload then naming other runs (passed, notice_runs), so the WHOLE category is WITHHELD from run-bound readers by server/reads.go's withholdDispatchHoldDetailFromRunBound and from callers lacking read:audit by withholdRestrictedAuditWithoutScope, human and system rows included; interim under ADR-106 (#4599 registry flag follow-up)
	"merge_queue_resumed":                     {}, // E87.7 / #4298 (ADR-093 D8): the restart resume's record for a live head-of-line entry, naming step, action (reclaim, apply_verdict, eject, record_unverified, redispatch_pass, settle_merged, settle_pr_merged, drop_pr_closed, redecide, hold, return_to_place), reason, head and admission epoch; appended BEFORE the action it records and fail-closed; only this run's own ids (server/merge_queue_resume_verifying.go) — INTERNAL, not an issue-comment surface
	"merge_queue_verified":                    {}, // E87.5 / #4296 (ADR-093 D3): a merge-intent queue entry's head read passed (pass, transfer, already_passed or not_required) (server/merge_candidate_queue.go) — INTERNAL, not an issue-comment surface
	"merge_queue_yield_cleared":               {}, // E89.28 / #4632 (ADR-112 R3): a yielded queue entry's re-probe found a qualifying approval and cleared its marker by compare-and-swap; the entry rejoins the line FIFO at its enqueued_at (server/merge_queue_yield_reprobe.go) — INTERNAL, not an issue-comment surface
	"merge_queue_yield_posted":                {}, // E89.28 / #4632 (ADR-112 R5): a yield older than one pump tick, posted ONCE per (entry_id, yielded_at) episode to the run's issue-thread activity timeline with its reason and next step (server/merge_queue_yield_reprobe.go) — operator-visible
	"merge_queue_yielded":                     {}, // E89.28 / #4632 (ADR-112 R3): a merge-queue entry YIELDED its place (merge-on-pass wait expiry or immediate veto/provider_unsupported, the R3 row-4 forge_review_required, an intent-bearing admission veto, or merge_run's queue arm), naming yield_reason, next_step, site and precedence row; a changed reason on re-probe is a transition row (server/merge_queue_yield.go) — INTERNAL, not an issue-comment surface
	"merge_window_closed":                     {}, // E115.18 / #5753 (ADR-156 D6): an operator merge window closed (pr_merged with merge_commit_sha, pr_closed, released with the releasing operator, open_bound_expired), global chain, RunID nil (server/merge_window.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound and watch-seat audit reads by the interim withholdScopeOverlapFromRunBound deny-list entry (X8d); a revert KEEPS the registration and the entry
	"merge_window_in_effect":                  {}, // E115.18 / #5753 (ADR-156 D4): an operator merge window took effect (no D4 blocker stood), naming opened_by and the pull request, global chain, actor system (server/merge_window.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound and watch-seat audit reads by the same interim deny-list entry; a revert KEEPS both
	"merge_window_opened":                     {}, // E115.18 / #5753 (ADR-156 D1/D2): an operator opened a merge window for one run-less pull request on a base, appended inside the open transaction, global chain, actor the operator (server/merge_window.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound and watch-seat audit reads by the same interim deny-list entry; a revert KEEPS both
	"merge_window_wait_overdue":               {}, // E115.18 / #5753 (ADR-156 D6): a waiting merge window passed its wait bound, recorded ONCE; the window keeps waiting, global chain, actor system (server/merge_window.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound and watch-seat audit reads by the same interim deny-list entry; a revert KEEPS both
	"merge_candidate_verified":                {}, // E83.33 / #4018 (ADR-090): the result of a runner verify-only merge-candidate pass, bound to EXACTLY one head SHA; CONSUMES its trigger (server/merge_candidate_verify.go) — INTERNAL, not an issue-comment surface
	"model_resolved":                          {},
	"operator_commit_vouched":                 {},
	"operator_scope_path_undelivered":         {},
	"ops_monitor_alert":                       {}, // E85.11 / #4330: a host-health hysteresis crossing (memory pressure, workload containers); ONE global-chain row per tick with an undeduplicated crossing, the ADR-097 D3 trigger record the first officer's standing watch consumes, also its own restart-surviving dedup record (opsmonitor) — INTERNAL, not an issue-comment surface
	"ops_probe_failed":                        {}, // E85.1 / #4142: the opt-in ops monitor saw a failing host/process condition; one global-chain row per (condition, subject) per quiet window, also its restart-surviving dedup record (opsmonitor) — INTERNAL, not in issuecomment activityCategories
	"parent_awaiting_child_scope_decision":    {},
	"parent_awaiting_redrive":                 {},
	"permission_drift_detected":               {}, // E80.4 / #3761: the deterministic permission-drift check raised server_check concerns for widened permission surfaces (server/permission_drift.go) — INTERNAL, surfaces/paths/keys/values only
	"permission_drift_raise_failed":           {}, // E80.4 / #3761: InsertRaised failed twice after permission_drift_detected landed, so the detected entry is the only record — INTERNAL
	"permission_narrowing_noticed":            {}, // E80.4 / #3761: the permission-drift check saw narrowings (never a concern) — INTERNAL
	"plan_acceptance_precheck":                {},
	"plan_add_scope_files_fans_into_slices":   {},
	"plan_budget_calibration_crossing":        {},
	"plan_budget_override_acknowledged":       {},
	"plan_coerced":                            {},
	"plan_comment_only_override_acknowledged": {},
	"plan_comment_only_override_refused":      {},
	"plan_decomposed":                         {},
	"plan_defect":                             {},
	"plan_generated":                          {},
	"plan_generated_surface_retry":            {},
	"plan_missing_for_implement":              {},
	"plan_missing_required_tests":             {},
	"plan_periodic_budget_tier_acknowledged":  {},
	"plan_reaction_observed":                  {},
	"plan_reused_from":                        {},
	"plan_review_backstop_elapsed":            {},
	"plan_review_failed":                      {},
	"plan_review_skipped":                     {},
	"plan_review_started":                     {},
	"plan_reviewed":                           {},
	"plan_revised":                            {},
	"plan_schema_retry":                       {},
	"plan_scope_cap_override_acknowledged":    {},
	"plan_scope_cap_override_refused":         {},
	"plan_scope_overlap":                      {},
	"plan_scope_precheck":                     {},
	"plan_scope_regression":                   {},
	"plan_scope_retry":                        {},
	"plan_surface_sweep":                      {},
	"plan_test_sweep":                         {},
	"plan_warnings":                           {},
	"plan_violates_budget":                    {},
	"plan_violates_periodic_budget":           {},
	"plan_violates_scope_cap":                 {},
	// #5392 added plan_decomposition_with_split_proposal, the refusal of a plan
	// carrying BOTH a decomposition and a split_proposal (the two are mutually
	// exclusive): at plan UPLOAD, where handleShipPlan refuses it before storing
	// it (server/plan.go, channel plan_upload, which also carries
	// retry_scheduled, the actual outcome of the shared #646 schema-retry
	// budget), or at plan approval for a plan stored before the rule (channel
	// api or issue_comment). Actor system, INTERNAL: no Notifier method and no
	// activityCategories entry. Payload {stage_id, sub_plan_count,
	// split_phase_count, channel}, channel a closed set {plan_upload, api,
	// issue_comment}. It is run-bound READABLE under ADR-106: the payload names
	// only this run's own stage id, two counts, a closed-set channel token and
	// a bool, with no cross-run identifier. This comment is an INTERIM
	// registration under ADR-106's existing audit-category mechanism, not
	// ADR-106 registry option B; it takes the mandatory run-bound flag when
	// #4599 / E89 #4537 lands.
	"plan_decomposition_with_split_proposal": {},
	// plan_upload_refused marks a plan upload that was refused because it names an
	// earlier attempt of the stage, or names none after the first attempt
	// (server/plan_execution.go). Actor system, INTERNAL: no Notifier method and no
	// activityCategories entry. Payload {stage_id, reason, sent_attempt,
	// current_attempt, content_hash, size_bytes}, reason a closed set
	// {stage_attempt_superseded, stage_attempt_required}; never the upload's text.
	// Run-bound READABLE: it names only this run's own stage. INTERIM under
	// ADR-106 like its neighbour above.
	"plan_upload_refused": {},
	// trace_upload_refused is the same for a trace upload (server/trace.go). Payload
	// as above plus variant {raw, redacted}. What the refused runner spent is still
	// recorded as cost_recorded.
	"trace_upload_refused": {},
	// #5392 (HH6) added plan_advisory_sweep_skipped, the note a plan-gate
	// advisory sweep (scope_precheck, surface_sweep, test_sweep or
	// scope_regression) appends when it skipped because plan.Parse failed. The
	// sweep stays fail-open and writes NO row of its own category, so an absent
	// plan_scope_precheck / plan_surface_sweep / plan_test_sweep /
	// plan_scope_regression row still means "never checked". Actor system,
	// INTERNAL: no Notifier method and no activityCategories entry. Payload
	// {sweep, skipped: "parse_error", error}, sweep a closed set of those four
	// tokens and error this run's own plan.Parse error (truncated). It is
	// run-bound READABLE under ADR-106: the payload names only this run's own
	// closed-set sweep token and its own parse error, with no cross-run
	// identifier. This comment is an INTERIM registration under ADR-106's
	// existing audit-category mechanism, not ADR-106 registry option B; it takes
	// the mandatory run-bound flag when #4599 / E89 #4537 lands.
	"plan_advisory_sweep_skipped":             {},
	"policy_evaluated":                        {},
	"post_merge_observed":                     {},
	"pr_approved_on_github":                   {},
	"pr_closed_without_merge":                 {},
	"pr_merged":                               {},
	"pr_review_posted":                        {},
	"pr_review_submitted":                     {},
	"pr_status_comment_posted":                {},
	"precedent_divergence":                    {}, // E75.5 / #3733: decision went against clear precedent (server/gate_divergence.go)
	"precedent_divergence_answered":           {}, // E75.5 / #3733: the captain's one_off / doctrine_change answer
	"precedent_surfaced":                      {}, // E75.4 / #3732: precedent shown at an open human gate (server/gate_precedent.go)
	"product_report_filed":                    {},
	"pull_request_closed_after_review_reject": {},
	"pull_request_failed":                     {},
	"push_notification_failed":                {}, // run-anchored rows chain on their run (unchanged); the RUN-LESS variant (a repository-anchored escalation page, #5769) chains on the account global chain and is withheld from run-bound (mcp:run:) readers and callers lacking read:audit, and an untenanted row from tenanted readers, on GET /v0/audit, interim under ADR-106 / #4599
	"push_notification_sent":                  {}, // as push_notification_failed: a run-less claim row (#5769) chains globally and is withheld from the same readers; run-anchored claim rows are unchanged
	"push_resume_checkpoint":                  {},
	"pull_request_opened":                     {},
	"refinement_draft_approved":               {},
	"refinement_draft_edited":                 {},
	"refinement_draft_rejected":               {},
	"refinement_filing_completed":             {},
	"release_cut":                             {},
	"release_publish_partial":                 {}, // #4521: a GitHub Release publish failed at a GitHub write (server/release_publish.go). Payload: tag, step, asset_deleted, asset_replaced, artifact_id, release_url, content_hash. INTERNAL, not an issue-comment surface
	"release_published":                       {},
	"repository_all_stop_engaged":             {}, // E116.1 / #5710 (ADR-151 D5; #6185): a human OR a watch seat engaged a repository all stop (allstop.Store.Apply) — run-less GLOBAL-chain row in the engager's partition, keyed by payload.repo; a watch row also carries seat_id, seat_generation and notice_runs (other runs' ids); not decision-bearing and NOT issue-thread activity — INTERNAL, not an issue-comment surface. Carries free-text operator prose (reason), so it is WITHHELD from run-bound readers and watch seats (server/reads.go withholdScopeOverlapFromRunBound), anonymous callers (withholdAllStopFromAnonymous) and callers lacking read:audit (withholdRestrictedAuditWithoutScope), and every UNTENANTED row, whoever the actor, is also WITHHELD from tenanted readers (withholdUntenantedAllStopFromTenanted; #4599 must carry this tenant-partition rule into the registry flag); interim under ADR-106 (#4599 registry flag follow-up; E89 #4537)
	"repository_all_stop_watch_page":          {}, // #6186 (ADR-151 D5): run-less watch all-stop page history — INTERNAL, outside issue-comment activity. WITHHELD from run-bound readers, watch seats, anonymous callers and callers lacking read:audit regardless of anchor. NULL-account rows withheld from tenanted readers. Keep on rollback, interim under ADR-106 (#4599 registry flag follow-up)
	"repository_all_stop_released":            {}, // E116.1 / #5710 (ADR-151 D5; #6185): a human OR a watch seat released a stop (allstop.Store.Apply), written into the STOP's partition with release_basis, identity_verified, cross_partition, stop_reason (copied from the stop, so a human release of a watch stop carries the watch's reason), acknowledgment and notice_to; a watch row also carries seat_id, seat_generation, notice_runs and stop_expires_at — run-less GLOBAL-chain row; not decision-bearing and NOT issue-thread activity — INTERNAL, not an issue-comment surface; WITHHELD from run-bound readers, watch seats, anonymous callers and callers lacking read:audit (same deny-list entries), and every UNTENANTED row, whoever the actor, is also WITHHELD from tenanted readers (withholdUntenantedAllStopFromTenanted; #4599 must carry this tenant-partition rule into the registry flag); interim under ADR-106 (#4599 registry flag follow-up; E89 #4537)
	"review_obligation_checkpoint":            {}, // ADR-140 (#5047) D9: a known-required held-commit report, stored apart from its checkpoint-less pull_request_failed sibling so a reverted backend re-runs the agent (server/review_recovery.go) — INTERNAL resolver hint, not an issue-comment surface; intended run-bound READABLE with a same-run-only payload, and takes the mandatory flag when #4599 lands. This comment and its allow-list test (TestRecoveryCategories_RegisteredAndRunBoundReadable) are INTERIM, not ADR-106 registry option B
	"review_head_mismatch":                    {}, // #3655: reviewed tree != pushed tree on a success ship (server/pullrequest.go)
	"review_round_redispatched":               {}, // #4077: boot re-dispatch of a restart-orphaned advisory review round (server/review_redispatch.go)
	"review_round_rerun_requested":            {}, // #4219: operator re-run of a verdict-less implement-review round (server/review_rerun.go)
	"reviewer_capability_unavailable":         {},
	"run_admitted_applies_to_override":        {},
	"run_admitted_budget_override":            {},
	"run_budget_override_bound":               {}, // #5473 (ADR-030 A1): an override grant bound to the run it admitted (server/dispatch_budget.go) — INTERNAL, OPERATOR-ONLY (withheld from run-bound reads in server/reads.go; interim ADR-106)
	"run_auto_advanced":                       {},
	"run_auto_driven":                         {},
	"run_branches_swept":                      {},
	"run_budget_exceeded":                     {},
	"run_completed":                           {},
	"run_dispatch_hold_clear_refused":         {}, // #5714 (ADR-151 D2(a)): one refused clear, renew or supersede of a watch-protected hold episode per (set_sequence, actor, code) (server/run_dispatch_hold_watch.go) — INTERNAL, same-run sequences and a closed code only, run-bound-readable (interim ADR-106)
	"run_dispatch_hold_cleared":               {}, // E110.50 / #5486: the operator (or system:dispatch-hold on an until_merged, expired or superseded release, #4762 / #5714) ended the run's dispatch-hold episode named by clears_set_sequence; #5714 adds release, cleared_setter_kind, superseded_by_set_sequence and authority (server/run_dispatch_hold.go) — INTERNAL, no target ids, run-bound-readable (interim ADR-106)
	"run_dispatch_hold_delay_escalated":       {}, // #5714 (ADR-151 D2(a)): the claim / outcome rows of one bounded-delay escalation per (delay_key, multiple), on the key's anchor run (server/run_dispatch_hold_watch.go) — INTERNAL, WITHHELD from run-bound readers (names other runs; interim ADR-106)
	"run_dispatch_hold_notice":                {}, // #5714 (ADR-151 D2(a)): the claim / outcome rows of one mandatory hold notice per (act_sequence, recipient) (server/run_dispatch_hold_watch.go) — INTERNAL, WITHHELD from run-bound readers (interim ADR-106)
	"run_dispatch_hold_renewed":               {}, // #5714 (ADR-151 D2(a)): replaced an active hold episode's expiry with a fresh reason (server/run_dispatch_hold_watch.go) — INTERNAL, WITHHELD from run-bound readers (carries expires_at; interim ADR-106)
	"run_dispatch_hold_set":                   {}, // E110.50 / #5486: the operator (or, since #5714, a watch seat) held new host dispatches of the run and its descendants, optionally until named runs or PRs merge (#4762) or until an expiry; #5714 adds setter, expires_at, evidence_paths and supersedes_watch_set_sequence (server/run_dispatch_hold.go) — INTERNAL, WITHHELD from run-bound readers as a whole category (interim ADR-106)
	"run_dispatched":                          {},
	"run_merge_ci_observed":                   {}, // E82.2 / #3779: merge-commit CI conclusion fixed at maturity
	"run_merge_reverted":                      {}, // E82.2 / #3779: a forge-confirmed revert of the run's merge
	"run_rejected_applies_to":                 {},
	"run_rejected_budget":                     {},
	"run_rejected_misconfigured":              {},
	"run_rejected_missing_charter":            {},
	"run_revived":                             {},
	"run_revived_on_reopen":                   {}, // E83.49 / #4082: a quick PR reopen revived a PR-close-cancelled run to its review gate (server/pullrequest_reopen.go) — operator-visible
	"run_revive_on_reopen_refused":            {}, // E83.49 / #4082: a PR reopen of a PR-close-cancelled run was refused, naming the guard (server/pullrequest_reopen.go) — INTERNAL
	"runner_kind_mismatch":                    {},
	"runner_kind_resolved":                    {},
	"runtime_observed":                        {},
	"scheduled_run_refused":                   {}, // E79.1 / #3725: a due schedule window refused at admission (scheduler.Ticker, global chain)
	"scheduled_run_skipped":                   {}, // E79.1 / #3725: a due schedule window replayed an existing run (already_started)
	"scheduled_run_started":                   {}, // E79.1 / #3725: a due schedule window started a new run
	"scope_amendment_decided":                 {},
	"scope_amendment_lapsed":                  {},
	"scope_amendment_refused":                 {}, // #4679, #4798: the slice-ownership guard refused a decomposition child's scope amendment (request time: no row; decide time: row stays pending; resume and scope_completeness_amend phases: no row, nothing re-opened) (server/slice_ownership.go) — INTERNAL, not an issue-comment surface; WITHHELD from run-bound audit reads by an interim deny-list entry that MUST migrate to ADR-106's per-category registry flag (owned by E89 #4537)
	"scope_amendment_requested":               {},
	"scope_completeness_amended":              {},
	"scope_completeness_exempted":             {},
	"scope_completeness_failed":               {},
	"scope_completeness_parked":               {},
	"scope_files_exempted":                    {},
	"slice_head_missing":                      {},
	"slice_integration_conflict":              {},
	"slice_integration_failed":                {},
	"slices_integrated":                       {},
	"supplemental_review_started":             {}, // ADR-140 (#5047) D9: a gating supplemental pass's atomic start, written before any reviewer runs (server/review_recovery.go) — INTERNAL resolver hint, not an issue-comment surface; intended run-bound READABLE with a same-run-only payload, and takes the mandatory flag when #4599 lands. This comment and its allow-list test (TestRecoveryCategories_RegisteredAndRunBoundReadable) are INTERIM, not ADR-106 registry option B
	"split_children_filed":                    {},
	"split_filing_refused":                    {},
	"split_filing_resume_requested":           {}, // #3925 (E50.25): an ADMITTED operator resume of a split-proposal child filing (POST /v0/runs/{run_id}/split-filing/resume, server/split_filing_resume.go), written before any launch; actor = the caller — INTERNAL, not an issue-comment surface (no Notifier method, no activityCategories entry); run-bound READABLE, the payload carries only this run's stage id, the plan artifact id, the outcome, counts and the actor subject (interim ADR-106)
	"split_parent_closed":                     {},
	"spend_alert":                             {},
	"specialist_job_completed":                {}, // E85.9 / #4300 (ADR-097 D2): a runner-executed specialist job's typed result (or a draft's render), requester from the job row; E85.15 / #4363: provenance bearer|runner_attested, blocking_eligible (true only for runner_attested), attested_by (the minting attester's subject, omitted unless runner_attested) (specialistjob/store.go) — INTERNAL, not an issue-comment surface
	"specialist_job_requested":                {}, // E85.9 / #4300 (ADR-097 D2): a seat filed a specialist job; inputs recorded verbatim (semantic JSON), requester server-derived (specialistjob/store.go) — INTERNAL, not an issue-comment surface
	"specialist_job_taken_over":               {}, // E85.9 / #4300 (ADR-097 D6, approval condition C1): a running job whose heartbeat went stale past JobHeartbeatTTL was re-admitted under a NEW execution nonce (specialistjob/store.go) — INTERNAL, not an issue-comment surface
	"stage_amendment_park_resumed":            {}, // #5412: deciding the last pending scope amendment of an amendment-pending park resumed the implement stage in place to pending (server/amendment_park.go) — INTERNAL, not an issue-comment surface; run-bound-readable, the payload carries only this run's stage and amendment ids (ADR-106 interim intent)
	"stage_amendment_parked":                  {}, // #5412: an implement stage whose agent phase ended with a scope amendment still pending parked in awaiting_scope_decision instead of failing (server/amendment_park.go) — INTERNAL, not an issue-comment surface; run-bound-readable, the payload carries only this run's stage and amendment ids (ADR-106 interim intent)
	"stage_budget_exceeded":                   {},
	"stage_concurrency_admitted":              {},
	"stage_concurrency_promoted":              {}, // #4191 (ADR-094 A1 item 4): a waiter of a stage concurrency group was promoted ahead of the fresh waiters, appended INSIDE the promotion transaction (server/stage_concurrency_promote.go) — INTERNAL, not an issue-comment surface; since #6019 (ADR-151 D2(c)) a watch seat may write it, its payload then naming other runs (passed, notice_runs), so the WHOLE category is WITHHELD from run-bound readers by server/reads.go's withholdDispatchHoldDetailFromRunBound and from callers lacking read:audit by withholdRestrictedAuditWithoutScope, human and system rows included; interim under ADR-106 (#4599 registry flag follow-up)
	"stage_concurrency_queued":                {},
	"stage_conflict_resolution_failed":        {},
	"stage_conflict_resolution_triggered":     {},
	"stage_merge_candidate_verify_triggered":  {}, // E83.33 / #4018 (ADR-090): the durable trigger that re-opens the implement stage for a verify-only merge-candidate pass; never reads or spends the fix-up budget (server/merge_candidate_verify.go) — INTERNAL, not an issue-comment surface
	"stage_failed_awaiting_operator":          {}, // #5497: stall-watch page for a failed stage with no operator or driver act past the threshold (server/stall_watch.go) — pings-only page-class marker
	"stage_fixup_recovered":                   {},
	"stage_fixup_superseded":                  {}, // E86.54 / #4391: the operator's in-place supersession of a queued, never-dispatched ADR-090 D6 fix-up by a verify-only re-run; inert unless a conversion trigger names its fix-up trigger (server/merge_candidate_rerun.go) — INTERNAL, not an issue-comment surface
	"stage_fixup_triggered":                   {},
	"stage_override_retried":                  {},
	"stage_permissions_declared":              {},
	"stage_retried":                           {},
	"stage_superseded_by_merge":               {},
	"stale_run_swept":                         {}, // #4185: `fishhawkd sweep-stale-runs --apply` transitioned this stale non-terminal top-level run (stalesweep) — INTERNAL, not in issuecomment activityCategories
	"status_comment_posted":                   {},
	"trace_uploaded":                          {},
	"unpriced_model_alert":                    {},
	"upkeep_apply_completed":                  {}, // #3924: the upkeep apply's one summary row (filed/skipped/failed counts, or a named degrade)
	"upkeep_apply_window_closed":              {}, // #3923: upkeep capture-window watermark (writer: #3924 apply, via audit.UpkeepWindowAppender)
	"upkeep_disposition_recorded":             {}, // #3921: the captain disposed an upkeep finding (writer: #3923)
	"upkeep_finding_filed":                    {}, // #3921: the upkeep apply filed a finding's issue (writer: #3924)
	"upkeep_finding_skipped":                  {}, // #3921: the upkeep apply skipped a finding (writer: #3924)
	"upkeep_inflight_pass_completed":          {}, // #3763: the in-flight advisory pass's one summary row on the scan run (sent/already_sent/skips, or a named degrade)
	"upkeep_report_recorded":                  {}, // #3921: one per ingested upkeep_report artifact
	"verified_tree_discarded":                 {},
	"verify_flake_absorbed":                   {}, // #4229: the runner absorbed an outside-only verify flake at the verify-fix loop's terminal failure (one scoped re-run passed), recorded at raw trace upload (server/verify_flake_absorbed.go) — INTERNAL, not an issue-comment activity line
	"verify_resume_checkpoint":                {}, // E83.80 / #4190: a reverify-kind held-commit checkpoint (server/pullrequest.go); INTERNAL, not an issue-comment activity line
	"work_item_filed":                         {},
	"work_item_transitioned":                  {},

	// Kept as its own alignment section (the keys outrun the block's column):
	// E83.52 / #4085, the PARTIAL delivery pair, both issue-comment ACTIVITY
	// categories. closing_reference_neutralized: the ship-time guard rewrote a
	// closing reference to the issue as Refs #N (server/partial_delivery_pr.go).
	// remaining_scope_posted: the merge-time remaining-scope comment landed on
	// the issue, and is its dedup key (server/partial_delivery_merge.go).
	"partial_delivery_closing_reference_neutralized": {},
	"partial_delivery_remaining_scope_posted":        {},

	// #5381: the ship-time issue-reference guard
	// (server/partial_delivery_pr.go reconcileShipIssueReference), system actor,
	// on the shipped implement stage. Both are INTERNAL: not issue-comment
	// activity lines (no notifyOperatorVisible, not in activityCategories).
	// appended {issue_number, pr_number, reference: closes|refs}: the guard
	// appended the reference to the live PR body after the edit succeeded.
	// skipped {issue_number, pr_number, reason[, cause]}, reason one of
	// plan_unreadable, pr_not_run_branch, unclosed_fence, append_not_allowed.
	// Both are intended to be readable by the run's own run-bound subject under
	// ADR-106: each payload names only this run's issue and the PR number this
	// run's own ship reported, never a foreign head ref. They take the ADR-106
	// per-category registry flag when E89 #4537 lands.
	"issue_reference_appended": {},
	"issue_reference_skipped":  {},

	// E87.2 / #4293 (ADR-096 D1/D2/D5, ADR-098 D3): merge-candidate verdict
	// transfer across a clean base advance (server/merge_candidate_transfer.go).
	// transferred / transfer_refused / false_transfer are issue-comment activity
	// surfaces; false_transfer is ADVISORY and never blocks a gate; shadow is
	// INTERNAL, not an issue-comment surface.
	"merge_candidate_verdict_false_transfer":   {},
	"merge_candidate_verdict_transfer_refused": {},
	"merge_candidate_verdict_transfer_shadow":  {},
	"merge_candidate_verdict_transferred":      {},

	// #4762: an until_merged target of the active hold episode can no longer
	// merge, one per (set_sequence, target)
	// (server/run_dispatch_hold_until_merged.go) — INTERNAL page-class marker,
	// system actor, WITHHELD from run-bound readers (interim ADR-106).
	"run_dispatch_hold_until_merged_unsatisfiable": {},
}

// knownCategoryList is the sorted slice form of KnownCategories, computed
// once at package init so KnownCategoryList / SuggestCategories return a
// stable, deterministic order without re-sorting per call.
var knownCategoryList = func() []string {
	out := make([]string, 0, len(KnownCategories))
	for c := range KnownCategories {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}()

// IsKnownCategory reports whether category is a canonical audit-log
// category in the curated registry.
func IsKnownCategory(category string) bool {
	_, ok := KnownCategories[category]
	return ok
}

// KnownCategoryList returns the registry as a sorted slice (a fresh copy so
// callers cannot mutate the shared backing array).
func KnownCategoryList() []string {
	out := make([]string, len(knownCategoryList))
	copy(out, knownCategoryList)
	return out
}

// SuggestCategories returns up to max known categories nearest to input by
// Levenshtein edit distance, closest first, ties broken lexicographically
// (deterministic). It is the "did you mean" suggester the fail-loud
// validation surfaces: SuggestCategories("scope_amendment_pending", 4)
// names "scope_amendment_requested" among its siblings (both callers ask
// for four since #4679 added scope_amendment_refused). max <= 0 or an empty registry
// returns nil.
func SuggestCategories(input string, max int) []string {
	if max <= 0 {
		return nil
	}
	type scored struct {
		category string
		dist     int
	}
	ranked := make([]scored, 0, len(knownCategoryList))
	for _, c := range knownCategoryList {
		ranked = append(ranked, scored{category: c, dist: levenshtein(input, c)})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].dist != ranked[j].dist {
			return ranked[i].dist < ranked[j].dist
		}
		return ranked[i].category < ranked[j].category
	})
	if max > len(ranked) {
		max = len(ranked)
	}
	out := make([]string, 0, max)
	for i := 0; i < max; i++ {
		out = append(out, ranked[i].category)
	}
	return out
}

// levenshtein computes the edit distance between a and b with the standard
// two-row dynamic-programming table. Self-contained (no external
// dependency) — the registry is small, so the O(len(a)*len(b)) cost per
// candidate is negligible.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min3(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func min3(a, b, c int) int {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}
