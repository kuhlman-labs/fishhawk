---
id: ADR-102
title: "Verify-command exit-code contract: 0 pass, 75 temp-fail, 73 lock-refused, other = change failed, as the primary verify classifier in place of tool-text scraping"
status: accepted
date: 2026-10-31
issue: https://github.com/kuhlman-labs/fishhawk/issues/4514
supersedes: []
superseded_by: []
applies_to: []
---

# ADR-102: Verify-command exit-code contract: 0 pass, 75 temp-fail, 73 lock-refused, other = change failed, as the primary verify classifier in place of tool-text scraping

## Context

#4022's plan (run b1070b0c, approved 2026-10-16) declared `new_architectural_decision`: a fixed, documented exit-code contract between Fishhawk and every project's verify command (0 pass / 75 EX_TEMPFAIL = infrastructure, bounded in-place re-run then category C / 73 EX_CANTCREAT = verify lock refused, bounded re-run then category C / any other non-zero = the change failed) replaces tool-text scraping as the primary verify classifier. Fix-up routed instructions also gain a router-set `target` (code | pr_body | docs) that alone decides satisfiability. The change extends the ADR-063 / #3448 out-of-band gate-disposition channel, and changes which failures ADR-023 category C absorbs.

## Options

1. Record the contract as an ADR (this item).
2. Leave it documented only in docs/spec/workflow-v2.md § "Verify exit-code contract" and scripts/README.md.

## Recommendation

Option 1: it is a project-facing protocol that other repositories' verify commands will implement.

## Decision

Accepted: Option 1. Ratified by the Captain on 2026-10-31. The verify exit-code contract is recorded as an ADR: 0 = pass; 75 (EX_TEMPFAIL) = infrastructure, bounded in-place re-run, then category C; 73 (EX_CANTCREAT) = verify lock refused, bounded re-run, then category C; any other non-zero = the change failed. It is the primary verify classifier, and the router-set fix-up `target` (code | pr_body | docs) alone decides satisfiability. The contract shipped with #4022 and is specified in docs/spec/workflow-v2.md § "Verify exit-code contract".

## Consequences

Projects whose verify command cannot set exit codes fall back to text signatures until project-declared signatures land (#4022 Proposal 2 follow-up).

## Amendment A1: container launch failures are not a verdict (Captain decision 2026-11-19 on #5408; text ratified at merge)

Ratification: Captain, 2026-11-19 (#5408); final text confirmed by the Captain at merge.

**Context.** This is the #5226 gap 1 residual. On the container gate path, docker and podman return the contained command's exit status for every code except their own 125 (the runtime itself failed), 126 (the command could not be invoked) and 127 (the command could not be found). Those three codes collide with "any other non-zero = the change failed": a break before the command started reached the server as `verify_failed` and routed a merge-candidate fix-up.

**Decision.**

- **A1.1.** The container-path committed-tree verify runs behind a runner-owned launch-marker wrapper. The wrapper prints a fresh per-exec runner nonce on its own line, then execs the verify command.
- **A1.2.** Exit 125, 126 or 127 with no marker line is not a verdict: the command never started. It ends category C at the implement gates (the verify-fix loop, the single-shot gate, the strict re-verify before push and reverify-resume), reports `not_executed` / `verify_gate_launch_failed` at the merge-candidate verify, and is never handed to the fix agent.
- **A1.3.** The same codes after the marker are the command's own status and stay "the change failed".
- **A1.4.** Host paths and unmarked container execs are unchanged.
- **A1.5.** Trust posture. The command cannot retract an already-printed marker, so it cannot forge a launch failure; forging marker presence only yields today's `verify_failed`. A tree-declared gate image controls its own `sh` and can suppress the marker, but that reaches only `not_executed` / category C, never a pass and never a fix-up: the same residual this record accepts for 75 and 73 and #4392 accepts for the work-tree preflight. A `not_executed` merge-candidate result is never merge-eligible: it binds no verdict to the head, so the merge gate still reads the head as unverified.

**Consequences.** docs/spec/workflow-v2.md § "Verify exit-code contract" gains the container launch-failure rule, and its collision residual now reads 125/126/127 through the marker, never by code alone. The #4391 manual escape remains for other environment breaks. This in-body amendment changes no front-matter field and adds no edge, so `index.json` and the README table are unchanged.

## Amendment A2: a runtime-attested OOM kill in a memory-bounded gate container is not a verdict

Ratification: Captain, 2026-11-30 (#5807), ratifying the text exactly as converged in the operator's ADR review (docs/adr/README.md § "Drafting and review"; round 3: Fable claude-fable-5-2 APPROVE_WITH_NITS, its one optional low not applied, and Astra gpt-6-astra APPROVE, at repo commit dd990ffa6). Recorded by the operator.

**Context.** #5663, merged as #5805, added the operator-configured `FISHHAWK_GATE_MEMORY` bound on the gate container and its Postgres service. On 2026-11-30, #5807 reported `compile: signal: killed` during golangci-lint under a 5g bound.
- The merge-candidate pass for #5814 (run 38a52114) recorded `verify_failed` and routed a D6 fix-up.
- Implement run e7acc92c exhausted two verify iterations and failed category A.

The reports attribute these failures to memory sizing. The quoted evidence carries no runtime attestation, though, so it establishes neither an OOM kill nor a correct tree. Under "any other non-zero = the change failed", a sizing kill and a tree defect are indistinguishable. This amendment makes the runtime's own record of an OOM kill a no-verdict outcome: it asserts neither that the tree is correct nor that it is defective.

**Decision.**

- **A2.1.** On a memory-bounded container gate, the runner reads the container runtime's own record of an OOM kill (docker/podman `State.OOMKilled`) for the gate container. It does this after a launched (marker-present, A1.1), non-timed-out verify exec with a non-zero exit, and out of band of the command's output. A bounded gate container is therefore retained until that read, then removed by the runner. If the runtime attests an OOM kill, the exit is not a verdict.
- **A2.2.** An attested OOM kill ends category C at the implement gates (the verify-fix loop, the single-shot gate, the strict re-verify before push and reverify-resume), except as A2.6 states. It reports `not_executed` / `verify_gate_oom_killed` at the merge-candidate verify, and is never handed to the fix agent. It takes precedence over the exit code, 75 and 73 included. There is no in-place re-run, because a re-run under the same bound repeats the kill. An affirmative runtime OOM attestation for the Postgres service provisioned for that execution has the same effect, subject to A2.1's execution conditions.
- **A2.3.** Only the runtime's affirmative attestation establishes this outcome; neither `signal: killed` text nor exit 137 alone does. Without affirmative attestation, including when the read fails or cannot be parsed, the existing classifier remains authoritative: 75 and 73 keep their reserved no-verdict handling, and A1 and the existing infrastructure fallbacks are unchanged. The read never creates a pass, and exit 0 is not inspected.
- **A2.4.** Unbounded runners and host paths are unchanged: an unbounded runner keeps the same argv and runs no read. This amendment decides the committed-tree verify only. It does not decide how other container execs (A1.4's unmarked execs) read an OOM kill, except that such a read never creates a pass.
- **A2.5.** Trust posture and detection residual.
  - A runtime may attest an OOM that affected a child process. So a tree can deliberately exhaust memory, including through its `CREATEDB` role against the Postgres service, and turn a genuine red into no verdict when that event is reported.
  - That reaches only `not_executed` / category C, never a pass and never a fix-up: the same residual A1.5 accepts for a suppressed marker, and that this record accepts for 75 and 73. A `not_executed` merge-candidate result is never merge-eligible.
  - The cost: a recurring OOM, whether induced or a real sizing fault, holds the base's merge line until an operator acts, as a gate timeout already can.
  - Detection depends on runtime reporting and is not guaranteed across Docker, Podman, rootless configurations or cgroup versions. In particular, a Postgres child OOM may go unreported while its container survives. False, missing or unreadable state does not establish the absence of an OOM; it leaves the existing classification unchanged. Unsupported memory bounds keep the existing provisioning or launch-failure handling. This amendment accepts these detection gaps.
- **A2.6.** An OOM-killed re-run of the #4229 scoped flake absorb does not erase the earlier executed red. That earlier full verify was a real verdict, so the stage keeps its category, as it does for a timed-out absorb re-run.

**Consequences.**
- docs/spec/workflow-v2.md § "Verify exit-code contract" gains the OOM-kill rule beside A1's launch-failure rule.
- The runner/internal/gateiso/README.md statements that an OOM kill under the bound is a red tree (the § "Resource bounds" residual and the § "Gate services" RAM-backed PGDATA residual) are narrowed to the cases A2.3 and A2.5 leave.
- This in-body amendment changes no front-matter field and adds no edge, so `index.json` and the README table are unchanged.

## Amendment A3: a runtime-attested OOM kill in an unmarked container exec is not a verdict

Ratification: Captain, 2026-12-03, ratifying this text in the operator's session. It records the Captain's 2026-12-02 decisions D8 = A and D9 = A on #5807 (PR #5900). No reviewer round ran on this text; the operator verified each mapping in A3.2 against the runner at main 09404299e. Recorded by the operator.

**Context.** A2.4 decided the OOM read only for the committed-tree verify. It left open how the other bounded container execs (A1.4's unmarked execs) read an OOM kill, except that such a read never creates a pass. #5807 (PR #5900, merged as 5a88b539) also reads the runtime's OOM record for four exec kinds:
- the diff-coverage measurement;
- the counterfactual job;
- the fan-in job;
- the crosscheck job.

None of these carries a launch marker. The Captain accepted this reading on 2026-12-02 (D9 = A), along with fan-in and crosscheck `fail` → `inconclusive` (D8 = A). This amendment records both.

**Decision.**

- **A3.1.** On a memory-bounded (retained) container gate, after an unmarked exec (diff coverage, counterfactual, fan-in or crosscheck) that was not killed by the runner's deadline exits non-zero, the runner reads the runtime's `State.OOMKilled` for that exec's gate container and, when one is attached, its Postgres service container. The read is out of band of the exec's output. These execs carry no launch marker, so A2.1's marker-present condition does not apply to them.
- **A3.2.** An affirmative attestation is evaluated before any of the exec's output is read, and turns the result into that kind's no-verdict outcome:
  - diff coverage → outcome `not_measured`, reason led by `verify gate OOM-killed`;
  - counterfactual → observation `error` with reason `test_command_failed`, both for the test run and for the control-built `go list`; never RED, `build_failed` or `control_not_built`;
  - fan-in → the package is `error` / `gate_oom_killed`, so the job verdict is `inconclusive`;
  - crosscheck → the `go_test` probe is `error` / `gate_oom_killed`, so the crosscheck is `inconclusive` / `probe_error`.

  Fan-in and crosscheck read `inconclusive` even when the job's own output carries real FAIL lines. The attestation never produces a pass, a fix-up hand-off or a first-officer blocking finding.
- **A3.3.** A2.3 applies unchanged: only the runtime's affirmative attestation counts. A failed or unparseable read, `signal: killed` text, or exit 137 alone leaves the existing classification in force. Exit 0 is not inspected.
- **A3.4.** Trust posture: A2.5 applies, including its detection residual. An OOM the runtime does not attest keeps the existing classification; #5970 tracks the single inline read that can miss an asynchronously recorded attestation. In the other direction, a tree that prints real FAIL lines and then exhausts memory can downgrade a fan-in or crosscheck `fail` to `inconclusive`. This reaches no pass and no merge eligibility. Keeping the FAIL lines in the evidence and treating a `gate_oom_killed` inconclusive as needs-rerun is follow-up #5906.
- **A3.5.** Unbounded runners and host paths are unchanged (A2.4).

**Consequences.**
- runner/internal/gateiso/README.md and docs/spec/workflow-v2.md § "Verify exit-code contract" name the four unmarked exec kinds and their no-verdict mapping.
- This in-body amendment changes no front-matter field and adds no edge, so `index.json` and the README table are unchanged.

### Intake signals (advisory)

Derived automatically when this item was filed. Everything below is a candidate for a human: nothing was closed, relabelled or transitioned.

**Possible duplicates**
- none found

**Derives from**
Declared as this item's sources; excluded from the duplicate candidates.
- #4022 (outside the scanned window)

**Parent epic suggestion**
- none

**Provisional score**
- 2.0, citing S4, U4
  - **S4** — Missing the structure the loop needs: absent Done-means, missing label namespace, unlinked parent epic, unrecorded `depends_on` edge, `boarded:false`. Objective and reversible — the `hygiene` action class.
    (no parent epic linked)
  - **U4** — Blocks nothing, and nothing blocks it. Schedule on value alone.
    (no depends_on edge declared)

Scanned 300 existing item(s); the scan window was truncated, so an older duplicate may be missed.

<!-- fishhawk-intake:v1 {"derives_from":[{"number":4022,"closed":false,"in_window":false}],"score":{"value":2,"citations":[{"rubric_id":"S4","quote":"Missing the structure the loop needs: absent Done-means, missing label namespace, unlinked parent epic, unrecorded `depends_on` edge, `boarded:false`. Objective and reversible — the `hygiene` action class.","note":"no parent epic linked"},{"rubric_id":"U4","quote":"Blocks nothing, and nothing blocks it. Schedule on value alone.","note":"no depends_on edge declared"}],"unscored":false},"degraded":false,"scanned_items":300,"window_truncated":true,"duration_ms":1618} -->
