---
id: ADR-155
title: "First officer is the delegated driver's title; the read-only seat becomes the lookout"
status: accepted
date: 2026-11-29
issue: https://github.com/kuhlman-labs/fishhawk/issues/5738
supersedes: []
superseded_by: []
amends: ["ADR-080", "ADR-081", "ADR-089", "ADR-097", "ADR-099", "ADR-153"]
amended_by: ["ADR-168"]
applies_to: []
---

# ADR-155: First officer is the delegated driver's title; the read-only seat becomes the lookout

## Context

ADR-080 (#3693) defined **First officer** as "The operator agent (ADR-040)".

ADR-099 (#4331) moved the title. Its D1 says:
- the **operator** is the agent that drives runs and campaigns;
- the **first officer** is the structurally read-only seat of ADR-089 (#4149) and ADR-097 (#4299).

ADR-099 considered keeping ADR-080's meaning as its Option A, and rejected it because it contradicted ADR-089, ADR-097 and the captain's usage at the time. Its D2 reserves nautical titles for command and oversight and requires functional lowercase identifiers. ADR-153 (#5698) D2 kept "first officer: read-only" among the oversight titles and added the officer of the watch (ADR-151 (#5697)).

The usage has since reversed. The ratified record now uses the title in two senses, sometimes within one record:
- **The seat sense.** "First officer" names the read-only seat throughout ADR-089, ADR-097, ADR-100, ADR-101 (D8, the lease-scoped seat), ADR-103, ADR-148 (D8), ADR-149 (Direction (b)), ADR-151 and ADR-153 (D2). Seat uses also appear in ADR-084, ADR-090, ADR-092, ADR-110, ADR-117, ADR-125, ADR-128, ADR-129, ADR-130 and ADR-143.
- **The delegate sense.** Records also use it for the operator agent acting for the captain. Examples: "Drafted by the first officer … at the Captain's direction" (ADR-117, ADR-118, ADR-120 to ADR-122, ADR-125, ADR-126); "The text was recorded by the campaign-8 first officer" (ADR-104); "the first officer's constraint C3" (ADR-094 A2); "The first officer ruled on each at the gate" (ADR-112); "final text confirmed at merge by the first officer" (ADR-030, ADR-047).
- **Operator guidance uses the delegate sense:**
  - `docs/adr/README.md:15`: "A plan gate brings such a condition to the first officer BEFORE approval";
  - `docs/OPERATING_MODEL.md:285`: "the captain, or a delegated first officer";
  - `docs/agents/operations.md:45`: "the operator (the first officer during a campaign)".
- **Campaign driver sessions** name themselves "campaign N first officer".

The two senses name different authority. The delegate acts at gates within its run's delegation (ADR-040, ADR-097 D1). The seat cannot approve, dispatch or merge (ADR-089 D2). One title naming both is the defect ADR-099 set out to remove, back again. On a ship, the first officer carries out the captain's orders. A crew member who watches and reports, but does not steer, is a lookout.

The seat stays. ADR-151 rejected widening it into the watch (its Option B) and kept it unchanged. ADR-101 D8 relies on the lease-scoped seat for charter mode. It is built under `first_officer` spellings:
- the crew-message role (`backend/internal/crewmessage/crewmessage.go:141`), which ADR-097 D4 tells the operator to address;
- the routes `/v0/first-officer-seats` (`backend/internal/server/handlers.go:191-193`);
- the token subjects `first_officer/campaign/<uuid>` and `first_officer/run/<uuid>` (`backend/internal/server/first_officer_identity.go:21-22`);
- the concern provenance value and the CheckKey `first_officer:job:<id>` (`backend/internal/concern/concern.go:810`, `backend/internal/server/first_officer_gate.go:51`);
- the specialist-job requester seat (`backend/internal/specialistjob/specialistjob.go:101`);
- the `first_officer_*` error codes and audit categories (`backend/internal/audit/categories.go:660-662`).

Of these, only the crew-message role is an address a caller chooses by title. An agent told to "send it to the first officer" and addressing `first_officer` reaches the read-only seat, not the delegate.

## Options

- **A. Keep ADR-099, and correct the practice.** Sessions and operator guidance say "operator". The delegate-sense records stay verbatim and keep misleading readers, and the title drifts back, because the metaphor fits the delegate.
- **B. Move the title to the delegate, retitle the seat "lookout", add `lookout` as the seat's address, and freeze every other spelling (recommended).**
- **C. As B, but rename every `first_officer` spelling, with aliases.** The token subject, routes, error codes, audit categories, CheckKey and provenance gain a second spelling. That changes an authorization boundary and the v0 contract, puts two spellings in front of the seat's scope clamp and lifecycle, and buys no address safety: nobody addresses a token subject, a route or an error code by title.
- **D. Retire "operator" and use "first officer" everywhere.** "Operator" is the functional name in the API, the audit chain, tokens and ADR-040's role contract. It also names a human who drives Fishhawk directly. Rejected.

## Recommendation

**Option B.**

**D1. Titles (amends ADR-080's Vocabulary table and ADR-099 D1).** In the ADR-080 Vocabulary table, the First officer row, as ADR-099 D1 replaced it, is replaced, and a Lookout row is added. Every other row and its existing amendments are unchanged:

| Term | Meaning in Fishhawk |
|---|---|
| First officer | The crew title of an operator agent session that drives work for the captain (ADR-040). A title, not a role: it grants nothing. |
| Lookout | The structurally read-only crew seat that keeps a standing watch over a campaign or run and raises evidence-backed findings (ADR-089, ADR-097). |

- **Who is a first officer.** An operator agent session that drives a campaign, or runs the captain assigns to it directly, including a charter operator within its lease (ADR-101). The product's in-process campaign driver is not a first officer (`backend/internal/operatorrole/operatorrole.go:204-205`).
- **Operator** stays the functional role name in code, the API, the audit chain, tokens, ADR-040's role contract and product copy. "Delegation" keeps its ADR-040 meaning: what the workflow spec lets an operator agent decide.
- **Agents only.** A human who drives Fishhawk is an operator, never a first officer.
- **Not the officer of the watch.** The officer of the watch (ADR-151 (#5697)) is a distinct title. Coordinating other sessions' traffic is not what makes a session a first officer; "coordinator" stays informal (ADR-153 D2).
- **No structure.** The title creates no seat, session registry, uniqueness rule or succession rule, and no product check tests it.

**D2. A title grants nothing.**
- A first officer may do exactly what the same operator agent session could do without the title. The governing rules include, where applicable, its credential, delegation (ADR-040), charter limits (ADR-101) and the human-authority guards (ADR-148). This record adds no bound and removes none.
- The captain's instruction in the first officer's own session directs work inside those bounds. It widens none of them, authorizes no non-delegable act, and is not a recorded decision. A charter operator takes its work only as ADR-101 D6 admits. Only the Captain ratifies an ADR (ADR-113).
- Several first officers may serve at once. The title creates no rank between them, and none over the officer of the watch.

**D3. The lookout (amends ADR-089 in the seat's title only; D4 adds an address to its D7).** The read-only seat of ADR-089 is retitled **lookout**. Its behaviour is unchanged, including the scopes and withheld acts of ADR-089 D2, the standing watch of ADR-097 D3 to D5, blocking findings (ADR-089 D4), the attach and retire tiers (ADR-148 D8), and the lease-scoped seat (ADR-101 D8).

**D4. Identifiers (amends ADR-081's role vocabulary, and the seat's address in ADR-089 D7 and ADR-097 D4, only).**
- **The address.** The crew-message role gains `lookout`, an additive member within crew-message-v1 (`docs/spec/crew-message-v1.md:36`). `lookout` and `first_officer` are one role: addressing, inbox lookup, filtering and accounting treat them alike. `lookout` is the preferred address. `first_officer` stays accepted and is never reassigned to another role.
- **Recorded spelling.** `lookout` is an input spelling only. The server rewrites `recipient_role: lookout` to `first_officer` on every send path, replies included, after the duplicate-member check on the caller's raw bytes and before any validation result, responder lookup, error detail or hash reads the role. A message addressed to either spelling is therefore recorded with `recipient_role: first_officer`, and a read that filters on either spelling returns the same rows. For this seat, `recipient_role` remains `first_officer` in stored messages, derived rows, audit payloads and response projections, including the gate view and MCP results, until the Direction below is decided. Server-derived attribution keeps its existing spellings. Message prose, descriptions and retrieval URLs may contain `lookout`. This keeps a rollback safe: a server built before this change re-validates each sent entry against its own role enum when it rebuilds an inbox, and skips one it cannot parse (`backend/internal/crewmessage/rebuild.go:125-130`).
- **Sender role** is unchanged. It is derived from the token, and a body naming any other value, `lookout` included, is refused as today (`backend/internal/crewmessage/sender.go:76-80`).
- **Frozen spellings.** These keep `first_officer` and take no alias: the token subject prefix, the seat routes, the `first_officer_*` error codes and audit categories, the CheckKey prefix, the concern provenance value and the specialist-job requester seat. They are machine identifiers, not addresses. No second subject family exists, so the seat's scope clamp, classification, refusals and lifecycle are unchanged.
- **Server-derived fields stay server-derived:** sender role, provenance and requester seat. This creates no client-writable attribution field.
- **Stored values.** Rows already written are never rewritten.
- **Descriptions.** For as long as `first_officer` is accepted, every description of it says that it names the read-only lookout seat, never the delegated driver.
- **The delegate's identifiers** are unchanged: the specialist-job seat `operator`, the token family `operator-agent/` for ordinary operator agents, and ADR-101 D5's `operator-charter/<repo>/<lease-id>` credential for a charter operator. ADR-151 (#5697) decides an `operator` crew role and leaves its inbox's delivery contract to a Direction. Until both ship, no crew message can be addressed to a first officer. Guidance for reaching the driver names the operator contract (the run's gates and the captain's own session) and does not imply the inbox exists.
- **Checks.** Over REST and the MCP send and read tools, a message addressed to `lookout` and one addressed to `first_officer` reach the same inbox and are recorded alike, and a filter on either spelling returns the same rows. Every sent entry the new server writes, for either address spelling, parses against the crew-role enum as it stood before this change (a pinned fixture of the eight members at `docs/spec/crew-message-v1.md:36`), so a server built before this change rebuilds the same inbox from a chain written after it. The crew-role enum test pins both members.
- **Direction (not decided here).** Whether emitted values (the sender role, the requester seat) or any frozen spelling move to `lookout`. That needs an amendment naming the supported producer and consumer versions, the upgrade order and the rollback boundary.

**D5. Reading existing records.**
- Records are transcribed verbatim and are not edited. The rule applies to each use, not to each record.
- **The seat.** A use names the seat, now the lookout, when it describes the read-only seat, says "first-officer seat" or "lease-scoped first officer", uses the identifier `first_officer`, names a first-officer subject, finding, concern, job or trigger, says the first officer oversees, watches, recommends, halts the charter or is confined or unconfined, or cites ADR-089 or ADR-097 D3 to D5 for it. For example: the seat uses throughout ADR-089, ADR-097, ADR-100, ADR-101, ADR-103, ADR-148, ADR-149 and ADR-151, and the charter's First officer row until it changes. In ADR-101 and ADR-149 the "lease-scoped first officer" is always the seat, never the charter operator. ADR-110's "the first-officer seat (the overseer)" names the seat, which raises a finding and approves nothing.
- **The delegate.** A use that names an agent acting for the captain names the delegate: for example, who drafted, filed, proposed, recorded, ruled on, constrained, carried forward or confirmed something, or to whom a gate question is brought. A use that, read in its passage, meets no seat cue names the delegate.
- **The title itself.** A use that mentions the title or the ADR-080 table row (for example in ADR-153's Context and Relationships, and in ADR-130's Relationships), or quotes an older definition or a rejected option (ADR-099's Context and Option A), keeps the meaning its record gave it.
- **Context decides.** These cues are examples, not a keyword test: each use is read from its passage and its record. The rule changes no historical actor, authority or identifier, and no authority is inferred from the title.

**D6. The naming and product-copy rules (amends ADR-099 D2 and ADR-153 D2 and D3).**
- **Command title:** captain. Commodore is reserved.
- **Delegate title:** first officer. It is the one nautical title worn by a working role. It marks an operator agent session driving work for the captain. It is not a command title: a first officer commands no one and decides only what its delegation admits.
- **Oversight titles:** lookout (read-only) and officer of the watch (bounded traffic authority). Fleet watch is reserved.
- **Unchanged:** the framing nouns and the functional names of the working roles.
- **Identifiers.** The first officer has no identifier of its own; it uses the operator's. The lookout's own lowercase name is `lookout`, as `watch` is the watch's; today it exists only as the input address D4 adds. The `first_officer` spellings (D4's frozen spellings, and the crew-message role value the server records and emits) are legacy identifiers of the lookout, a stated exception to ADR-099 D2's rule that an identifier is the role's functional lowercase name. The exception lasts until an amendment under D4's Direction. The `docs/BRAND_FOUNDATIONS.md` identifier example becomes (`watch`, `security`, `upkeep`), followed by: "The lookout's identifiers are the legacy `first_officer` spellings, with `lookout` accepted as a crew-message address (ADR-155 D4)."
- **Product copy.** The driver is "operator". The lookout's surfaces use plain descriptions, such as "read-only oversight seat" and "findings". "First officer" and "lookout" are internal vocabulary, as the officer of the watch is. This replaces the first-officer entry of the `docs/BRAND_FOUNDATIONS.md` § Product vocabulary copy sentence, which ADR-153 D3 kept. The captain's entry is unchanged.

**D7. Where it lives.**
- **Rule for living documents.** Guidance, READMEs and `docs/ARCHITECTURE.md` §10 call the seat the lookout. Internal documentation that cites a frozen identifier says "the lookout seat (`first_officer` identifiers)". Runtime error-message prose, and Web UI and site narrative copy, follow D6's plain product descriptions, such as "the read-only oversight seat", while retaining frozen machine identifiers. Schema, OpenAPI and MCP reference descriptions are reference text, not product copy: they may name the lookout, as D4's Descriptions bullet requires. The places below are the known ones, not a closed list. Internal Go names (package, file and symbol names) are not contract; renaming them is an implementation choice and needs no amendment.
- `docs/BRAND_FOUNDATIONS.md` § Product vocabulary: D1, D3 and D6, including the identifier example sentence.
- `docs/MVP_SPEC.md` §1's crew sentence: the operator and the lookout.
- `docs/OPERATING_MODEL.md`: every seat-sense use, including the crew table, §1's naming sentence and §2's heading.
- D4's descriptions: the crew-message and specialist-job schemas and their `.md` companions and embedded mirrors, `docs/api/v0.openapi.yaml` and `docs/api/v0.md`, the MCP tool and result descriptions, `backend/internal/server/docs/` (`crew.md` and the other topics), and the crew-message, `firstofficer`, server, `apitoken`, `concern`, `specialistjob`, `mcpserver`, `mergequeue`, `hosthealth` and `opsmonitor` READMEs. Generated reference regions are regenerated, not hand-edited.
- `docs/adr/README.md`: one note pointing readers of older records to D5.
- Web UI and site copy that names the seat: plain descriptions, per D6.
- `.fishhawk/charter.md`'s crew table: the First officer row is retitled Lookout. This is the maintainer's own charter amendment, which the maintainer may make in the change that records this ADR.

## Decision

**Accepted 2026-11-29** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option B**, i.e. D1–D7 as stated in the Recommendation. "First officer" becomes the crew title of an operator agent session that drives work for the captain, and grants nothing. The read-only seat of ADR-089 is retitled the lookout, with its behaviour unchanged. The crew-message role accepts `lookout` as an address recorded as `first_officer`; every other `first_officer` spelling is frozen. "Operator" stays the functional name.

## Consequences

- One title per role again. The record names the delegate the way the crew already does, and the read-only seat gets a title that says it cannot steer.
- No authority moves. The one behaviour change is an added address value for an existing role.
- **Cost:** a small implementing issue under E85 (#4141): the crew-role member, the rewrite of a `lookout` address to the recorded spelling, the read-filter mapping, the checks in D4, and the descriptions in D7.
- **Residual:** `first_officer` stays a working address of the lookout, and stays on every frozen surface. A server built before the change refuses a `lookout` address, so a sender that must work across a rollback uses `first_officer`. A reader who takes it in the delegate sense reaches the wrong role. D4's descriptions are the defence, which is why they do not expire.
- **Record metadata.** amends: ["ADR-080", "ADR-081", "ADR-089", "ADR-097", "ADR-099", "ADR-153"]; supersedes: []; applies_to: []
