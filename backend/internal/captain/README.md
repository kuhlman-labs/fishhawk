# backend/internal/captain

The captain record for a repository (E76.2 / #3765), implementing ADR-083
(#3751) rules 2-5. The chain is the **sole authority for live state**.
There is no derived seat table. The current captain, any pending handover offer and the
last captain before a vacancy are recomputed from global-chain entries on every
read. Product gate predicates and quorum are unchanged (ADR-083 rule 1).

## Files

| File | Holds |
|---|---|
| `captain.go` | The five categories, `Event` + `Payload()`, `ChainEntry`, `Record`, `HandoverOffer`, `State`, the pure fold `Derive`, `IdentityVerified` |
| `transition.go` | The five pure verbs `Offer`/`Withdraw`/`Accept`/`Relinquish`/`Claim`, the `PredicateOutcome` enum, one sentinel per refusal mode |
| `store.go` | `Store.Apply` (the atomic write path), `Store.Read`/`Entries` (the lock-free read path) |
| `history.go` | `LoadHistory` and offline `VerifyHistory` check and copy a pinned workspace prefix |
| `history_interval.go` | `History.SeatAt` checks one act against that prefix and independent evidence |

## Events

Each verb appends exactly one run-less (global-chain, `run_id IS NULL`) entry to
the acting account's partition, keyed by `payload.repo`:

| Category | Written by | Base payload keys beyond `repo`, `subject`, `identity_verified` |
|---|---|---|
| `captain_handover_offered` | `Offer` (sitting captain) | `successor`, `successor_identity_verified`; the handover brief: `brief_hash` + `brief_from_sequence` + `brief_to_sequence`, or `brief_unavailable` + `brief_unavailable_reason` |
| `captain_handover_withdrawn` | `Withdraw` (the offering captain) | `successor`, `offer_entry_hash` |
| `captain_assigned` | `Accept` (the named successor) | `offer_entry_hash`, `previous_captain` |
| `captain_relinquished` | `Relinquish` (sitting captain) | — |
| `captain_claimed` | `Claim` (fallback claim at a vacant seat) | `claim_verified`, `predicate_basis`, `previous_captain` (when one exists), `page_pending: true` |

`offer_entry_hash` is the `entry_hash` of the `captain_handover_offered` entry a
withdraw or accept resolves — the offer's identity. `subject` is always the
acting identity; the entry's `actor_subject` carries the same value.

**The handover brief on an offer (E76.4 / #3767).** `Params.Brief` /
`Event.Brief` (an `OfferBrief`) carry the brief the caller composed; `Offer`
copies it verbatim (a transition is pure — composition is the server's job,
done BEFORE `Store.Apply` because the decide callback runs under the advisory
lock). `Payload` emits the five `brief_*` keys ONLY on
`captain_handover_offered` (`TestEventPayload_BriefKeysOnlyOnOffer`), and
`Derive` surfaces them on `HandoverOffer.Brief`. `brief_hash` is the hash of
the canonical, unbounded brief (`handoverbrief.Hash`) with its window;
`brief_unavailable` + reason (and NO hash) records a brief that could not be
established at all — a section degradation still hashes. The brief is a
point-in-time composition: the hash commits to what was composed at offer
time; live sections may differ on a later read. The keys are additive: a
pre-E76.4 offer derives the zero `OfferBrief`
(`TestDerive_PreBriefOfferHasZeroBrief`), and pre-change code ignores them
(`encoding/json` drops unknown keys).

None is an issue-comment surface or a decision-bearing category (see
`docs/issue-comment-surfaces.md`). `page_pending` RECORDS the obligation to
page the previous captain; delivery is E77.6 #3740 / E60.3 #2292.

## Consumers: the current-captain read contract (E76.3 / #3766)

Every live surface enriched by the current captain (ADR-083 rule 6) reads it through
ONE server helper, `(*server.Server).currentCaptain(ctx, accountID, repo)
(subject, identityVerified, basis)` in `backend/internal/server/captain.go`,
which wraps `Store.Read` and folds the outcome into a trichotomy every consumer
branches on identically:

| `basis` | Meaning | Consumer obligation |
|---|---|---|
| `captain` | a seat is held; `subject` / `identityVerified` are the derived `Record`'s | use it |
| `vacant` | the read succeeded and `State.Current` is nil | STATE the vacancy; do not imply it |
| `unavailable` | `CaptainStore` not wired, or the read failed (logged at WARN) | degrade to the pre-E76.3 behaviour; never report it as a vacancy |

It never returns an error: every consumer is a best-effort enrichment that must
not fail its request. `accountID` is EXPLICIT: a request handler passes
`identityAccountID(ctx)`; the issue-comment notifier passes the RUN's account
(`run.Run.AccountID`, through `issueCommentCaptainResolver`, which maps an
unparseable non-empty id to `unavailable` rather than the untenanted partition)
because it fires from transition hooks whose ctx carries no request identity.
The result is never an input to approval quorum or eligibility (ADR-083 rule 1).
The notifier consumes it through the narrow `issuecomment.CaptainResolver` seam
(nil = today's surfaces byte-for-byte); see `docs/issue-comment-surfaces.md`.
Later consumers — the push channel's page delivery (E60.3 #2292) and crew-message
paging (E77.6 #3740) — call the same helper rather than reading the store.

## Derive

`Derive(repo, entries)` is a pure fold in ascending `sequence` order:

- `offered` sets/replaces the pending offer (latest wins).
- `withdrawn` clears the pending offer — only when its `offer_entry_hash` names
  the pending one; otherwise the entry is skipped.
- `assigned` sets the captain (basis `assigned`, `ClaimVerified` nil), clears the
  offer, and sets `LastCaptain` to the outgoing captain.
- `relinquished` vacates the seat, clears the offer, and sets `LastCaptain` to
  the relinquisher.
- `claimed` sets the captain (basis `claimed`, `ClaimVerified` from the payload)
  and clears the offer.

An entry whose payload does not decode, names another repo, has no subject, or
is of an unknown category is **skipped and counted** (`SkippedEntries`), never
guessed at — the decisionindex posture. `LastCaptain` is what makes
`previous_captain` derivable on a claim on every vacancy path, including
relinquish-then-claim.

## Two separate verification flags

- `identity_verified` — the subject is provider-qualified (`github:` /
  `gitlab:` prefix, `IdentityVerified`). A static token subject such as
  `brett@local-mcp` carries `false`, on the captain, the pending offer's
  successor, and every entry payload.
- `claim_verified` — set ONLY on a claimed seat: `true` when a non-trivial repo
  predicate was checked and satisfied, `false` when the predicate was
  positively trivial. `nil` for an assigned (handed-over) seat.

They never stand in for one another.

## Transitions and refusals

Every verb calls `guardActor` first — the ONE authoritative agent/delegated
refusal (`ErrAgentIdentity`); callers compute `ActorIsAgent` /
`ActorIsDelegated` and pass them in but do not refuse independently. Every
refusal returns its own sentinel and the zero `Event`:

| Sentinel | Verb(s) |
|---|---|
| `ErrActorRequired` | all (empty actor) |
| `ErrAgentIdentity` | all |
| `ErrNoCaptain` | offer, relinquish (vacant) |
| `ErrNotCaptain` | offer, relinquish (actor is not the captain) |
| `ErrSuccessorRequired`, `ErrSelfHandover` | offer |
| `ErrNoOffer` | accept, withdraw |
| `ErrNotOfferer` | withdraw — the SINGLE withdraw-authorization check (only the sitting captain can offer, so offerer and captain coincide) |
| `ErrOfferSuccessorMismatch` | accept |
| `ErrCaptainExists` | claim (seat held) |
| `ErrPredicateRejected`, `ErrPredicateUndeterminable`, `ErrPredicateOutcomeInvalid` | claim |

### Claim predicate trichotomy

`Claim` takes a resolved `PredicateOutcome` (the server's `classifyRepoPredicate`
produces it):

| Outcome | Result |
|---|---|
| `PredicateNonTrivialSatisfied` | admitted, `claim_verified: true` |
| `PredicateTrivial` (rule parsed, declares no `min_permission` and no `member_of`) | admitted, `claim_verified: false` |
| `PredicateNonTrivialRejected` | `ErrPredicateRejected` |
| `PredicateUndeterminable` (no run, no readable rule on the default branch, a caller whose numeric forge ID is not proven, identity provider unavailable/unconfigured) | `ErrPredicateUndeterminable` — fails CLOSED; an unreadable predicate is never trivial |
| any other value (incl. the zero value) | `ErrPredicateOutcomeInvalid` |

## Atomicity (`Store.Apply`)

`Apply(ctx, ApplyParams, decide)` runs entirely inside ONE
`postgres.WithTenant` transaction:

1. `pg_advisory_xact_lock(captainLockKey(account, repo))` — the first 8 bytes of
   sha256 over `"fishhawk:captain:"` + account UUID (or an untenanted marker) +
   `0x00` + repo, disjoint from audit's `globalChainLockKey` and refinement's
   filing locks.
2. Read the repo's captain entries inside the tx; `Derive`.
3. `decide(state)` — the transition — on state that cannot change before the
   append. A decide error returns and the tx ROLLS BACK: nothing is appended.
4. Bind eligible cookie evidence, sample `seat_precommit_at` immediately before
   encoding, then call `audit.AppendGlobalChainedTx` in the same transaction.

Lock order is fixed — captain key, then the global-chain partition key inside
`AppendGlobalChainedTx` — and no other path takes the captain key, so no
deadlock cycle exists. Both locks are xact-scoped. Consequence: two vacant-seat
claims cannot both succeed, and an accept cannot commit after its offer was
withdrawn (or vice versa).

Pinned by `TestStore_ConcurrentClaimsAtVacantSeat_ExactlyOneWins` and
`TestStore_AcceptRacesWithdraw_NeverAssignsAWithdrawnOffer`. Both use the
unexported test-only `afterRead` seam (called right after the state is read and
derived) to park every caller on a barrier: with the read correctly under the
lock only one caller is ever past the read (the barrier releases by timeout and
the test asserts `maxIn == 1`); with the read moved outside the lock every
caller holds the same stale state, so the mutation commits N claims and the
tests go red on every run, not by scheduling luck.

## Read path and its cost

`Read` / `Entries` are lock-free:

```sql
SELECT sequence, entry_hash, category, ts, payload FROM audit_entries
WHERE run_id IS NULL AND category = ANY($captain_categories)
  AND payload->>'repo' = $repo AND account_id IS NOT DISTINCT FROM $acct
ORDER BY sequence ASC
```

Only `category = ANY(...)` is index-served (`audit_entries_category_idx`,
migration 0002). The repo predicate is a **JSON filter** (`payload->>'repo'`)
applied to the category-indexed rows, **not index-served**; so is the
`account_id` narrowing. The scan therefore touches every captain-category row
on the table, across repos and accounts. Expected volume: handovers and claims
are human-rate events — on the order of a few per repository per month, so
roughly 50–100 rows per repository per year, and low thousands of rows per
account per year for an account with tens of repositories. At that volume the
filter is cheap; a `(category, (payload->>'repo'))` expression index is the
remedy if a deployment's captain rows ever reach the tens of thousands.

The whole history is folded on every read (no limit), because `Derive` needs
every entry to be correct.

## Historical evidence for manual ADR declarations

[Ratified ADR-170, pending transcription](https://github.com/kuhlman-labs/fishhawk/issues/6354)
amends ADR-083 rules 2 and 5 for contemporaneous identity and rule 6 solely
for manual declaration provenance. Check each approval, withdrawal,
replacement and relevant edit at the time of that act. Live admission,
paging, delegation, product eligibility and quorum keep their existing rules.

### Response-only payload extensions

Both optional fields are part of the hashed audit payload exposed by POST
`event.payload` and GET `history[].payload`. Legacy entries retain their
original bytes and hashes. New writes use this matrix.

| Category | `verified_forge_identity` when eligible | `seat_precommit_at` |
|---|---|---|
| `captain_claimed` | Claimant A | Always |
| `captain_handover_offered` | Offering incumbent A | Always |
| `captain_handover_withdrawn` | Absent | Always |
| `captain_assigned` | Accepting successor B | Always |
| `captain_relinquished` | Absent | Always |

The tuple contains `provider`, canonical `host` (including an explicit port)
and `user_id` (positive int64 as a canonical decimal string). The event's
qualified `subject` binds the tuple to the user actor. Only the acting
workspace's verified browser session can supply it. The observation comes
from the direct OAuth sign-in profile read before session creation. The
session has a seven-day absolute limit and the write follows authentication,
so the observation may be slightly older than seven days. A rename and login
reuse can leave a different person using that login at event time. Never
look up a numeric ID later by login.

### Independent order and scope

`Derive` tolerates malformed extensions and `Store.Read` folds current state
by literal repo name. GET returns at most 50 recent events. For history, first
establish the unique ADR-105 repository and ownership epoch across the full
act range. `LoadHistory` checks the owning workspace's entire ADR-057 global
chain from genesis through an authenticated head, including unrelated rows.
`VerifyHistory` checks the same inputs offline. Reuse the checked copy across
acts in that snapshot. Current routing, a stray report and the latest owner
cannot establish past ownership.

`HistoryAct.Bounds` includes forge precision and clock error. `SeatAt` uses
chain order, never handler `ts` or `AssignedAt`. The writer samples
`seat_precommit_at` as canonical UTC RFC3339Nano. An independent observer
must already be covering the partition from an authenticated earlier head
(or observed empty genesis), read the committed row on a separate read-only
connection and immediately sample `seen_at`. Match account, sequence and
entry hash. Require continuous coverage through the read and comparable
clocks with proven errors including resolution.

For each change, L is the writer sample minus writer error and U is the
observer sample plus observer error. The act must end strictly before L or
start strictly after U. For example, if B accepts within [10:00:02, 10:00:04],
A can qualify at 10:00:01 and B at 10:00:05. Both endpoints and any act
whose precision overlaps that window are uncertain. A missing observation
cannot be reconstructed from a later read, the next timestamp or the cut.
A write before collection has a permanent evidence gap.

The returned half-open interval starts after the uncertain assumption
window and ends at the earliest possible loss, clipped to ownership, names,
marks and the cut. An open end lasts only through the snapshot. Bind each
event's case-folded name over its whole change window. Continuous same-owner
renames preserve tenure. A change of owner starts a new epoch even within
one workspace. Exclude another repository only with proof. Ambiguous
applicability or order leaves a local gap.

### Succession and marks

Fold structural changes separately from authority. A claim needs vacancy.
Keep only the latest pending offer. A withdrawal must match its hash,
offerer and successor. Neither offering nor withdrawing moves the seat.
Acceptance must match the pending offer and previous holder. It ends A's
tenure even if B cannot qualify. Relinquishment vacates the seat. A clean
vacancy and a fresh qualifying claim can restore proof.

The conservative default checks A's own offer against A's independently
established tenure at offer time, including provider, canonical host and
numeric ID. A bearer offer, a reused login with a different ID or an
unproven grantor yields `seat_offer_unproven` for B and dependent handovers.
B's verified acceptance cannot repair it. A proven offer still requires B's
own evidence on assignment.

Check external ADR-148 D3/D4/D6 seat marks for A at the offer and for each
holder at each act. Require affirmative clearance or proven inapplicability
for this repository, account and assignment sequence and hash throughout
the relevant range. An enabled tier-1 claim needs this holder's proof-bearing
confirmation after the claim and before the act. A plain
`delegation_confirmed` row, a D6 exception and a later confirmation cannot
clear the mark for that act. An offer-only mark does not transfer to B.

### Before the pilot

This repository's workflow declares neither `min_permission` nor `member_of`.
claim_verified alone is not sufficient proof; see #6561 and #6562.

Three Captain decisions remain open in
[#6561](https://github.com/kuhlman-labs/fishhawk/issues/6561). They concern
whether an unproven offer may count, how the first proven tenure begins,
and whether `claim_verified` may count as proof.

Every production manual declaration act remains `INCOMPLETE` until
[#6366](https://github.com/kuhlman-labs/fishhawk/issues/6366) supplies the
independent inputs. #6366 must not count any act before #6561 is answered.
The visibility, clock, coverage, ownership and mark inputs here are
provisional. Only controlled fixtures supply them. #6366 owns live
collection, authentication and retention. A subject, a flag, a later
sign-in, a current account match or an operator assertion cannot repair
missing contemporaneous evidence. Any new attestation, authority or live
transition requires a separate Captain decision.
