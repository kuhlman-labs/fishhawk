---
id: ADR-173
title: "Bind recovered merge-candidate verification to its trigger"
status: accepted
date: 2026-12-17
issue: https://github.com/kuhlman-labs/fishhawk/issues/6412
supersedes: []
superseded_by: []
amends: ["ADR-090"]
applies_to: []
---

# ADR-173: Bind recovered merge-candidate verification to its trigger

## Context

In #6070 an interrupted verification left a trigger open even after the implement stage returned to its gate. ADR-090 D8 sends crashed runners through reap. That remedy ends when the stage is already settled. Reusing the same run, stage and commit then makes the old result indistinguishable from the replacement by those identifiers alone.

The decision concerns ordinary depth-one verification. The train candidate identity and queue rules of ADR-150 remain unchanged.

## Options

1. Wait for a different head. This preserves the existing protocol but leaves an otherwise current PR blocked indefinitely.
2. Select the latest trigger at report time. This handles a concurrent writer only after selection. A delayed delivery that first arrives after replacement can be attributed to the wrong attempt.
3. Bind each protected result to both its trigger audit sequence and its dispatch. Older runners need an upgrade before they can verify the recovered candidate.

## Recommendation

Adopt option 3 as a narrow amendment to ADR-090 D3 and D8.

1. **Prove abandonment.** After deployment each ordinary depth-one verification dispatch durably records the trigger sequence it serves. For unprotected attempts this is abandonment evidence only and does not bind reports. Rely on these records only for triggers admitted after all controllers able to dispatch ordinary verification continuously record it. Treat earlier triggers and any gap in coverage as historical. Require independent durable proof of the complete dispatch history in those cases. Only an explicit, authenticated operator rebase request that finds the branch up to date may retire an open depth-one trigger for the unchanged run, implement stage and head at a settled gate. Require durable evidence linking a later reaper failure or child settlement to the latest dispatch serving that exact trigger, and prove that no verification work remains live for the attempt. A later timestamp, a shared stage ID or a quiet runner alone cannot establish that link. If historical records cannot establish it, retain the trigger, block merge and direct the operator to investigate. Automated rebases never retire triggers. Preserve ADR-095 A1 for live fan-in passes.
2. **Decide once per trigger.** While the stage is unsettled, D8 reap still applies. For a protected attempt the reaper must identify the current trigger and dispatch and satisfy rule 4. Operator retirement is confined to settled stages. A verdict committed before retirement wins. The retiring request or a later authenticated operator rebase on the unchanged eligible unverified head may admit or reuse one replacement under D3 without further evidence for the retired trigger. Only those requests may admit the first replacement after retirement. Automated rebases cannot admit it. Retire each proven abandoned trigger at most once with an operator-attributed not-executed record. A replacement requires fresh evidence of its own abandonment before it too may be retired. Never use recovery to override failure, attest success or grant merge approval. A report arriving after retirement for the retired attempt has no effect on the stage, queue or verdict. Record the refusal without treating it as another verification result.
3. **Bind reports.** Protection governs ordinary depth-one attempts only. Train results retain ADR-150 identity and cannot settle or retire a protected depth-one trigger. Commit permanent protection of the run, stage and head tuple atomically with the first retirement. All subsequent admissions and settlements must observe it, including after restart, retries and returns to that head. Before execution bind each protected dispatch to a unique durable dispatch ID and the positive durable trigger sequence. At most one dispatch may serve a protected trigger at a time. Reuse by a new dispatch requires proof that the prior dispatch is no longer live and atomically supersedes it under rule 4. Later reports from superseded dispatches have no effect. A protected prompt fetch must identify its originating dispatch independently of the current trigger lookup. Refuse a fetch whose originating dispatch cannot be established. Render a prompt with both identifiers only for that still-current pair. Never resolve a delayed fetch to a replacement. Require both on every state-changing report, including success, failure, not executed, fallback and retried deliveries. Preserve the existing authentication, signing and authorization rules. A capability header only signals compatibility. A missing, stale or mismatched identity cannot settle a protected attempt. Exact duplicates of an already recorded result may return it without new effects.
4. **Preserve concurrent decisions.** Retirement must atomically establish that the abandonment evidence still applies and no work for the attempt is live. Retirement and activation of that work are mutually exclusive. At retirement, replacement admission, report settlement and each consequential queue write, atomically condition the transition on the expected current trigger, dispatch, verdict and, where queued, the entry, admission epoch and phase. Revalidate the head and stage. On conflict reread the committed state and apply ADR-090 D3 reuse, ADR-092 serialization and ADR-093 admission. Never discard a winning pass or a later merge claim. Uncertainty permits no replacement or ejection. A new attempt must satisfy normal eligibility and verification rules.
5. **Deploy safely.** Enable recovery only once every controller capable of admitting, dispatching, rendering prompts, accepting reports, settling or changing queue state for a protected candidate enforces these guarantees. Keep incompatible controllers out while any protected tuple can be acted upon, including after rollback. Ensure a capable runner is available before enabling recovery. Incompatible runners may continue serving unprotected attempts. If a runner lacks the capability, refuse its protected prompt with upgrade guidance. Refusal leaves the trigger open and unconsumed. A refused dispatch remains current until an authenticated controller or reaper write, bound to its trigger and dispatch under rule 4, durably ends it. Ending a dispatch that never received a prompt does not consume the trigger. A refused fetch alone cannot prove no prompt was delivered or no work is live. A capable runner can serve the same sequence under D3 reuse without retirement once no other runner is serving it. Only an authenticated write bound to the selected attempt may record it as not executed. Rendering a prompt is always read-only. Preserve the existing ordinary and train contracts outside this decision.

## Decision

Accepted by the Captain on 2026-12-17. Adopt option 3 as recommended.

## Consequences

Some historical incidents may lack evidence tying the settlement to the exact attempt. While the trigger remains open, recovery requires the evidence in rule 1. Operator assertion alone is insufficient. A valid verdict may still settle it normally. A genuine base advance permits normal verification. Ordinary D3 retriggers without a prior recovery of the tuple retain unbound reports. This decision accepts their existing delayed-report ambiguity. Changing that requires a separate decision. An incompatible runner can delay a protected candidate. After the first retirement rollback is limited to compatible controllers while any protected tuple remains actionable, even if new recovery is disabled. Verification commands, transfer policy, speculative train identity and human approval requirements remain unchanged.

Test an unbound success and failure from the original dispatch arriving after first retirement and replacement admission, including after restart. Test mixed rollout, the end of a refused dispatch, train isolation, operator-only replacement admission, first recovery with recorded dispatch evidence, a protected reap, a delayed result from a superseded dispatch on the same trigger, unrelated settlements on the same stage, activation racing retirement, a live fan-in pass, a delayed prompt fetch, restart immediately after retirement, repeated retirement with fresh evidence, delayed reports after a head returns, unsupported controllers and runners, reuse after prompt refusal, exact retries, a verdict winning before retirement and a phase change at the final queue write.

- **Record metadata.** amends: ["ADR-090"]; supersedes: []; applies_to: []
