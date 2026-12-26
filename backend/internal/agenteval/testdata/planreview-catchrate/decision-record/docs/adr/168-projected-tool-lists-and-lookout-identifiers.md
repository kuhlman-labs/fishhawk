---
id: ADR-168
title: "MCP lists only the tools a caller may call, and the lookout's identifiers move to lookout"
status: accepted
date: 2026-12-11
issue: https://github.com/kuhlman-labs/fishhawk/issues/6224
supersedes: []
superseded_by: []
amends: ["ADR-155"]
applies_to: []
---

# ADR-168: MCP lists only the tools a caller may call, and the lookout's identifiers move to lookout

## Context

An agent offered about ninety tools, many of which its token would refuse, makes avoidable selection errors. The lookout seat (ADR-155) still answers to `first_officer` spellings. This record takes both out of ADR-164 (#6220).

**What exists (origin/main 1030d9c5b).**
- **`tools/list` is not projected.**
  - `registerTools` registers every tool in a fixed source order (`backend/internal/mcpserver/tools.go:336-485`).
  - `NewServer` registers all of them for every token, and records only whether the token is run-bound (`backend/internal/mcpserver/server.go:212-230`).
  - On `/mcp`, one server is built per request, bound to the caller's token (`backend/internal/server/mcproute.go:18-30`). The gate checks `tools/call` against `mcpToolScopes` and lets every other method through (`mcproute.go:695-703`; `backend/internal/server/mcpscopes.go:94-99`).
  - Stdio `fishhawk-mcp` holds only an opaque bearer. `mcpserver` cannot import the server package without an import cycle in its test binary (`mcproute.go:21-29`), so it cannot evaluate the gate itself.
- **The gate checks only the watch tool table and the scope map** (`backend/internal/server/mcproute.go:773-780`). Human-only and seat refusals run in REST handlers, which write the refusal audit rows. A refusal at the MCP precheck records nothing (`docs/adr/159-captain-requests.md:142`).
- **Other fences sit behind the call:**
  - the seat scope clamp (`backend/internal/firstofficer/seat.go:95-97`);
  - seat classification by prefix, so that "a malformed first_officer/ subject is still a seat" (`seat.go:59-65`);
  - the watch seat's route allow-list (ADR-151 D2, `docs/adr/151-officer-of-the-watch.md:111-113`).
- **One verb pair shares one authority.** `fishhawk_waive_concern` and `fishhawk_waive_concerns` have the same scope rule (`mcpscopes.go:346-347`).
- **ADR-155 D4** records `first_officer` as the lookout's role. It freezes the token subject prefix, seat routes, error codes, audit categories, CheckKey prefix, provenance and requester seat, with no alias (`docs/adr/155-first-officer-title-and-lookout-seat.md:79-81`). Moving them "needs an amendment naming the supported producer and consumer versions, the upgrade order and the rollback boundary" (`:87`).
  - The `lookout` input address D4 decided is not built: the role enum has no `lookout` (`backend/internal/crewmessage/crewmessage.go:151-162`; `docs/spec/crew-message-v1.md:37`).
  - An older server skips a sent entry it cannot parse when it rebuilds an inbox (`155-…:79`).
- **Readers of the old spelling.**
  - Attach, and post-issue convergence, list active tokens for one exact subject string, and attach refuses while one exists (`backend/internal/server/first_officer_seat.go:219-223`, `:265-282`, `:358-360`).
  - The specialist-job `requester_seat` enum is `operator` or `first_officer` (`backend/internal/specialistjob/schemas/specialist-job-v1.schema.json:41-44`). The seat's audit categories are `first_officer_*` (`backend/internal/audit/categories.go:796-798`).
  - ADR-117 D4 excludes `first_officer` provenance from reviewer metrics (`docs/adr/117-live-review-effectiveness.md:162`; `backend/internal/concern/concern.go:269-276`).

## Options

- **A. No change.** Agents keep seeing refused verbs, and the frozen spellings stay forever.
- **B. Projection only.** Project `tools/list` and keep ADR-155's freeze. The lookout keeps a legacy name that reads as the delegate's title.
- **C. Projection from one server read, plus a three-release identifier migration (recommended).**

## Recommendation

**Option C.**

**D1. One projection, computed by the gate.**
- **The read.** fishhawkd exposes one authenticated projection read (new). It lists the tools the caller's identity could call on some target, using the call gate's own predicate:
  - the scope rule;
  - the identity-kind fences: run-bound token, seat clamp and watch allow-list;
  - the refusal of human-only verbs to agent tokens.

  A tool refused only for some targets is listed. The projection grants nothing; enforcement stays at the call.
- **Consumers.**
  - `/mcp` consumes the projection in process.
  - Stdio `fishhawk-mcp` reads it over REST at session start.
  - Before it first answers `tools/list`, stdio retries the read for a short declared bound. If fishhawkd is still unreachable or unconfigured, stdio lists only the daemon-independent local verbs, such as `fishhawk_validate`, which runs in process (`backend/internal/mcpserver/validate_spec.go:105`). It refreshes the list, announcing the change with the protocol's tool-list-changed notification, once fishhawkd answers.
- **Test.** The tool-authorization table declares both scope and identity-kind rules for projection. Calls whose handlers record mandatory refusal audit rows still reach those handlers on `tools/call`. For each identity kind:
  - every listed tool succeeds past authorization for some target and action;
  - every unlisted tool is refused on `tools/call`, at the gate or the handler, except declared compatibility aliases, which stay callable and unlisted.
- **No new mode arguments.** New verbs with different authority or effect are not merged into one tool behind a mode argument. Existing multi-action tools (`fishhawk_captain`, `fishhawk_delegation_confirm`, `fishhawk_all_stop`, `fishhawk_digest`, `fishhawk_release_notes`, and ADR-159 D5's `fishhawk_captain_request` once built) are listed when any of their actions is callable by the caller. Splitting them is Direction (c).

**D2. The lookout's identifiers move to `lookout` (amends ADR-155 D4's Address, Recorded spelling, Frozen spellings, Checks and Direction bullets, and D6's Identifiers exception).**
The move covers every `first_officer` spelling that ADR-155 D4 lists, in three fishhawkd releases. The consumers are the MCP server, the CLI and the Web UI.

| Release | Accepts | Emits | Upgrade order | Rollback |
|---|---|---|---|---|
| **R1: accept** | Both spellings on input (crew address, built here; new alias `/v0/lookout-seats`; `lookout/` subject prefix; read filters) and in every stored and wire reader (the specialist-job `requester_seat` enum, concern provenance, `lookout_*` audit categories, consumer error codes) | `first_officer` | None | Safe: emission is unchanged |
| **R2: emit** | Both | `lookout` for new writes: recorded and sender role, requester seat, provenance, CheckKey prefix, error codes, audit categories and new seat tokens | fishhawkd and every consumer at R1 or later first | To R1, never below |
| **R3: remove** | `lookout`. `first_officer` input is refused with a typed error naming `lookout` | `lookout` | Only when no live seat holds a `first_officer/` token. A readiness check reports such seats | To R2 |

- **Rotation (R2, new).** Attach refuses a live seat, so moving one needs its own step. One call, authorized as an attach is, issues a `lookout/` token for the same anchor and revokes the `first_officer/` token. It is atomic and audited, and it leaves no gap in oversight.
- **Classification.**
  - From R1 onwards, including after R3 and on rollback to R1 or R2, both prefixes are restricted seat subjects. This covers malformed and retired spellings, which are clamped and refused, never treated as a human.
  - Both prefixes go through one parser to one seat identity.
  - A pre-R1 server would not classify `lookout/` as a seat, which is why rollback stops at R1.
  - From R1 onwards, attach, get, retire, rotation and post-issue token convergence query active tokens under both prefixes together, so an anchor holds at most one active seat token.
- **Permanent normalisation.** Internal classifiers, dedup keys (CheckKey) and ADR-117 D4's provenance exclusion treat `first_officer` and `lookout` as one value permanently, even after R3 refuses `first_officer` on input. Stored rows are never rewritten, and readers and chain verifiers keep decoding historical values. Old audit categories stay registered as historical.
- **Not an alpha exit gate.** R3 ships when no live seat holds a `first_officer/` token. It is not among ADR-163 (#6219) D1's responsibilities and does not block the first external user.
- **Dual input** lasts through R2. ADR-155 rejected a permanent second spelling in front of the clamp; R3 closes this window.
- **Checks.** At each release, a run and a campaign whose seat attached under the old spelling still resolve to the same seat, inbox and provenance. ADR-155 D4's pre-change enum fixture governs R1 writes only. Before R2 emits, every supported R1 reader decodes and rebuilds all R2 spellings, including after a rollback.

### Directions (out of scope here; require an amendment)
- **(a) Folding duplicates.** For example, `fishhawk_waive_concern` into `fishhawk_waive_concerns`. A fold is decided only if fresh operators make fewer selection errors and still understand what the verb does before acting, as ADR-163 (#6219) D2's walks measure.
- **(b) Projecting by run state,** for example hiding a recovery verb until its failure is present. `tools/list` is per session, not per run.
- **(c) Splitting existing multi-action tools.**

## Decision

**Accepted 2026-12-11** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver and hashes in the ratification comment). The Recommendation's D1 to D2 are adopted as written. The Directions are not decided.

## Consequences

- **Positive.** An agent sees only verbs it can use, on either transport. The lookout ends up with one spelling.
- **Cost.**
  - The projection read and a stdio refresh path.
  - Seat rotation.
  - Three ordered releases with consumer upgrades between R1 and R2.
- **Residual.**
  - Historical rows keep `first_officer` forever, so classifiers carry the normalisation forever.
  - A client that ignores the tool-list-changed notification keeps the local-only list until it reconnects.
- **Frozen evaluation tree.** ADR-155 is pinned in agenteval's frozen decision-record tree (`backend/internal/agenteval/testdata/planreview-catchrate/decision-record/docs/adr/155-first-officer-title-and-lookout-seat.md`). Recording this amendment changes its bytes, so if a corpus case includes it, ADR-113 D4's selection-equivalence tripwire fails (`docs/adr/113-forge-verified-adr-ratification.md:210-211`) and the record change re-pins the fixture.
- **Relationships.**
  - Amends ADR-155 (D2).
  - D1 mirrors the fences of ADR-089 and ADR-151 and does not replace them.
  - ADR-164 (#6220) decides receipts and the situation read.
- **Record metadata.** amends: ["ADR-155"]; supersedes: []; applies_to: []
