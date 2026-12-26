---
id: ADR-166
title: "A behaviour choice is settled by one example; acceptance must show it rejects the wrong behaviour"
status: accepted
date: 2026-12-11
issue: https://github.com/kuhlman-labs/fishhawk/issues/6222
supersedes: []
superseded_by: []
amends: ["ADR-049", "ADR-159"]
applies_to: ["docs/spec/plan-standard-v1.*", "docs/spec/clarification-request-v1.*", "backend/internal/server/acceptance.go", "backend/internal/server/clarification_answer.go"]
---

# ADR-166: A behaviour choice is settled by one example; acceptance must show it rejects the wrong behaviour

## Context

An issue often leaves open a choice whose two plausible readings produce different observable results. Example: the first write succeeded and its response was lost; after the client retries, how many submissions exist? Planner, implementer and acceptance all share the reading the planner picked, so no stage catches it. Only a human with authority over the requirement can settle the choice. Only a check that fails on the other reading shows that the choice was settled.

**What exists (origin/main 1030d9c5b).**
- **Planner questions.**
  - Step zero parks on "a user-facing behaviour choice" by emitting a `clarification_request` (`backend/internal/prompt/prompt.go:5674-5680`; `docs/spec/clarification-request-v1.md:8`).
  - The calibration guard says "I could do this N ways" is not enough to park on its own (`prompt.go:5684-5686`).
  - A malformed sibling is refused with `clarification_request_invalid` (`docs/api/v0.openapi.yaml:37612-37613`).
  - The runner strips unknown question properties before upload (`runner/internal/plan/coerce.go:363-393`).
- **Answers.**
  - Any `write:approvals` identity can answer, the operator agent included (`backend/internal/server/clarification_answer.go:128`; `v0.openapi.yaml:33546-33560`).
  - The resumed planner receives the answers as binding facts (`prompt.go:3249-3253`).
- **Captain requests (ADR-159).**
  - Run-bound tokens ask through `clarification_request` (`docs/adr/159-captain-requests.md:138-143`).
  - Agent subjects cannot answer. A non-captain answer is valid and flagged (`:155-159`).
  - An answer does not "satisfy a gate" or "become plan or prompt text" (`:184-188`).
  - Collapse matches open requests on their semantic fields, and dismissal closes a request without an answer (`:225-236`).
  - Agent-facing text travels only inside the `CAPTAIN REQUEST` envelope (`:295-299`, `:332-334`). The renderer neutralizes and escapes request text (`backend/internal/captainrequest/render.go:8-13`).
  - The routes (#5934) are not built (`backend/internal/captainrequest/README.md:9`).
- **The captain record is never a gate input** (`docs/adr/083-captain-semantics.md:54`). ADR-040 counts requirement-authorship arbitration as a human call (`docs/adr/040-operator-agent-role-contract.md:21`).
- **Criteria.**
  - Criterion fields are listed at `docs/spec/plan-standard-v1.md:184-196`. The object is closed (`plan-standard-v1.schema.json:303-306`), and `standard_v1.x` is additive-only (`plan-standard-v1.md:11`).
  - `acceptance_surface: none` deletes the acceptance stage (`:261`).
  - Criteria are frozen at plan time, and the acceptance agent is diff-blind (`docs/adr/049-acceptance-validation-stage.md:67`).
  - Criteria added at approval are advisory (`backend/internal/server/acceptance.go:876-883`).
- **Verdicts (E31; E72 #3324).**
  - The agent chooses each row's result, and the server ladders the rows (`acceptance.go:295-324`, `:825-870`).
  - An undecidable row needs `undecidable_reason` and is grouped in `undecidable_causes` (`:298-312`, `:684-700`).
  - Each run has a namespace and a cleanup hook (`docs/adr/086-acceptance-validation-environment-contract.md:61`).
  - The agent reaches the preview only through declared hosts (`docs/adr/050-acceptance-agent-egress-credential-posture.md:48-52`).
- **Merge on uncertainty.**
  - `undecidable` and `arbitrated` verdicts are merge-eligible at manual merge, delegated merge and queue admission (`acceptance.go:2132-2141`; `backend/internal/server/merge_run.go:414-436`; `backend/internal/server/autodrive.go:1226-1234`; `backend/internal/server/merge_queue_eligibility.go:548-565`).
  - The orchestrator's `auto_merge` stage arms forge auto-merge (`docs/adr/152-per-base-merge-ownership.md:58-61`).
  - The newest acceptance outcome governs by sequence (`acceptance.go:2144-2149`).
  - Arbitration needs only an operator token with `write:approvals` (`backend/internal/server/acceptance_arbitration.go:157-175`).
- **Counterfactuals.**
  - They mutate a production file in a scratch clone of the verified head and expect named Go tests to go `red` (`plan-standard-v1.md:565-590`).
  - They run only on non-decomposed implement stages (`:592`).
  - Nothing links them to a criterion.

## Options

- **A. Guidance only.** Sharpen step zero and let reviewers judge falsifiability (ADR-049 decision 4). Nothing binds the answer to a human or the check to the wrong reading.
- **B. Extend `counterfactuals` to acceptance.** Build a second preview from a mutated head. The evidence is strong, but it costs a second preview, needs the diff, and fits only Go.
- **C. Server-raised question, settled criterion, discrimination evidence (recommended).** One preview. The counterfactual idea ("a check counts only if it goes red on the wrong case") is applied inside acceptance. Existing counterfactuals are linked where a correct preview cannot be driven to break an invariant.

## Recommendation

Option C, as D1 to D5. Every field, error code, cause and raiser kind named below as new is new.

**D1. When the planner asks.**
- **When.** The planner asks when two plausible interpretations have different observable results, and neither the issue, the plan's other criteria nor the repository's decided records and documentation settle the choice. The "N ways" guard does not excuse this case.
- **Form.** The question carries a new optional `behaviour_choice` object:
  - `example`: one concrete distinguishing scenario;
  - `outcomes`: at least two entries, each the observable result under one reading;
  - `criterion_id`.
- **Default.** `recommended_default` must equal one entry of `outcomes`.
- **Text rules.** `example` and `outcomes` obey ADR-159 D1's single-line text rules and length bounds, and refuse `<<<` / `>>>` delimiter runs. This is checked at `clarification-request-v1` validation, and the runner's property strip keeps the object.
- **Same result, no question.** A choice whose observable results are the same is the planner's to make.
- **Until the routes exist.** While the ADR-159 answer routes are not live, `behaviour_choice` is refused with `clarification_request_invalid`, and the planner uses today's clarification.

**D2. The server raises the request; the answer is bound to the question.**
- **Issuance.** At ingest the server raises one ADR-159 `decision` request per behaviour-choice question, under a new raiser kind, `system`:
  - question: the example;
  - one option per outcome, byte-equal, with the default marked recommended;
  - `blocks`: the run;
  - a new binding field: the run, the `clarification_requested` sequence and the question id.
- **Replays.** Replaying issuance returns the request for that binding. Collapse identity includes the full binding.
- **Settlement.**
  - A request not raised this way cannot settle a question, and a request settles exactly one question.
  - The operator's clarification answer omits behaviour-choice ids; the server fills each from its request.
  - The call is refused with the new code `behaviour_choice_unanswered` until every behaviour-choice question has a qualifying answer.
  - Planning resumes only then.
- **A request closed without an answer.** A bound request closed `dismissed` or `retired` while the gate still awaits it does not settle the question. The server raises one replacement.
- **Who may answer.**
  - The settling answer must come from a non-agent subject who meets the run's plan-gate approval predicate.
  - Where that gate declares no approval predicate (gates are optional, and a `check` gate carries none), the answer must come from a non-agent subject meeting ADR-159 D3's answer rule (`write:approvals` and repository visibility, `159:156`); the settlement is recorded as `unpredicated`.
  - A non-qualifying answer is refused as a settlement, and the request stays open.
  - ADR-159's non-captain flag stays on the record. The captain record is not an input (ADR-083 rule 1 holds).
  - In alpha this is a credential-kind guarantee, not proof of presence (ADR-163 (#6219) D5).
- **What the planner sees.**
  - The resumed plan prompt renders the request's `rendered.text` form inside its `CAPTAIN REQUEST` envelope.
  - A settlement `other` answer refuses `<<<` / `>>>` delimiter runs, as ADR-159's `command` does. The rendered and recorded strings are therefore byte-equal.
  - Outside the envelope, the planner gets only a server-generated line naming the question id and the chosen option key.
- **Amends ADR-159:**
  - D2: the server may raise, as `system`;
  - D3: the example and the selected outcome, or the `other` text, become plan text through D3 below, and they still authorize nothing. The delimiter rule applies to bound `other` answers;
  - D4: the binding is part of collapse identity, replays return the bound request, and a bound request that is dismissed or retired gets a replacement;
  - D6: the copy leaves the envelope only as approved plan content, which the plan gate reviews.

**D3. The settled criterion.**
- **The `settled` object.** The resumed planner writes exactly one criterion per behaviour-choice question, with `id` equal to its `criterion_id`. The criterion carries a new optional `settled` object:
  - `question_id`;
  - `captain_request`;
  - `example`;
  - `answer`: the selected outcome or `other` text;
  - `excludes`: equal to a recorded outcome that was not selected and is distinct from `answer`.
- **Upload refusals.** Plan upload refuses with `400 plan_invalid`, naming the question, when:
  - an answered question has no criterion;
  - a `settled` object names no server-raised, answered question on this run;
  - two criteria bind one question;
  - `example` or `answer` is not byte-equal to the recorded values;
  - `excludes` fails its rule;
  - the criterion is `blocking: false` or `skip_expected: true`;
  - or the plan declares `acceptance_surface: "none"`.
- **Workflows with no acceptance stage.** The plan gate shows that the settled criterion can be demonstrated only by a linked counterfactual (D4). Without one, D5's request is expected.
- Settled criteria live in the reviewed plan, never as approval-gate additions.
- **Amends ADR-049** decision 3's criterion shape.

**D4. Acceptance must show the check discriminates.**
- **Sibling, not extension.** This is a sibling of `counterfactuals`, which keep their contract.
- **The row's `discrimination` object.** For a settled criterion, the row carries:
  - `assertion`;
  - `candidate_observed`;
  - `wrong_case`: the setup and teardown that present the excluded outcome to the same assertion;
  - `excluded_outcome`: equal to `settled.excludes`;
  - `wrong_case_observed`;
  - `expected_mismatch`;
  - `wrong_case_result`: one of `rejected`, `accepted`, `seed_failed` or `error`.
- **Isolation.** The wrong case uses the run namespace and runs after every other row, or in state no other row reads. Teardown precedes the verdict.
- **Linked counterfactual, for write-enforced invariants.** Some invariants a correct black-box preview cannot be driven to violate, such as idempotency, uniqueness or a refused transition. For these, a `counterfactuals` entry satisfies D4 when:
  - it carries a new `criterion_id`;
  - it carries a new `excludes` equal to that criterion's;
  - it is observed `red` at a head whose binding still holds for the validated head (or the merge head when the workflow has no acceptance stage) under ADR-164 (#6220) D3's freshness rule;
  - its mutation produces that excluded outcome in the distinguishing scenario, and the named test fails because it observes that outcome.
  - It inherits the counterfactual limits: Go tests only, and non-decomposed implement stages only.
- **Server demotion.** The server records a `passed` settled row as `undecidable`, with the new cause `not_discriminated` and a server-stamped canonical `undecidable_reason`, unless one of these holds:
  - `wrong_case_result` is `rejected`, `excluded_outcome` matches, and every other field is non-blank;
  - or a qualifying linked counterfactual exists.
- `not_discriminated` never triggers an automatic re-run or fix-up.
- **What the server checks.** Shape and binding, not truth. Rows stay agent reports carried in the signed bundle (`049-…:106`).

**D5. Merge when a settled criterion is not demonstrated.**
- **Demonstrated.** When the workflow declares an acceptance stage, a settled criterion is demonstrated only by its `passed` row on the current head that D4 accepted. When it declares none, a D4-qualifying linked counterfactual for that criterion and plan revision demonstrates it if its binding holds for the current merge head. Every other state is undemonstrated: no row where acceptance is declared, `skipped`, `undecidable`, `not_validated`, and a `failed` verdict later arbitrated.
- **The arbitration request.** For an undemonstrated settled criterion, the server raises an ADR-159 `decision` request. It is bound to the criterion id, the plan revision, the head, and the governing acceptance outcome sequence (or its recorded absence). Its options are "merge with the criterion undemonstrated" and "do not merge". D2's lifecycle rules apply.
- **Who may answer.**
  - The answer must come from a non-agent subject who meets the run's review/merge gate approval predicate.
  - Where that gate declares no approval predicate (gates are optional, and a `check` gate carries none), the answer must come from a non-agent subject meeting ADR-159 D3's answer rule (`write:approvals` and repository visibility, `159:156`); the settlement is recorded as `unpredicated`.
  - A non-qualifying answer is refused, and the request stays open.
  - The same alpha credential-kind residual applies.
- **Where it applies.**
  - Only a qualifying answer choosing merge admits the merge, and every existing merge predicate is still rechecked.
  - The predicate applies at every Fishhawk merge dispatch and arming path: `merge_run`, delegated settlement, queue admission and merge-on-pass, and the `auto_merge` stage.
  - Arming is withheld where the forge cannot enforce the binding through landing.
  - Any change to a bound value voids the answer.
- **Amends ADR-159 D3** (`:186`): this answer satisfies a gate.
- Other verdict states keep today's merge eligibility.

### Directions (out of scope here; require an amendment)
- **(a) Paired previews.** A plausible wrong implementation served beside the candidate.
- **(b) Sampling.** Discrimination evidence on a sample of ordinary criteria.
- **(c) Later raisers.** Behaviour-choice questions raised after planning, by plan reviewers or an implement agent, alongside ADR-165 (#6221).
- **(d) Non-Go counterfactual links.** The same link for repositories whose tests are not Go.

## Decision

**Accepted 2026-12-11** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver and hashes in the ratification comment). The Recommendation's D1 to D5 are adopted as written. The Directions are not decided.

## Consequences

- **Positive.**
  - A shared misreading becomes one question, with an example, to a human with authority over the requirement.
  - The answer reaches acceptance verbatim.
- **Negative / trade-offs.**
  - More plans park, and planners will over-ask at first.
  - Wrong cases that are neither seedable nor pinned by a counterfactual end at a human arbitration.
  - Preview discrimination is agent-reported. It raises the cost of a false `passed`, but does not prevent one.
  - Every human-answer guarantee here is a credential-kind guarantee in alpha (ADR-163 (#6219) D5).
- **Surfaces (via `spec-change`).**
  - `docs/spec/clarification-request-v1.*`, and `runner/internal/plan/coerce.go` (`StripUnknownClarificationProps`, `clarificationQuestionProps`): `behaviour_choice`.
  - `docs/spec/plan-standard-v1.*`: `settled`, and `criterion_id` and `excludes` on counterfactual entries.
  - The acceptance row wire shape, its runner twin, the `acceptance-verdict-fixtures.json` corpus and the wire-contract manifest.
  - `backend/internal/server/clarification_answer.go`.
  - `backend/internal/server/acceptance.go`: the cause and the merge predicate, plus the merge-queue and `auto_merge` arming paths.
  - The captain-request binding field and the `system` raiser kind, with an agenteval injection row for the new plan-prompt channel.
  - The planner and acceptance prompts, `docs/api/v0.openapi.yaml` and the generated site reference.
- **Sequencing.**
  - D1 to D3 and D5 depend on ADR-159's routes (#5934), which puts #5934 on the alpha path.
  - D4's demotion can ship first.
- **Family.** This record sets what ADR-163 (#6219)'s acceptance responsibility must show for a settled choice.
- **Record metadata.** amends: ["ADR-049", "ADR-159"]; supersedes: []; applies_to: ["docs/spec/plan-standard-v1.*", "docs/spec/clarification-request-v1.*", "backend/internal/server/acceptance.go", "backend/internal/server/clarification_answer.go"]
