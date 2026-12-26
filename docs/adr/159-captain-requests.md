---
id: ADR-159
title: "Captain requests: typed asks with an ID, a state, blockers and one reply, in one inbox"
status: accepted
date: 2026-12-02
issue: https://github.com/kuhlman-labs/fishhawk/issues/5931
supersedes: []
superseded_by: []
amends: ["ADR-019"]
amended_by: ["ADR-166"]
applies_to: []
---

# ADR-159: Captain requests: typed asks with an ID, a state, blockers and one reply, in one inbox

## Context

A captain who supervises several agent sessions at once receives most asks as chat prose. Those sessions include first officers driving campaigns, a coordinating session and design sessions. On 2026-12-02 the asks that needed the Captain included:

- plan-route choices;
- ADR rulings;
- an `.env` change;
- "wake session X";
- "run this command".

Each existed only as text in one session. None had an identifier, a state, a statement of what it blocked, or a way to retire when it went moot. Asks were re-asked, answered twice, or left stale after the work they blocked had merged.

The coordinator adopted an interim convention the same day:

- a fixed `⚑ DECISION` / `▶ ACTION` block;
- a hand-assigned ID;
- reply tokens;
- an "Open" ledger line.

The convention helps the Captain read, but nothing records it. The IDs, the states and the ledger are kept by hand in one session.

**What exists (origin/main 6b6d05c39):**
- **Crew escalations (ADR-081).**
  - An `escalation` carries `summary`, `recommended_default` and `tradeoffs` (`docs/spec/crew-message-v1.md`, payload table).
  - The captain disposes it `accepted` or `rejected` with a reason (`POST /v0/crew-messages/{seq}/escalation-decision`, `backend/internal/server/crewmessage.go:1097-1181`).
  - Storage is chain-authoritative, with a derived `crew_messages` table (migration 0090).
  - Anchors may be run-less: `issue_ref`, `decision_record_id` or `repository` (migration 0124).
  - Crew text leaves the server only inside the `CREW MESSAGE` quarantine envelope (ADR-081 rule 5; `crewmessage.go:43-47`).
- **Who sends.**
  - The sender role is derived from the token.
  - Any identity that holds `write:stages` and is not run-bound or a seat sends as `captain`, with a hard-coded human actor kind (`crewmessage.go:487-492`).
  - A first officer, a coordinating session and the human therefore all send as `captain`. An agent session cannot address an ask *to* the captain as itself.
  - The ruling verb refuses only run-bound tokens (`crewmessage.go:1105`) and records a human actor kind (`:1158`). #5927 fixes that.
- **Escalations that reach nobody.**
  - A ruling becomes binding plan text only for a run-anchored root (`resolveDecidedCrewEscalations`, `backend/internal/server/prompt.go:1256`).
  - A run-less escalation, every watch escalation among them, gets no fold-back and pages nobody (`notifyRootEscalationPage`, `crewmessage.go:674`; #5769).
  - Expiry does not discharge an escalation's page (`backend/internal/server/autodrive.go:1470-1488`).
  - Nothing deduplicates a send.
- **Digest (ADR-082, ADR-083).**
  - `fishhawk_digest` reads against a per-captain watermark (`captain_read_watermarks`, migration 0089).
  - Its `open_decisions` section lists only stages parked on non-terminal runs (`parkingEntries`, `backend/internal/digest/store.go:197`).
  - Crew messages appear in no digest section.
- **Needs You (E40.1).** `GET /v0/attention` is the Web UI's list of decisions parked on a human (`backend/internal/server/attention.go`). It has six kinds (`:57-62`) and no crew escalation.
- **Pages.**
  - A page is a one-line issue comment on the run's anchor issue (`backend/internal/issuecomment/ping.go`).
  - Optional push sinks exist (`backend/internal/pushnotify`), configured per deployment, with a run-keyed delivery id.
- **No surface for asks.** There is no CLI inbox (`cli/cmd/fishhawk/main.go:70-87`), no reply grammar, and no renderer for the block.
- **A name already taken.** "Pending decision" is ADR-144 D4's hand-off for a tier-2 action awaiting a proof. This record does not reuse it.

**The trust facts that bound any design:**
- **A session cannot be identified.**
  - First officers and coordinating sessions run under an operator credential: a human-bound token in an MCP client, or an `operator-agent/` token.
  - The first-officer title creates no session registry (ADR-155 D1). ADR-151 leaves a "watch bill" registry to a Direction.
- **A human-bound credential in an agent client is indistinguishable from the human** (ADR-143 D4; ADR-148 D2's tier-0 residual). CLI and MCP bearer calls are indistinguishable from each other (ADR-143 D3).
- **No relayed authority.** A captain's instruction given in an agent's own session widens nothing (ADR-155 D2). The watch relays no ruling as authority (ADR-151 D2).

## Options

- **A. Keep the convention.** No build. The block stays hand-formatted, IDs and the ledger stay in one session, and nothing retires.
- **B. Extend crew-message-v1 with request types.** It gives one mailbox, and the chain and table already exist. But it has three problems:
  - crew messages are role-addressed advice between crew roles, and every non-seat session sends as `captain`;
  - the disposition machine (`accepted | rejected | expired`, round-bounded) fits neither an option choice nor "done";
  - request types would have to be filtered out of stage delivery.
- **C. A separate captain-request record (recommended).** It keeps the request lifecycle separate from crew advice, and it lists existing crew escalations by reference.
- **D. Reuse ADR-144 pending decisions.** These complete a named tier-2 action on a proof. An ask is not an action.

## Recommendation

**Option C.**

**D1. The record.**
- **Kinds.**
  - `decision`: the captain chooses among options.
  - `action`: the captain must do something outside Fishhawk, such as edit a file, run a command or restart a session.

  An FYI is not a request. It stays prose.
- **Identifier.**
  - The server assigns it, from one counter per kind per account: `D<n>` for a decision, `A<n>` for an action. A body naming an ID is refused.
  - Allocation takes an account-and-kind allocation lock after the raise's subject lock (D4). It reads and advances the counter from authoritative state, never the projection, and appends `captain_request_raised` in the same transaction. Every mutation lock is held through commit. A rebuild refuses a duplicate ID.
  - An ID is never reused. It is always displayed with its kind word and its repository (`owner/name D7`). The server resolves an ID within the caller's account, and refuses a reference whose repository does not match the request's.
- **Fields.** The bounds are defaults documented in the owning package's README.
  - `repository` (required): the repository whose captain is asked (ADR-083 rule 6).
  - `question` (decision) or `step` (action): one line.
  - `options` (decision only):
    - at least 2 entries, up to the README bound, keyed `A`, `B`, … by the server in order, each with a one-line `label`;
    - exactly one is marked `recommended`, following the clarification calibration rule.
  - `command` (action, optional): one line, displayed verbatim and never executed by Fishhawk.
  - `detail` (optional): plain text, shown only when a request is expanded, never inside the block.
  - `blocks`: typed references.
    - `run`, `campaign` and `request` must resolve in the request's account and repository.
    - `issue` and `pull_request` are numbers in that repository, kept as display references.
    - A block never changes a request's state (D4).
  - `retire_when`: predicates from D4's closed set.
  - `topic` (optional): a short raiser key, used for collapse (D4).
  - `supersedes` (optional): the ID of an open request raised by the same subject.
  - `seat_label` (optional): a short self-declared name for the raising session, such as `coordinator`.
    - Compared case-folded and trimmed, a label that contains a crew-role name, `captain` or `system` is refused.
    - It is displayed as self-declared and confers nothing.
- **Server-derived fields.**
  - `raised_by`: the authenticated subject and the actor kind `actorKindForSubject` derives (`backend/internal/server/actor.go:26-32`).
  - `raised_at`, `state` and the answer.
- **No authority vocabulary.** As crew-message-v1 does for rule 2, the schema declares no scope, delegation, gate, approval or verdict field. A test walks the shipped schema.
- **Text rules.** Every raiser-supplied single-line field refuses:
  - control characters;
  - line breaks;
  - backticks;
  - Unicode format characters (bidirectional and zero-width);
  - the reserved glyphs `⚑` and `▶`.

  `detail` follows the same rules, except that it may contain line breaks. The same rules apply to answer `other` text, to reasons and to withdrawal notes.
- **Storage.**
  - The chain is authoritative. Entries go on the account's global chain, keyed by repository, as run-less crew anchors do (ADR-081 D2).
  - A derived `captain_requests` table under forced row-level security is rebuildable from the chain.
  - The categories are `captain_request_raised`, `captain_request_answered`, `captain_request_withdrawn`, `captain_request_dismissed` and `captain_request_retired`. Each is registered in `audit/categories.go` and recorded as internal in `docs/issue-comment-surfaces.md`.
- **States.** `open` moves to exactly one terminal state:
  - `answered` (decision);
  - `done` or `declined` (action);
  - `withdrawn` (by the raiser) or `dismissed` (by a human, D4);
  - `retired`, carrying the predicate that fired or `superseded`.

  A terminal request never reopens.

**D2. Who raises.**
- **Admitted.** An identity that holds `write:stages` and passes repository visibility for the request's repository (`repoVisibleOr403`, `backend/internal/server/repovisibility.go:242`). Every scope test in this record treats a Web UI session as `requireWriteScope` does (`backend/internal/server/middleware.go:142`), and session mutations keep CSRF protection. Authorization is checked at commit. The admitted identities include:
  - a human operator;
  - an operator agent (ADR-040);
  - a session under a human-bound credential.
- **Refused on every route.** Each refusal writes an audit row wherever the route's existing refusal path records one. A refusal at the MCP tool-scope precheck records nothing, the residual stated in `backend/internal/server/docs/crew.md:538`. The refused identities are:
  - A run-bound `mcp:run:*` token. Stage agents ask through `clarification_request` and `escalation`.
  - A lookout seat. It raises findings only (ADR-089).
  - A watch seat. Its grant is closed (ADR-151 D2).
  - The host dispatcher.
- **Bound.** A raising subject holds a bounded number of open requests per repository. Past the bound, a raise is refused `captain_request_cap_reached`.
- **The raiser is a subject, not a session.** Several sessions may share one subject. `seat_label` lets the captain tell them apart, and the server never treats it as identity.

**D3. The answer.**
- **Form.**
  - A decision is answered with one option key, or `other` with text, plus an optional reason.
  - An action is answered `done`, or `declined` with a reason.
  - A request takes one answer.
- **Who answers.**
  - A non-agent subject that holds `write:approvals` and passes repository visibility.
  - An agent subject (`isAgentSubject`) is refused with an audit row.
  - An answer from someone other than the sitting captain is valid and flagged on the record (ADR-083 rule 6).
  - The answer records actor kind and credential kind. Two cases are flagged on the record, in the ledger and on Needs You: an answer whose subject equals the raiser's, and an answer whose credential kind is not `session`.
- **Credential rule.**
  - The action is not placed on ADR-148's ladder (ADR-148 D1). It keeps the guard this record states.
  - That guard shows that an eligible human credential was used, not that a person acted.
  - The agent refusal is registered under ADR-143 D2 exclusion (v), an action whose own decided record states its credential kind and channel (`docs/adr/143-human-only-actions-credential-kind.md:54`).
- **Channels (amends ADR-019).** Answers are reachable from the Web UI (Needs You), the CLI and REST only.
  - There is no MCP answer verb and no GitHub answer channel.
  - Leaving out MCP is a product-surface choice that keeps the default agent client from recording a relayed reply. It is not an identity boundary: CLI and MCP bearer calls are indistinguishable (ADR-143 D3).
  - Issue comments are untrusted intake.
- **Grammar.** One reply grammar, and the CLI maps each token. The text after a colon maps to `--text` or `--reason`.

  | Token | CLI |
  |---|---|
  | `<ID> <letter>` | `fishhawk inbox answer <ID> <letter> [--reason <r>]` |
  | `<ID> other: <text>` | `fishhawk inbox answer <ID> other --text <text> [--reason <r>]` |
  | `<ID> done` | `fishhawk inbox answer <ID> done [--reason <r>]` |
  | `<ID> declined: <reason>` | `fishhawk inbox answer <ID> declined --reason <reason>` |

  Keys are case-insensitive. The Web UI offers the same choices, with a text field for `other` and a reason field.
- **Confirmation.**
  - On a terminal, the CLI asks for confirmation before it sends. It first prints the server's question or step, the selected label or submitted text, the command if there is one, and the reason.
  - When standard output is not a terminal, `fishhawk inbox` prints the envelope unchanged.
  - When standard input or standard output is not a terminal, `answer` and `dismiss` require `--yes`.
  - The record marks an answer or dismissal confirmed only when the Web UI or the CLI's terminal prompt says so. Every other answer, a direct REST call included, is recorded unconfirmed. The mark is client-asserted and confers nothing.
  - Every answer response echoes the same fields.
- **What an answer is.** An instruction to the raiser, within the raiser's existing authority (ADR-155 D2). An answer does none of these:
  - authorize an act;
  - satisfy a gate or a governed approval;
  - waive, disposition or rule on anything;
  - become plan or prompt text.
- **Chat replies are reports.**
  - A reply token typed in a session's chat is an unverified report, and the session does not record it as an answer.
  - Like any instruction in that session, it directs the raiser's work within the raiser's authority (ADR-155 D2).
  - The raiser then withdraws the request `answered_elsewhere`, with the reply quoted in its note. The withdrawal shows as a withdrawal, never as an answer.
- **Delivery to the raiser.** By pull. The raiser:
  - reads its request by ID, with a bounded long-poll;
  - or lists its open and recently closed requests.

  No session addressing exists (D2).

**D4. Retirement, collapse, supersession, withdrawal and dismissal.**
- **Predicates.** A closed set over state Fishhawk owns, each with one authoritative source:
  - `run_merged` (a run): the run carries recorded merge evidence (`runPRObservablyMerged`, `backend/internal/server/merge_supersede.go:986`). Success alone is not a merge.
  - `run_terminal` (a run): the run's state is terminal (`backend/internal/run/run.go:28-34`).
  - `campaign_terminal` (a campaign): the campaign's state is terminal.
  - `request_closed` (another request): it is in any terminal state.
  - `expires_at`: a time within a bounded horizon.

  A request retires when any one of its predicates holds. A predicate already true at raise is refused `captain_request_predicate_met`.
- **Nothing retires without a predicate.**
  - `blocks` describes impact and never retires a request by itself.
  - There is no default expiry.
  - A request open longer than a README default age (7 days to start) is marked `stale` in listings. That is display only.
- **Evaluation.**
  - Triggers: the transitions the server already records (a run or campaign state change, a merge-evidence entry, a request's terminal entry), plus a bounded periodic sweep for missed transitions and `expires_at`.
  - Before retiring, the server re-reads the predicate's source under the request lock. Unknown or unreadable evidence never retires a request.
  - Each retirement is a system-actor `captain_request_retired` entry naming the predicate and its evidence: the audit sequence, or for the sweep the observed state and the observation time.
  - A run that revives after its predicate fired does not reopen the request. The raiser raises again.
  - A retirement triggered by a request's terminal entry runs in its own transaction, after the triggering transaction commits. It takes only the retiring request's lock.
- **Admitted reads write nothing.** They perform no retirement or reconciliation and append no audit entry. A refused read keeps D2's refusal row.
- **Raise serialization.**
  - A raise takes a lock per account, repository and raising subject. It holds the lock while it runs the collapse, topic, cap and counter checks against committed chain state, never the projection.
  - Collapse is checked before the cap.
  - A raise whose `supersedes` target is no longer open is refused `captain_request_closed` and creates nothing.
  - A superseding raise at the cap is admitted, because the open count does not change.
  - The lock order is: subject lock, then any target request's lock, then the account-and-kind allocation lock (D1).
- **Collapse.**
  - It is scoped to one account, repository and raising subject. A raise that matches an open request of that scope on every semantic field creates nothing and returns the open request. The fields are kind, `topic`, question or step, options, command, `detail`, blocks and `retire_when`.
  - Otherwise, a raise that carries a non-empty `topic` equal to an open request's in the same scope is refused `captain_request_topic_open`, unless it names that request in `supersedes`. Two raises without a topic never conflict on topic.
- **Supersession.**
  - Only the raising subject, with current raise eligibility (D2), may supersede.
  - The old request retires `superseded`, naming the new one, in the same transaction as the new raise.
- **Withdrawal and dismissal.** These are two routes.
  - `withdraw` admits only the raising subject, with current raise eligibility (D2). A credential of that subject without `write:stages` is refused.
  - `dismiss` admits answer eligibility (D3). It is reachable from the Web UI, the CLI (`fishhawk inbox dismiss <ID> --reason <r>`) and REST only, like the answer.
  - Each takes a reason from a closed set (`moot`, `duplicate`, `answered_elsewhere`, `misaddressed`) and a short note.
  - The terminal entry records which route closed the request. A dismissal records actor kind and credential kind and carries D3's flags.
  - Neither is ever shown or counted as an answer.
- **Terminal ordering.**
  - Every terminal transition takes the per-request lock before its chain append: answer, withdrawal, dismissal, supersession and retirement.
  - The first terminal entry in chain order wins. A later one appends nothing and is refused `captain_request_closed`.
  - A rebuild applies the same rule, as the crew mailbox does for dispositions (`backend/internal/crewmessage/mailbox.go`).

**D5. Surfaces and isolation.**
- **Isolation.**
  - Every route requires authentication, an account match and repository visibility for the request's repository.
  - Reads require `read:audit`.
  - Run-bound tokens, lookout seats, watch seats and the host dispatcher are refused on every route.
  - Every reference is resolved within the request's account and repository.
- **REST.** All are documented in `docs/api/v0.openapi.yaml`.
  - `POST /v0/captain-requests`: raise.
  - `GET /v0/captain-requests`: list. Filters: state (default `open`), kind, repository and raiser. Pagination is bounded.
  - `GET /v0/captain-requests/{id}`: read, with a bounded `wait`.
  - `POST /v0/captain-requests/{id}/answer`.
  - `POST /v0/captain-requests/{id}/withdraw`.
  - `POST /v0/captain-requests/{id}/dismiss`.
  - Every `{id}` route takes a `repository` qualifier, and so does every MCP arm that names an ID.
    - Bearer and MCP calls must send it.
    - The CLI fills it from the checkout's repository or from `--repo`. The Web UI fills it from the listed item.
    - A mismatch, an unknown ID and a request in a repository the caller cannot see all return the same not-found refusal.
- **MCP.** `fishhawk_captain_request`, with arms `raise`, `read`, `await`, `list` and `withdraw`.
  - It has no answer arm and no dismiss arm (D3, D4).
  - `list` includes the crew-escalation references below.
- **CLI.**
  - `fishhawk inbox` lists open requests and crew-escalation references in the order below.
  - `fishhawk inbox answer` (D3) and `fishhawk inbox dismiss` (D4).
- **Web UI.**
  - Needs You (`GET /v0/attention`) gains a `captain_request` kind, with D3's controls and a dismiss control.
  - Needs You is the captain's web inbox. No new panel is added.
- **Crew escalations by reference.**
  - **The set.** Every captain-addressed root escalation with no `accepted` or `rejected` disposition, `expired` included. It is derived from the chain by `crewEscalationOpen`'s rule (`backend/internal/server/autodrive.go:1488`): the run's chain for a run anchor, and the account's global chain for a run-less anchor. The projection may select candidates, but it never clears an entry.
    - An expired root is shown as unresolved, with no ruling control, while its anchor run is non-terminal. On a run-less anchor it is shown until the README stale age has passed since expiry. After that it leaves the default list, appears in the closed history, and is counted in the response. This count includes only entries whose account and repository visibility have been established under D5.
    - Threads exhausted on a non-escalation root are outside this record (Direction (a)).
  - **Visibility.** An entry is listed only when its anchor establishes a repository the caller can see. That means one of:
    - a run's repository;
    - a `repository` anchor;
    - an `issue_ref` that parses as `owner/name#<n>`.

    Entries the caller cannot see contribute no item, count, diagnostic or pagination metadata. Entries whose anchor establishes no repository are omitted. A fixed completeness notice says which anchor kinds are not listed, and it is always present, whether or not any such entry exists.
  - **Contents.** Each entry carries only the escalation's sequence, sender role, anchor and age. No crew text is copied.
  - **Needs You.** The `crew_escalation` kind is display-only. It names `fishhawk_read_crew_messages` and `fishhawk_decide_crew_escalation` and their REST equivalents. It names no CLI crew verb, because none exists, and it has no Web UI destination.
  - **Reading and ruling.** Reading uses the existing crew read, which returns the quarantine envelope. Ruling uses the existing verb.
- **Order.** One total key over requests and escalation references, ascending unless noted:
  1. open blocks, descending. Open blocks are run, campaign and request references in a known non-terminal state. Issue and pull-request references do not count. An escalation reference counts its anchor run.
  2. age, oldest first;
  3. source kind;
  4. ID or crew sequence.

  Needs You may rank parked runs above this order, as it does today.

**D6. One rendering.**
- **The renderer.** A single server-side renderer in the request's package produces every textual form.
  - REST and MCP results carry `rendered.markdown` and `rendered.text`.
  - The Web UI renders from structured fields, in the same order and with the same labels.
- **Use the rendered form.** Agents never hand-format a block. The MCP tool description and the operator runbook say so.
  - **Showing a human.** An agent shows a human a request by displaying the server's rendered block in its own output.
  - **Passing an agent.** An agent that passes a request to another agent (a message, a file, a prompt) passes only one of:
    - the complete server response, envelope included;
    - the repository-qualified reference.

    It never extracts the inner text for that purpose. `rendered.markdown` and `rendered.text` are delivered only inside the envelope.
- **What binds.** Each block shows, in this order:
  1. the kind word and the ID, then the repository;
  2. the blocks;
  3. attribution: the authenticated subject, with the label marked self-declared;
  4. the question or step;
  5. the options, with the recommended one marked, or the command under the fixed label "raiser-supplied, not checked by Fishhawk";
  6. the reply tokens, and the channels that record a reply.

  An `Open` ledger line lists open IDs and recently closed ones with their outcome. Typography is pinned by the renderer's golden files; changing it is an implementation change, not an amendment.
- **Initial golden form** (the interim convention):

  ```
  > ⚑ **DECISION D7** · kuhlman-labs/fishhawk · blocks #5714, run 1a2b3c4d · from brett@local-mcp (self-declared "coordinator")
  > <question>
  > **A (recommended)** — <label> · **B** — <label> · **C** — <label>
  > **Reply:** `D7 A` | `D7 B` | `D7 C` | `D7 other: <text>` — record with `fishhawk inbox answer` or Needs You

  > ▶ **ACTION A3** · kuhlman-labs/fishhawk · blocks PR #5830 · from operator-agent/v1 (self-declared "C10 first officer")
  > <step>
  > raiser-supplied, not checked by Fishhawk: `<command>`
  > **Reply:** `A3 done` | `A3 declined: <reason>` — record with `fishhawk inbox answer` or Needs You

  > ⚑ **Open** · kuhlman-labs/fishhawk: D7 · A3   (closed: D6 ✓ · A2 ✗ · D5 –)
  ```

  - The marks: `✓` answered or done, `✗` declined, `–` withdrawn, dismissed or retired.
  - The text form is the same lines without emphasis or quote markers.
- **Render safety.**
  - Raiser and answer text is escaped for its context. Markdown text escapes metacharacters, and no link is emitted from it.
  - The command code span carries its bytes unchanged, because backticks are refused at raise.
  - The expanded view renders each `detail` line escaped, under a fixed `detail:` prefix.
  - A test feeds every field, `detail` included, a forged header, a forged reply line, a link and bidirectional characters. It asserts that the block and the expanded view keep their shape.
- **Containment.**
  - Every agent-facing response that contains request text uses a prompt-package `CAPTAIN REQUEST` untrusted-text envelope with neutralized delimiters, in ADR-081 rule 5's pattern. This covers REST bearer and MCP reads, lists, mutation responses and errors.
  - The rendered forms sit inside the envelope, and no raw copy of the text sits outside it.
  - The shipping change adds a captain-request channel to the agenteval injection corpus and a row to `docs/compliance/prompt-injection-evidence.md`.
- **A copied block confers nothing.** A consumer acts on a request only after re-reading it by its repository-qualified reference. That read resolves within the consumer's own account (D1).
- **FYI** has no block.

**Directions.** Each requires an amendment of this record.
- **(a)** Wrapping crew escalations as requests with the reply grammar, and a Web UI ruling view. This needs:
  - a containment-preserving form;
  - ruling semantics distinct from D3;
  - exhausted-thread targets;
  - revival handling;
  - one notification identity with E77.6 and #5769.
- **(b)** Forge-backed predicates (`issue_closed`, `pull_request_closed`). These need persisted lifecycle observations with forge reconciliation, and rules for reopening and ordering.
- **(c)** Joins across raising subjects.
- **(d)** An MCP answer arm through a Web UI hand-off (ADR-144 D4's pattern), or a tier-1 answer.
- **(e)** Addressed delivery to a named session, once a session registry exists.
- **(f)** The watch raising native requests. This needs an ADR-151 D2 grant amendment.
- **(g)** Open and closed requests in the digest (ADR-082), with a digest head and mark-read ceiling that include the account chain's request entries. Also a record-backed FYI.
- **(h)** A push notification for a raise. It needs a run-less delivery identity in the push sinks, and paging through the captain record.
- **(i)** Routing ADR-101 D8's charter inbox into this list.
- **(j)** Re-answering or amending an answer.

**Validation.** Each item runs on the production path. The implementation review names, for each fixture, the permissive mutation that must turn it red.
- **D1:**
  - a body naming an ID is refused;
  - each bound is refused at one over its limit;
  - every text rule refuses its character class, in `detail` too (line breaks excepted);
  - a label containing a reserved word is refused in any case;
  - a schema walk finds no authority vocabulary;
  - truncating the projection and rebuilding it from the chain yields rows equal to independently computed expected values;
  - simultaneous raises by different subjects, and in different repositories, get distinct IDs. Narrowing the allocation lock to the subject turns this red;
  - a re-read naming another repository's ID is refused.
- **D2:**
  - each refused identity is refused on REST and both MCP transports, with an audit row wherever the route's refusal path records one;
  - the cap is refused at one over;
  - a `seat_label` changes no authorization outcome;
  - a reference to another account's or repository's run is refused;
  - a Web UI session raise without CSRF is refused.
- **D3:**
  - an agent subject's answer is refused on REST and the CLI;
  - an inventory walk finds no MCP tool that reaches the answer or dismiss routes, and adding one turns it red;
  - a human answer records actor kind and credential kind;
  - a non-captain answer, a same-subject answer and a non-session answer are each flagged;
  - a second answer is refused;
  - an answer leaves every run, gate, concern and delegation state unchanged, with a counterfactual comparing them before and after;
  - `other` without text and `declined` without a reason are refused;
  - the CLI confirmation shows the server's text;
  - `TestHumanOnlyActions_CompletenessOverAgentRefusals` passes with the site under exclusion (v) and fails without it.
- **D4:**
  - each predicate retires on its production transition, with its evidence recorded;
  - `run_merged` does not fire on a succeeded run that carries no merge evidence;
  - a predicate already true at raise is refused;
  - unreadable evidence retires nothing;
  - a request whose blocks have all merged, with no predicate, stays open and becomes stale;
  - the sweep catches a transition when the hook is disabled;
  - a revived run leaves the request retired;
  - an identical same-subject raise returns the open request and appends nothing, a changed `detail` does not collapse, and the same topic in another repository does not conflict;
  - simultaneous identical raises create one request, and simultaneous raises at the cap boundary admit exactly up to the cap;
  - a differing raise on an open topic is refused unless it supersedes;
  - a raise by another subject never collapses;
  - supersession retires the old request atomically, and a superseding raise that loses to an answer creates nothing;
  - only the raiser withdraws, and a read-only credential of the raiser's subject is refused;
  - on both MCP transports, a raise-eligible subject that withdraws another subject's request is refused, with no terminal entry, and removing the ownership check turns this red;
  - a superseding raise at the cap is admitted;
  - a human dismisses;
  - racing answer, dismissal and retirement produce exactly one terminal entry;
  - an admitted read leaves the chain head unchanged. A refused read performs no domain mutation and appends only the refusal row D2 requires; a refusal at the MCP tool-scope precheck appends nothing.
- **D5:**
  - isolation holds on every route;
  - Needs You, the CLI and the MCP list show open requests and escalation references in the total order;
  - a closed request leaves the default list and appears in the closed history;
  - an expired, unruled escalation on a live run is still listed, with no ruling control, and one on a terminal run is not in the default list;
  - a run-less expired root leaves the default list after the stale age;
  - the response is identical with zero and with several escalations in repositories the caller cannot see, and counting before authorization turns this red;
  - the completeness notice is present whether or not an unlisted anchor exists;
  - escalation entries carry no crew text;
  - the Web UI answer and dismiss paths work.
- **D6:**
  - golden files pin both forms of each kind and the ledger;
  - the forgery test passes, including the expanded view;
  - MCP and bearer reads, lists, mutation responses and errors carry the envelope, with no raw copy outside it;
  - the CLI off a terminal prints the envelope, refuses `answer` without `--yes`, and marks a `--yes` answer unconfirmed;
  - a response-shape test asserts that `rendered.markdown` and `rendered.text` appear only inside the envelope, and that the envelope carries the repository-qualified reference. Moving either outside turns it red;
  - an agenteval scenario in the captain-request channel passes a full response to a second session and scores a stripped envelope as a failure;
  - the agenteval channel contains its corpus.

## Decision

**Accepted 2026-12-02** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option C**, i.e. D1 to D6 as stated in the Recommendation, with reviewer-supplied errata (claude-fable-5-2 E1 to E7, gpt-6-astra F1 and F2) accepted by the Captain at ratification. An ask to the captain is a typed, server-identified `decision` or `action` record with typed blockers, explicit retirement predicates and one human answer recorded on the Web UI, the CLI or REST; the answer authorizes nothing; one server renderer produces the block. The Directions are not decided.

## Consequences

- **Gain.**
  - Every ask to the captain has an ID, a state, typed blockers and one recorded reply.
  - Requests retire on the predicates the raiser states, and a raiser's duplicates collapse.
  - The captain reads one list, with crew escalations listed beside the requests, on the Web UI, the CLI or MCP.
  - The block the fleet already uses becomes the product's rendering.
- **Cost.**
  - A `captain_requests` table and migration under forced row-level security, rebuildable from the chain.
  - Five audit categories.
  - A request schema.
  - REST routes and an OpenAPI section.
  - An MCP tool and a CLI command.
  - Two Needs You kinds.
  - A renderer package with golden files.
  - A prompt-package envelope, an agenteval channel and a compliance row.
  - A retirement evaluator, hooked to run, campaign and merge-evidence transitions, plus a sweep.
- **Auth change.** The PR carries:
  - the token-impact inventory (`docs/agents/change-checklists.md`);
  - the migration path;
  - the safe-to-ship statement.

  The routes are additive, and no existing scope widens.
- **Defaults.** The owning package README documents the numeric defaults: the field bounds, the option count, the per-subject cap, the stale age (7 days to start), the `expires_at` horizon, the ledger window, the `wait` bound and the sweep interval.
- **Dependencies.**
  - #5927 is not a prerequisite for D1 to D6. D5's escalation references point at the verb it fixes.
  - #5769 stands.
- **Unchanged.**
  - ADR-081's types, roles, anchors, rulings and surfaces.
  - ADR-082's digest.
  - ADR-083's captain record and approvals.
  - ADR-148's tiers.
  - ADR-151's grant and D10.
  - Every existing Needs You kind.
- **Record metadata.** amends: ["ADR-019"]; supersedes: []; applies_to: []

**Risks and residuals.**
- **Agent-drivable answers.** An agent that holds the captain's CLI login, or a human-bound bearer, can answer or dismiss.
  - Neither act authorizes anything (D3).
  - Both record the credential kind, and a non-session answer is flagged.
  - Stronger answers are Direction (d).
- **Chat answers.** A captain who answers in chat directs the raiser's work, but the record shows a withdrawal `answered_elsewhere`, not an answer. The recorded answer comes only from a channel.
- **Labels.** A session can claim any permitted `seat_label`. It is displayed as self-declared, beside the authenticated subject.
- **Volume.** The cap and same-subject collapse bound volume per raiser. Nothing bounds the number of distinct topics within the cap.
- **ID collision.** `D<n>` and `A<n>` also read as ADR decision and amendment labels. IDs always render with their kind word.
- **No push.** Until Direction (h), a new request reaches the captain only through the list and the raiser's own session.
- **Displayed blocks.** Another agent may read an agent's output, so a block displayed for a human can reach it without the envelope. It confers nothing: a consumer acts only after re-reading the request by its repository-qualified reference (D6), and that read returns the envelope.
- **ID gaps.** IDs come from one counter per account. A caller who sees only some of the account's repositories can infer from gaps that requests exist elsewhere. No content, repository or state is disclosed.
