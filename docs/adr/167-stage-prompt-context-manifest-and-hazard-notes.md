---
id: ADR-167
title: "Stage prompts carry a context manifest; the driver sees capped hazard notes for touched paths"
status: accepted
date: 2026-12-11
issue: https://github.com/kuhlman-labs/fishhawk/issues/6223
supersedes: []
superseded_by: []
applies_to: ["backend/internal/prompt/**", "backend/internal/server/prompt.go"]
---

# ADR-167: Stage prompts carry a context manifest; the driver sees capped hazard notes for touched paths

## Context

A stage agent gets one prompt, built by the server, and cannot tell what was left out of it. When a change fails on a path, the failure is recorded as a judged concern, an escape or a constraint violation. Nothing brings that record to whoever next works on the path. ADR-125 placed lessons on "the driver's surfaces only". It reserved agent-facing delivery for "its own ADR-081/082 amendment, made after the live injection arm (#3187) has measured behavioural resistance" (`docs/adr/125-captains-log.md:96`, `:111`). This record decides what can be decided before that measurement exists.

**What exists (origin/main 1030d9c5b).**
- **The build path.** `prompt.Build` dispatches by stage type and forks `plan` into grooming, upkeep and comms scans (`backend/internal/prompt/prompt.go:2438-2471`). fishhawkd serves author-stage prompts from `handleGetStagePrompt` (`backend/internal/server/prompt.go:1701`). It builds at `:2359` and hashes the text at `:2380`. A preview "never records" (`:2368`). Review prompts are built in-process (`backend/internal/server/plan.go:1954`), one per reviewer invocation, personas included (`docs/adr/084-reviewer-personas.md:46`).
- **The runner adds to one prompt.** For acceptance, the runner appends a "Regression corpus" section to the fetched prompt after fishhawkd has hashed it (`runner/cmd/fishhawk-runner/main.go:1726-1737`).
- **Attribution covers one channel.** `document_injected`, `document_truncated` and `document_injection_degraded` cover repository-authored documents only (`backend/internal/audit/categories.go:111-121`). Other channels cap on their own terms: fix-up concerns at 12,000 bytes (`backend/internal/prompt/fixupconcerns.go:22`), approval conditions with their own `approval_conditions_truncated` entry (`prompt.go:2823-2836`; `categories.go:678`), and user reports at 48,000 bytes (`backend/internal/prompt/userreport.go:106`). No record states what one prompt included, cut or dropped.
- **Outcome records.**
  - Concern judgements record `JudgementActorKind` and `JudgementDelegated` (`backend/internal/concern/concern.go:307-312`). A concern has no path field (`concern.go:223-275`).
  - The diff secrets check mints `security` concerns with `ProvenanceServerCheck` (`backend/internal/server/diff_secrets.go:248-267`; `concern.go:801`).
  - An escape is born `counted` only for a non-agent, forge-verified recorder. Otherwise it is born `pending_judgement` with basis `awaiting_attestation` (`backend/internal/server/escape.go:549-563`; `docs/adr/117-live-review-effectiveness.md:227-235`). The birth records its recorder: subject, actor kind, credential kind and the delegated flag (`escape.go:766-771`). A closing successor copies the birth's escape fields (`escape.go:886-887`). An automatic source needs server-verified provenance before it counts (`117:255`). Escapes carry `files` (`escape.go:134`).
  - The runner reports constraint violations after the agent exits, as `{Constraint, Detail, Files}` (`runner/internal/constraint/constraint.go:151`, `:174`; `runner/cmd/fishhawk-runner/gateevidence.go:722-730`). On a failed stage those file names come from an unconfined agent's tree.
- **Stage agents can read run state.** `fishhawk_get_run_status` needs authentication only, so run-bound tokens pass (`backend/internal/server/mcpscopes.go:109-111`). The implement agent holds such a token (`runner/cmd/fishhawk-runner/main.go:1430-1431`). A restricted set of audit categories, `escape_recorded` among them, is withheld from run-bound subjects, watch seats and callers lacking `read:audit` (`backend/internal/server/reads.go:1087-1100`). ADR-106 requires every audit category to declare whether run-bound subjects may read it (`docs/adr/106-run-bound-subject-filtered-audit-read.md:41`).
- **Lessons are not built.** `lesson_recorded` has no hit under `backend/` or `runner/`. E99 #4927 builds it.
- **#3187 is open** and has recorded no result. "Behavioural injection resistance" is listed as unmeasured (`docs/compliance/prompt-injection-evidence.md:214`, `:268`).

**What is already decided.**
- **ADR-125 D4.** Read-back runs at plan approval and implement dispatch (`125:97`). It selects confirmed lessons by its own scorer, bounds and filters (`125:98-108`), and never reaches an agent prompt (`125:111`).
- **ADR-082 rule 6.** Precedent stays captain-facing (`docs/adr/082-historian-precedent.md:57`).
- **ADR-081.** Rule 3 forbids delivering any message to an implement stage. Rule 5 makes containment evidence part of any new channel (`docs/adr/081-crew-messages.md:71`, `:73`).
- **The implement trust boundary.** It is the approval gate (`docs/ARCHITECTURE.md:430`).
- **ADR-117 D1.** Judgements are shown in the gate view and are not rendered into review prompts (`117:97`).

## Options

- **A. No change.** No agent can tell a truncated input from a complete one. The driver sees lessons, but not the judged failures on the paths a change touches.
- **B. Retrieval on request.** Stage agents read lessons, outcomes and dropped context over REST. Rejected:
  - text reaching an agent outside `prompt.Build` is outside the containment evidence (`081:33`);
  - ADR-120 Option C rejected model-chosen retrieval (`docs/adr/120-decision-record-scaling.md:59-63`).
- **C. Decide agent delivery now and hold it behind the measurement.** Rejected: ADR-125 orders that amendment after the measurement (`125:111`).
- **D. A recorded manifest, plus hazard notes computed and shown to the driver and the Captain only (recommended).**

## Recommendation

**Option D.**

**D1. A context manifest for every distinct server-built prompt.**
- **Scope.** The manifest describes the prompt fishhawkd builds and serves, identified by that prompt's hash. Sections the runner adds after the fetch are outside it. Today that is the acceptance regression corpus. The acceptance index says that such sections are not listed.
- **Cardinality.** There is one manifest per distinct prompt, keyed by stage, stage attempt, reviewer role or plan fork, and prompt hash. An in-process review records one manifest per reviewer invocation. A preview records none.
- **Items.** Each input the build consulted is one item, and carries:
  - its source kind, from a closed, versioned vocabulary that covers every channel the build reads;
  - a source reference: an id, or a path, commit and content hash;
  - its available and rendered byte counts;
  - a disposition of `included`, `truncated` or `dropped`, with a reason code for the last two.
- **Storage.** Manifests are appended to the audit chain under a new internal category. The name is new, and the implementation fixes it; there is no issue-comment surface. The manifest follows D2's visibility rule: on every read it is withheld from run-bound tokens, lookout seats, watch seats and callers lacking `read:audit`, and its category is registered as not readable by run-bound subjects. The agent sees its own manifest only as the prompt index. The existing per-channel entries stay.
- **Index in the prompt.** The standard plan, implement (including fix-up passes) and acceptance prompts carry a short index of the manifest. The server composes the index from the vocabulary, byte counts and ids only. It carries no content and no titles, and it does not list itself. The prompt hash covers the final text, index included. Grooming, upkeep and comms scans and review prompts get the recorded manifest but no index.

**D2. Hazard notes, computed for the driver and the Captain only.**
- **When.** Hazard notes are computed at ADR-125 D4's two points:
  - plan approval, where the touched paths are the `scope.files` of the plan under approval;
  - implement dispatch, where they are the approved `scope.files` with decided scope amendments folded in.

  The selected source ids and the count cut by the budget are recorded at each point.
- **Sources (a closed set).** Every source must be on the same account and repository as the run.
  1. A confirmed ADR-125 lesson, exactly as D4 selects it at the same point, with its statement only. This record adds no lesson selection. Lessons are inactive until E99 lands.
  2. A concern judged `defect` or `defect_pre_existing` by a non-agent subject, not delegated (ADR-117 D1). A server-check diff-secrets concern is excluded.
  3. An escape whose effective record meets all three tests:
     - it is in state `counted`;
     - its basis is not `awaiting_attestation`;
     - its recorder provenance is verified non-agent and non-delegated, or, for an automatic source, server-verified under ADR-117 A1.4.

     A counted successor takes its birth's recorder provenance for this test. A pending birth or a `dismissed` record never qualifies.
  4. A constraint violation from a stage's gate evidence. It is labelled `runner_reported`.

  Security-tied sources are excluded. Security-tied means a record that is, or whose payload references, a `category=security` concern, a `category=security` escape, a `security`-role crew finding or an ADR-126 D1 security finding. A record whose tie cannot be read counts as tied. This follows `docs/adr/128-process-improvement-proposals.md:51` and `docs/adr/127-captain-interventions-by-cause.md:66`.
- **Paths are literals.** Source file names are untrusted strings. They are never compiled as globs (`backend/internal/spec/predicate.go:182-199`). A source matches a touched path when the two are equal or one is a directory prefix of the other at a `/` boundary. Lessons match through their derived scope (ADR-125 D1). A concern matches through the touched paths of the stage it was raised on, which is coarse.
- **Rendering.** A note shows:
  - its source kind and id;
  - the commit at which the source was observed;
  - a statement composed from structured fields: category, severity, outcome, judgement and constraint name;
  - which of the stage's own touched paths the source matched, quoted as literals inside an envelope.

  A note never renders a path string taken from its source. A concern's `Note` and an escape's description are never rendered. Notes appear as data beside ADR-125 read-back, on the gate view and `get_run_status`, and only to callers who pass the visibility rule below. They grant nothing, bind nothing and change no gate.
- **Visibility.** Hazard notes and their selection records are withheld from run-bound tokens, lookout seats, watch seats and callers lacking `read:audit`. This holds on every read: `get_run_status`, the gate view, REST and the audit reads. Withholding covers note content, source ids, counts and pointers. The new audit categories are registered as not readable by run-bound subjects (ADR-106). Each source's own visibility rules are applied before selection, as ADR-164 (#6220) D3 requires.
- **Budget.** Notes are selected deterministically: source class in the order above, then the number of matched touched paths, then the newest observation, then id. Each source yields at most one note. The budget is a repository declaration, with a product default of 1,200 rendered bytes per point.
- **Alpha.** In alpha, "non-agent" and "confirmed by a human" are credential-kind guarantees under ADR-163 (#6219) D5.

**D3. Portability (ADR-110).** The manifest, the source set, matching, selection and rendering are product behaviour for every repository. The budget is a repository declaration.

### Directions (out of scope here; require an amendment)
- **(a) Hazard notes in agent prompts.** This needs its own amendment of ADR-125 D4 and ADR-082 rule 6, and of ADR-128 D2 for a lesson statement. It can be made only after #3187 has measured behavioural resistance for the hazard-note class on each render it would reach (`125:111`). It must carry:
  - containment evidence under ADR-081 rule 5: an agenteval channel and attack class that includes the path channel;
  - a Captain decision for each render, plan and implement.

  An envelope alone does not establish that a new input meets the implement trust boundary.
- **(b) Requesting a dropped item.** A stage agent asks for a `dropped` manifest item by id. Delivery must go through `prompt.Build`.
- **(c) The final invocation hash.** Record the hash of what the agent was actually invoked with, including runner-added sections.
- **(d) More sources:** a confirmed `plan_defect` under ADR-165 (#6221), a recurring verify red, an acceptance failure.
- **(e) Effect measurement.** Before Direction (a), measure whether notes shown to the driver change outcomes on matched paths, using ADR-117 outcomes and ADR-125 D5's `lesson_recurred`.

## Decision

**Accepted 2026-12-11** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver and hashes in the ratification comment). The Recommendation's D1 to D3 are adopted as written. The Directions are not decided.

## Consequences

- **Gains.** An agent can tell what it was not shown. At the two points where the driver decides, the driver sees judged failures on the paths the change touches. That evidence exists before anyone decides on agent delivery.
- **Costs:**
  - the manifest builder across every channel, and its audit category;
  - the index renderer;
  - the hazard-note selector, its record at each point and its budget declaration;
  - render lines on two driver surfaces.
- **Eval trigger.** The index changes `backend/internal/prompt/`, which is a trigger path of `scripts/check-review-prompt-eval` (`:83-84`). Review renders stay byte-identical, but the check's recorded evidence is still required. `TestPrecedentNeverRendersIntoAnAgentPrompt` (`backend/internal/prompt/prompt_test.go:20226`) is unchanged.
- **Residuals:**
  - a concern's path match is coarse until concerns record paths;
  - a runner-reported violation is only as trustworthy as the runner's host, and the local runner is detection-only (`docs/adr/028-agent-filesystem-confinement-os-level-sandbox.md:43`);
  - the acceptance manifest omits runner-added sections until Direction (c).
- **Sequencing.** D1 stands alone. Sources 2–4 follow D1. Source 1 follows E99.
- **Relationships.** Nothing here reaches a stage agent, by prompt or by read, except the D1 index, which carries no source content. ADR-125 D4, ADR-082 rule 6, ADR-081 and ADR-128 D2 are therefore unchanged. Lessons enter hazard notes only as ADR-125 D4 already selects them.
- **Record metadata.** amends: []; supersedes: []; applies_to: ["backend/internal/prompt/**", "backend/internal/server/prompt.go"]
