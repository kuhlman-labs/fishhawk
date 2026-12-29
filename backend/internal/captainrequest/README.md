# captainrequest

The chain-authoritative store for [ADR-159](../../../docs/adr/159-captain-requests.md) captain requests: typed asks (a `decision` or an `action`) addressed to a repository's captain, each with a server-assigned ID, a state, typed blockers, retirement predicates and one reply, and their retirement evaluator. Epic E119; this package is #5933 and #5935, plus the mixed list of #5934 and #5937.

## Boundary

- **In this package:** the record and its validation (D1); the audit-chain categories, the derived `captain_requests` projection and its rebuild (D1 storage); the Desk; and the retirement evaluator (D4). The Desk raises with ID allocation, collapse, topic, cap, supersession and the "already met" refusal (D1, D2's cap, D4), and runs the terminal transitions: answer, withdraw, dismiss and the `Retire` primitive (D3, D4). `Desk.List` and `SortListed` (`list.go`) are the D5 listing and order (§ Listing). The evaluator (`evaluate.go`) owns the predicate sources, the run, merge-evidence and campaign hooks, the post-commit `request_closed` cascade, the bounded sweep and the display-only `Stale` helper.
- **Also in this package (#5936, ADR-159 D6):** the renderer (`render.go`) and the agent-facing response contract (`envelope.go`: `AgentView`, `LedgerView`, `ContainAuditPayload`). The `CAPTAIN REQUEST` envelope writer itself is `prompt.RenderCaptainRequest` in `backend/internal/prompt`.
- **Not in this package:** routes and authorization, the hook wiring in `run`, `campaign`, `server` and fishhawkd (#5935), the MCP tools (#5938), the CLI (#5939) and the Web UI (#5940).
- **Production callers:** the captain-request routes in `backend/internal/server/captain_request*.go` (#5934), and fishhawkd's evaluator wiring and sweeper (#5935). Every agent-facing consumer of those routes reads a request only through `View` / `Ledger` (§ Agent-facing responses).
- **One Desk per process.** `NewEvaluator` installs the cascade observer on the Desk it is given. fishhawkd builds ONE Desk (`captainRequestDesk`) and the Evaluator on it; the routes (#5934) must reuse that Desk, because a second Desk without an Evaluator fires no cascade (the sweep still repairs within one interval).
- **No authority.** An answer is an instruction to the raiser within the raiser's existing authority (ADR-159 D3). The schema declares no authority vocabulary, and `schema_test.go` walks it.
- **No authorization in the store.** The store performs NO authorization for `Answer`, `Dismiss` or `Retire`. Callers (#5934) must refuse agent, run-bound, seat and dispatcher subjects, and must derive `NotSittingCaptain`, `Confirmed` and `CredentialKind` server-side. `Withdraw`'s raiser check is the only identity check inside the package.

## Files

| File | Holds |
|---|---|
| `captainrequest.go` | kinds, IDs, states, the body types, sentinels and wire codes, `Limits` and `DefaultLimits` |
| `validate.go` | `ParseRaise`, `ValidateRaise`, `ValidateAnswer`, `ValidateClose` and the text rules |
| [`docs/store.md`](docs/store.md) | chain categories, payloads, the projection, rebuild and the migration path |
| [`docs/terminal.md`](docs/terminal.md) | the terminal transitions, the request lock, `Retire`'s `Recheck` contract |
| [`docs/raise.md`](docs/raise.md) | the raise order, the lock order, collapse, topic, cap and supersession |
| `predicates.go` | one read-only source per D4 predicate, shared by the raise, the hooks, the sweep and `Recheck` |
| [`docs/evaluate.md`](docs/evaluate.md) | the evaluator: hooks, evidence, the cascade order, the sweep bound and cursor, revival, stale |
| `render.go`, [`docs/render.md`](docs/render.md) | the D6 renderer: block, expanded view and Open ledger, both forms, the escaping rules and the golden files |
| `envelope.go` | `AgentView`, `LedgerView` and `ContainAuditPayload`: the agent-facing response contract (§ Agent-facing responses) |
| `list.go`, `escalations.go` | `Desk.List`, `readEscalations` and `SortListed` implement the D5 listing and total order (§ Listing) |

The canonical raise schema is [`docs/spec/captain-request-v1.schema.json`](../../../docs/spec/captain-request-v1.schema.json), with its field reference in [`captain-request-v1.md`](../../../docs/spec/captain-request-v1.md). It has no embedded mirror. `ParseRaise` is the runtime enforcement, and `schema_test.go` reads the canonical file to pin closure, the absence of authority vocabulary, field and enum parity with the Go types, and the default bounds.

## The record

- **Kinds:** `decision` (ID `D<n>`) and `action` (ID `A<n>`). One counter per account and kind; an ID is never reused. `ParseID` takes the letter in either case and a positive number with no leading zero and at most 18 digits. The block displays an ID with its kind word and its repository. For a valid repository, `QualifiedRef` gives `owner/name D7`.
- **States:** `open` moves to exactly one terminal state: `answered` (decision), `done` or `declined` (action), `withdrawn`, `dismissed`, or `retired`. A terminal request never reopens.
- **Options** are keyed `A`, `B`, … by the server in body order (`KeyedOptions`). A body-supplied key is an unknown member.

## Parsing a raise

`ParseRaise` runs in this order, and each refusal is final:

1. The raw body must be valid UTF-8 (`ErrInvalid`). Decoding would otherwise turn an invalid byte into U+FFFD, which no text rule refuses.
2. A token walk refuses a repeated member name at any depth (`ErrDuplicateMember`, inside `ErrInvalid`). It compares member names EXACTLY against the names declared at that level (`raiseShape`, derived from the Go json tags) and records any other name as unknown. `encoding/json` matches names case-insensitively, so without this `"Question"` beside `"question"` would pass the walk, the presence check and the `id` probe and decode last-wins.
3. The root must be one JSON object, with nothing after it. A root member whose name case-folds to `id` (`id`, `ID`, `Id`) is `ErrIDNotSettable`.
4. A `null` or `""` member anywhere is `ErrInvalid`, because the typed decode would read it as absent.
5. A member name the walk recorded as undeclared, a case variant included, is `ErrInvalid` (rule `malformed`), as the schema's `additionalProperties: false` refuses it.
6. A member the kind forbids is refused by presence: a decision names no `step` or `command`, and an action names no `question` or `options`.
7. A strict decode refuses unknown members at every level, as a backstop.
8. `ValidateRaise` applies the field rules. Request references and `supersedes` come back in canonical form (`d7` becomes `D7`).

A `FieldError`'s `Field` is built only from declared member names and array indices. An undeclared name is untrusted text: its value is skipped unwalked, and its refusal names no field, so neither the duplicate nor the empty refusal can echo it.

`ValidateRaise` is pure. The raise resolves references in the request's account and repository, refuses store-owned predicates that already hold, and checks the `expires_at` horizon (`Limits.ExpiresWithinHorizon`) in its transaction.

### Text rules (ADR-159 D1)

Every raiser-supplied single-line field refuses invalid UTF-8, line breaks (`\n`, `\r`, U+0085, U+2028, U+2029), every other Unicode `Cc` control character (tab included), the backtick, every Unicode `Cf` format character (the bidirectional controls and zero-width characters among them), and the reserved glyphs U+2691 and U+25B6. The single-line fields are `question`, `step`, option labels, `command`, `topic`, `seat_label` and every reference. `detail` may contain `\n` and nothing else from that list. The same rules apply to answer `other` text, answer reasons and close notes. A `FieldError` names the field and the rule, and never echoes the value.

| Rule | Field | Source |
|---|---|---|
| the backtick | every single-line field | D1; D6 relies on it, because the command code span carries its bytes unchanged |
| `delimiter_run`: three or more consecutive `<`, or three or more consecutive `>` | `command` only | **D6-derived** (#5936), by analogy with the backtick rule: the `CAPTAIN REQUEST` envelope neutralizes every such run, so a raise-valid command carrying one would reach the captain altered. `<<` (heredoc) and `>>` (append) pass. Other fields keep D1's rules and are delimiter-neutralized inside the envelope instead. Recorded in [`captain-request-v1.md`](../../../docs/spec/captain-request-v1.md)'s Go-only list, not in the JSON schema. |

**Residual:** invisible characters outside `Cc` and `Cf`, such as U+3164 or the variation selectors in `Mn`, are not refused. They are not a D1 class.

### Seat label (ADR-159 D1)

After trimming, a label is refused when it contains any `crewmessage.AllRoles` name, `captain` or `system`. Containment is checked case-folded, with `strings.EqualFold` over rune windows, so mixed case and substrings are refused. Containment is literal, because ADR-159 D6's golden example admits `C10 first officer`. Two residuals are accepted, since the label is displayed as self-declared and confers nothing:

- **Spelling:** `first officer` and `First-Officer` pass, while `first_officer` is refused. The role name is `first_officer`.
- **Homoglyphs:** a Cyrillic `а`, or U+0130, defeats the comparison. Simple case folding is not confusable detection.

### Replies and closes (ADR-159 D3, D4)

`ValidateAnswer(kind, optionCount, in)` returns the normalized answer: an option key upper-cased, or a word lower-cased.

- **Decision:** an option key, or `other` with text, plus an optional reason.
- **Action:** `done` with an optional reason, or `declined` with a required reason.

`AnswerInput.State` gives the terminal state. `ValidateClose(reason, note)` takes a reason from `moot`, `duplicate`, `answered_elsewhere` and `misaddressed`, and a required note. ADR-159 says "a short note"; this package reads that as required. No answer or close body parser ships here: the routes in #5934 own the wire forms and must check raw UTF-8 first, as `ParseRaise` does.

## Agent-facing responses (ADR-159 D6)

`envelope.go` is the contract every agent-reachable surface that names a request must use (#5934 routes, #5938 MCP tools, #5939 CLI):

- **`AgentView`** (`View(r, expanded, now, limits)`) carries the server-assigned `id`, `kind`, `state`, `stale` (an open request older than `StaleAge`, omitted when false), `raised_at` and `closed_at` when closed. Text from a raiser or captain reaches the agent only through `rendered.markdown` and `rendered.text`. Each is a whole `prompt.RenderCaptainRequest(reference, form)` envelope with a heading, framing, a writer-owned attribution line and the rendered form between column-0 delimiters.
  - `View` checks the repository once against the raise grammar. For a valid path (including nested paths up to 255 bytes), it sets `repository` and builds `reference` (`QualifiedRef`) from that value and the typed ID. Both envelopes use `Captain request · <reference>`.
  - For a malformed or empty repository, both fields stay empty and both JSON keys are absent. Each attribution reads `Captain request · unresolved reference`. The original record still renders inside each envelope, and the other metadata is unchanged. See [rendering](docs/render.md) for header and option boundaries.
- **`LedgerView`** (`Ledger(repository, open, closed)`) is the Open ledger the same way, each form inside `prompt.RenderCaptainRequestLedger`, attributed `Captain request ledger · <repository>`.
- **`ContainAuditPayload(payload)`** rewrites a stored `captain_request_*` audit payload for an agent-reachable read as `{repository, kind, number, id, reference, captain_request}`. `captain_request` is the WHOLE stored payload inside the envelope. The reference members are emitted only when the payload decodes to a valid `PayloadRef` whose repository matches the raise grammar, and `id` and `reference` are derived from `kind` and `number`, never copied. It is total over the five categories and over malformed payloads, and it fails closed: a payload that names no valid reference yields only the envelope, attributed `unresolved reference`. `GET /v0/audit` applies it for every caller holding `read:audit`; a caller without it sees no `captain_request_*` entry (`backend/internal/server/docs/crew.md` § Captain-request audit containment).

Rules for the callers:

1. Every bearer or MCP read, list, mutation response and error that names a request returns an `AgentView`, a `LedgerView`, or only the reference. An error body names only the reference or carries an `AgentView`.
2. Structured text fields may be served only to Web UI session callers (#5940).
3. A copied block confers nothing. An agent re-reads a request by its repository-qualified reference before acting on it, and relays the whole response or the reference, never the text inside the envelope.
4. A raise-valid command is byte-identical inside the code span of both delivered forms, because raise refuses the backtick and the delimiter run (`TestView_CommandBytesPreservedThroughEnvelope`).

**The export refuses agents.** `GET /v0/audit/export` and `.csv` (`read:audit-export`) return these payloads raw, so both refuse every agent identity with 403 `audit_export_requires_human` before the scope check and any read (#6009, Captain ruling D25 A); a human token or session keeps the complete chain. **Residual:** ADR-040's: an agent session presenting a human operator's token is treated as that human.

## Listing (ADR-159 D5)

`Desk.List(ctx, ListParams)` returns a `ListResult` from one read-only transaction scoped to `ListParams.Account`. Its `Items` contain folded requests in raised-sequence order followed by escalation references. Each `Listed` has exactly one of `Request` and `Escalation` set. `AsOf` is `ListParams.Now` or one sample of the Desk clock for membership, request staleness and reference ages. An error returns the zero result. The read writes nothing and retires nothing.

1. **Tenant-scoped.** `Account` is the readers' tri-state without `AnyAccount`: a nil `Account` lists only untenanted entries, and a set one lists that account's. `List` never sets `ListFilter.AnyAccount`, because the runtime role bypasses row-level security (`postgres/tenant.go`).
2. **Candidates without state.** `Store.List` reads candidates with the account, repository, kind and raiser filters, and NO state filter and no limit. The projection is an index; state is never read from it.
3. **Visibility before the cap.** `Visible(ctx, repository)` is required (a nil one is refused) and is called once per distinct candidate repository. A denied repository's candidates are dropped before anything is counted, folded or sorted, so hidden requests cannot shape the result or reach `ErrListTooBroad`. A `Visible` error is returned wrapped, never read as allow or deny.
4. **Chain re-check.** Only visible repositories with request candidates need a request chain fold. A candidate takes its FOLDED request; the raiser filter is re-checked against the raised entry's actor and the state filter applies only to the folded state. A candidate absent from the fold is dropped.
5. **State words.** A `State`, `closed` (every terminal state) or `all`; `""` selects `open`, D5's default. Anything else, and an unknown kind, is `ErrInvalid`.
6. **Cap.** More than `Limits.ListScanMax` visible, state-matching requests is `ErrListTooBroad` (`captain_request_list_too_broad`); the caller narrows by repository, kind, raiser or state. A non-positive `ListScanMax` selects the default.
7. **Open blocks** (D5 Order, key 1). A run or campaign block counts when its row, read in the request's account AND repository, is in a known non-terminal state (`runStateTerminal`, `campaignStateTerminal`). A request block counts when the referenced request folds open in the same repository. Issue and pull-request blocks never count. A missing, unparseable, out-of-scope or unknown-state reference does not count.
8. **Stale** is `Request.Stale(now, StaleAge)`: display only (D4).

**Escalation references.** `readEscalations` reads captain-addressed root escalations from `crew_message_sent` on the account's global or run chain. The list excludes entries with an explicit `thread_root_sequence: null` from roots, while the escalation pager treats null as an absent key and the supported writer never emits null. A matching accepted or rejected disposition on that same chain rules out the send in every state. The disposition must name the send's own integer sequence. The projection, paging events, deadlines, replies and exhausted non-escalation threads do not decide membership.

A run anchor must match the chain and resolve to a repository in the same account. A global anchor needs a repository (nested paths allowed) or an exact `owner/name#<positive decimal int64>` issue reference. The repository filter and the same cached visibility decision apply to both sources before counts or limits. Unsupported anchors contribute nothing. The list exposes only the sequence, sender role, validated anchor and whole seconds since send, floored at zero. Crew text and rulings stay on the crew routes.

An unruled root stays open until it has expired and either its run is known terminal or, without a run, more than `StaleAge` has passed since its first expiry. A known live run counts as one open block. An unknown state counts as zero blocks and does not establish terminality. `open`, `closed` and `all` select unresolved, historical or both sets. `ClosedEscalationCount` counts all visible historical roots before selection and truncation. A kind, raiser or individual terminal state excludes escalations, so the count is zero and `EscalationsTruncated` is false.

**Ranking and limits.** `SortListed` orders by open blocks descending, exact raise or send time ascending, source (`captain_request` before `crew_escalation`), then request kind word and numeric ID or numeric send sequence. Only when visible, state-matching references exceed `EscalationListMax` does the Desk rank them and retain the first `EscalationListMax`, setting `EscalationsTruncated`. This consumes no request slots. The route sorts and pages the combined result once with `ListPageDefault` and `ListPageMax`.

**Residuals.**

- (a) **Scan cost.** The bounds limit results. Reading candidates, scanning account audit history and folding visible request repositories can still cost more (#6064). The read makes one visibility decision per distinct candidate repository across both sources, including denials.
- **Current validation.** A stored send that no longer passes the current message validation is not listed.
- **Closed requests.** Once one repository's closed request history exceeds `ListScanMax`, `state=closed` and `state=all` answer 422 until narrowed (#6064).
- **No projection row.** A chain request with no projection row is invisible to listing until `Rebuild`. The Desk projects in the append transaction, so this needs out-of-band corruption.
- (b) **Run-bound audit reads.** Callers without `read:audit` (anonymous, or a bearer lacking it) see no `captain_request_*` entry in `GET /v0/audit`, `captain_request_refused` included. Callers holding it, run-bound included, see the enveloped entries of their account plus untenanted ones, and an untenanted caller is not account-filtered. So run-bound tokens, though refused on the captain-request routes, can read their account's enveloped entries, including other repositories and runs and the run IDs named in `blocks` and `retire_when` (K3: no withhold beyond the `read:audit` check is stacked on the containment). A `captain_request_refused` row's `actor_subject` names the refused identity, which for a run-bound token is another run's id; the payload carries none. The envelope covers injection, not confidentiality. INTERIM pending the ADR-106 amendment (K8).
- (c) **Refusal volume.** `captain_request_refused` rows are not deduplicated: each repeated refused call appends one, beside #6010.

## Errors

| Sentinel | Code (`Code(err)`) |
|---|---|
| `ErrInvalid` (`*FieldError{Field, Rule}`) | `captain_request_invalid` |
| `ErrIDNotSettable` | `captain_request_id_not_settable` |
| `ErrNotFound` | `captain_request_not_found` |
| `ErrClosed` | `captain_request_closed` |
| `ErrCapReached` | `captain_request_cap_reached` |
| `ErrTopicOpen` | `captain_request_topic_open` |
| `ErrNotRaiser` | `captain_request_not_raiser` |
| `ErrPredicateMet` | `captain_request_predicate_met` |
| `ErrReferenceNotFound` | `captain_request_reference_not_found` |
| `ErrDuplicateID` (rebuild only) | `captain_request_duplicate_id` |
| `ErrListTooBroad` | `captain_request_list_too_broad` |

`ErrNotFound` covers both an unknown ID and an ID whose repository differs from the qualifier, with the same refusal for each (ADR-159 D5).

## Defaults

ADR-159 delegates these numbers to this README. D1 says "the bounds are defaults documented in the owning package's README", and Consequences, Defaults lists what that covers. The values are implementation choices, not ADR text. `DefaultLimits` returns them, `TestDefaultLimits` pins them, and `TestSchema_BoundsMatchDefaultLimits` keeps the schema's bounds equal to them. Lengths are in runes (Unicode code points).

| Limit | Default | ADR-159 clause |
|---|---|---|
| `LineMax`: `question`, `step`, `command` | 500 runes | D1 Fields: one line; Consequences, Defaults: field bounds |
| `OptionLabelMax` | 200 runes | D1 Fields, options: one-line label |
| options count | 2 to `OptionsMax` = 6 | D1 Fields: at least 2, up to the README bound; Consequences, Defaults: option count |
| `DetailMax`, `DetailLinesMax` | 4000 runes, 60 lines | D1 Fields, detail; Consequences, Defaults: field bounds |
| `TopicMax` | 64 runes | D1 Fields: a short raiser key |
| `SeatLabelMax` | 40 runes | D1 Fields: a short self-declared name |
| `ReasonMax`: answer reason, `other` text, close note | 500 runes | D3 form; D4 "a short note" |
| `BlocksMax` | 16 | D1 Fields, blocks; Consequences, Defaults: field bounds |
| `RetireWhenMax` | 8 | D1 Fields, retire_when; Consequences, Defaults: field bounds |
| repository | 3–255 bytes | crew-message-v1's `anchor.repository` grammar (fixed, not a `Limits` field) |
| `Cap`: open requests per subject per repository | 10 | D2 Bound; Consequences, Defaults: per-subject cap |
| `StaleAge` | 7 days | D4 "7 days to start"; Consequences, Defaults: stale age |
| `ExpiresHorizon` | 30 days | D4 `expires_at` bounded horizon; Consequences, Defaults |
| `LedgerWindow`: recently closed IDs in the Open ledger | 5 | D6 ledger; Consequences, Defaults: ledger window |
| `WaitMax`: long-poll `wait` bound | 60 s | D3 delivery, D5 read; Consequences, Defaults: wait bound |
| `SweepInterval` | 5 min | D4 bounded periodic sweep; Consequences, Defaults: sweep interval |
| `RecheckTimeout`: the deadline on a `Retire` `Recheck` | 5 s | D4 "re-reads the predicate's source under the request lock"; an expiry retires nothing |
| `SweepBatch`: open requests one sweep examines | 200 | D4 bounded periodic sweep; the latency bound is ceil(open-with-predicates / `SweepBatch`) × `SweepInterval` |
| `HookTimeout`: one evaluator hook's total deadline, cascade included; also each sweep `Retire` call's deadline | 2 s | D4 Evaluation; bounds the latency a hook adds to a transition caller, and how long a held request lock can stall a sweep |
| `ListScanMax`: visible, state-matching requests one list may return (injectable through `Options.Limits`) | 2000 | D5 "Pagination is bounded"; bounds the result, not the scan (§ Listing) |
| `EscalationListMax`: visible, state-matching escalation references retained before paging | 2000 | D5 independent reference limit (§ Listing) |
| `ListPageDefault`: list page size when `limit` is absent | 50 | D5 "Pagination is bounded" (a constant, not a `Limits` field) |
| `ListPageMax`: largest list `limit` accepted | 200 | D5 "Pagination is bounded" (a constant, not a `Limits` field) |

`StaleAge` is consumed by `Desk.List` and `View`, `LedgerWindow` by `Ledger` (#5936), `WaitMax` by the read route's bounded `wait` (#5934), and `ListScanMax` and `EscalationListMax` by `Desk.List`, which replaces each non-positive bound with its own default; `SweepInterval`, `SweepBatch` and `HookTimeout` by the evaluator, which replaces each non-positive one with its default (`NewDesk` defaults `Limits` only when the whole struct is zero; [`docs/evaluate.md`](docs/evaluate.md)). They are documented here so one place owns every number.

## Controls

The table lists each control, its test and the mutation used to check it. The PR's counterfactual record lists the runs. The store, Desk, raise and evaluator controls are in the `docs/` files above; the evaluator's table in [`docs/evaluate.md`](docs/evaluate.md) also carries the observed outcomes for `install.go` (`TestInstallRetirementHooks_EndToEnd`), the server merge-evidence notify sites (`TestMergeEvidenceAppend_NotifiesCaptainRequestRetirer`) and the fishhawkd wiring pin (`TestServeGo_WiresCaptainRequestRetirement`).

| Control | Test | Mutation that turns it red |
|---|---|---|
| raw UTF-8 check | `TestParseRaise_RefusesMalformedUTF8Bytes` | drop `utf8.Valid` in `ParseRaise` |
| root `id` probe | `TestParseRaise_RefusesBodyNamingID`, `TestParseRaise_RefusesCaseVariantMemberNames` | the probe never fires (the strict decode then returns plain `ErrInvalid`); compare `id` exactly (`ID` then reads as unknown) |
| duplicate-member walk | `TestParseRaise_RefusesDuplicateMembers` | ignore a repeated name |
| walk depth bound | `TestParseRaise_RefusesTooDeepDocument` | drop the depth check |
| null and empty members | `TestParseRaise_RefusesNullAndEmptyMembers` | `recordEmpty` records nothing |
| one root object, nothing after it | `TestParseRaise_RefusesTrailingData`, `TestParseRaise_RefusesNonObjectAndMalformed` | decode the root with a streaming decoder; drop the nil-root check |
| unknown members | `TestParseRaise_RefusesUnknownField` | treat every name as declared in the walk (the backstop then refuses with `json: unknown field`, not `errUnknownMember`); dropping `DisallowUnknownFields` alone stays green, because the walk refuses first |
| exact member names | `TestParseRaise_RefusesCaseVariantMemberNames`, `TestSchema_FixturesValidate` | look names up case-folded: `Question` beside `question`, `Options` on an action, `Kind` beside `kind` and an all-capitalised body are accepted; never report the recorded unknown name |
| no member-name echo | `TestParseRaise_FieldErrorNeverEchoesMemberName` | treat every name as declared: the duplicate and empty refusals carry the raw name (newline, backtick) in `Field` and `Error()` |
| cross-kind (value and presence) | `TestParseRaise_CrossKindFields` | delete the `ValidateRaise` branches; empty `checkKindPresence` |
| each text class | `TestValidateText_RefusesEachClass` | delete one `checkText` branch, or the `checkText` call on a reference |
| detail admits LF | `TestValidateText_DetailAllowsNewline` | refuse LF in detail |
| every bound | `TestParseRaise_BoundsAtLimitAndOneOver` | `>` to `>=`, a rune count to `len`, or delete the check |
| exactly one recommended | `TestParseRaise_RecommendedExactlyOne` | delete the count check |
| seat_label reserved words | `TestValidateSeatLabel_RefusesReservedWords` | compare without folding; skip `AllRoles` |
| reference grammar | `TestParseRaise_ReferenceGrammar`, `TestParseID` | make any one branch permissive |
| canonical IDs | `TestParseRaise_CanonicalizesRequestRefs` | skip `canonicalize` |
| answer forms | `TestValidateAnswer_Forms` | relax other-text, declined-reason, the option-count bound, or a not-allowed text |
| close reason and note | `TestValidateClose_ReasonSetAndNote` | accept any reason; make the note optional |
| `expires_at` horizon | `TestLimits_ExpiresWithinHorizon` | return true |
| `Stale` strictly after `StaleAge`, open only | `TestEvaluator_BlocksOnlyStaysOpenAndBecomesStale` | `>` to `>=` |
| `SweepBatch`, `HookTimeout` defaults | `TestDefaultLimits` | drift a default |
| schema closed, no authority vocabulary, parity, bounds, enums | `TestSchema_*` | open one object; add an `approval` property; add a Go field; drift a bound or an enum |
| command delimiter run (D6-derived) | `TestParseRaise_RefusesCommandDelimiterRun` | delete the `hasDelimiterRun` check |
| rendered forms only inside the envelope | `TestView_RenderedFormsOnlyInsideEnvelope` | `View` returns the bare renderer form (every probe lands outside a span); `View` passes `""` as the reference (the attribution names `unresolved reference`); `Ledger` attributes another repository |
| `AgentView` repository and reference | `TestView_RepositoryGrammar` | skipping valid repositories loses nested and 255-byte paths. Accepting malformed ones exposes a one-part name, newline, empty or 256-byte path through metadata or attribution |
| malformed repository fallback | `TestView_RepositoryGrammar` | remove either `omitempty` to emit an empty key, or pass an unchecked reference to either form to expose the probe above BEGIN |
| delimiter payloads stay inside | `TestView_DelimiterPayloadsStayInside` | covered by the prompt envelope's neutralization (`backend/internal/prompt`) |
| command bytes through the envelope | `TestView_CommandBytesPreservedThroughEnvelope` | the envelope writer also defangs `<<` pairs |
| stale, `closed_at`, nil request | `TestView_StaleClosedAtAndNil` | drop `Open()` from stale; `>` to `>=`; never set `ClosedAt`; drop the nil guard (panic) |
| audit payload containment | `TestContainAuditPayload_EveryCategory` | return the payload unchanged; copy the payload's own `id` |
| malformed payload fails closed | `TestContainAuditPayload_MalformedFailsClosed` | drop the repository-grammar check (newline, one-segment and too-long rows red); drop `valid()` (kind and number rows red) |
| list tenant scope (never `AnyAccount`) | `TestDeskList_TenantScoped` | list with `AnyAccount` |
| list state from the chain, raiser re-check, fold-absent drop | `TestDeskList_ChainAuthoritative` | push the state into `ListFilter.State`; drop the raiser re-check; list a row the fold lacks |
| list visibility before the cap; the cap at and one over | `TestDeskList_VisibilityBeforeCap` | skip no denied repository; `== scanMax-1`; delete the cap |
| list `ListScanMax` default | `TestDeskList_ScanMaxDefault` | delete the non-positive default |
| list requires `Visible`; a `Visible` error propagates | `TestDeskList_NilVisibleRefused`, `TestDeskList_VisibleErrorPropagated` | treat nil as allow-all; skip on error |
| list state and kind words; `""` is open | `TestDeskList_Filters` | skip either validation; default to `all` |
| open blocks per block kind | `TestDeskList_OpenBlocks` | count any run state; count not-found or unparseable; count a closed request; count issue or pull-request blocks |
| list stale | `TestDeskList_Stale` | drop `Stale` |
| D5 order, one key per case | `TestSortListed`, `TestSortListed_Mixed` | ignore source, truncate the send time or ignore numeric sequence |
| escalation roots, anchors and same-chain rulings | `TestDeskList_EscalationRoots`, `_EscalationAnchors`, `_EscalationPartitions`, `TestEscalationIssueRef` | drop a partition or accept a non-integer sequence |
| history and visibility | `TestDeskList_EscalationExpiry`, `_EscalationVisibilityBeforeCount`, `_EscalationFilters` | age from send, count denied history or repeat the visibility lookup |
| independent limits and observation time | `TestDeskList_EscalationLimitDefault`, server `TestCaptainRequestList_SeparateLimits` and `_SingleClock` | share or remove a limit, resample the clock or render at wall time |
| cross-layer: Desk to wire, and the stored payload | `TestView_FromDeskRaise_Contained` (pgtest) | bypass seat or option substitution to add a second attribution or a third option after a raise and read. Returning raw audit data exposes the stored probes |
