# backend/internal/captain

The captain record for a repository (E76.2 / #3765), implementing ADR-083
(#3751) rules 2-5. The chain is the **sole authority**: there is no derived
table and no migration. The current captain, any pending handover offer and the
last captain before a vacancy are recomputed from global-chain entries on every
read. Nothing here is read by approval quorum or eligibility (ADR-083 rule 1).

## Files

| File | Holds |
|---|---|
| `captain.go` | The five categories, `Event` + `Payload()`, `ChainEntry`, `Record`, `HandoverOffer`, `State`, the pure fold `Derive`, `IdentityVerified` |
| `transition.go` | The five pure verbs `Offer`/`Withdraw`/`Accept`/`Relinquish`/`Claim`, the `PredicateOutcome` enum, one sentinel per refusal mode |
| `store.go` | `Store.Apply` (the atomic write path), `Store.Read`/`Entries` (the lock-free read path), `Store.Partitions` (the cross-partition summary) |

## Events

Each verb appends exactly one run-less (global-chain, `run_id IS NULL`) entry to
the partition `ApplyParams.AccountID` names, keyed by `payload.repo`. The
server always passes the REPOSITORY's partition and refuses a caller of any
other partition first (§ Repository partition):

| Category | Written by | Payload keys beyond `repo`, `subject`, `identity_verified` |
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

Every surface that is ENRICHED by the captain (ADR-083 rule 6) reads it through
ONE server helper, `(*server.Server).currentCaptain(ctx, tenancy, repo)
(subject, identityVerified, basis)` in `backend/internal/server/captain.go`,
which reads the REPOSITORY's partition through `repoCaptainReader` (§
Repository partition) and folds the outcome into a trichotomy every consumer
branches on identically:

| `basis` | Meaning | Consumer obligation |
|---|---|---|
| `captain` | a seat is held; `subject` / `identityVerified` are the derived `Record`'s | use it |
| `vacant` | the read succeeded and `State.Current` is nil | STATE the vacancy; do not imply it |
| `unavailable` | `CaptainStore` not wired, the repository partition could not be resolved or is not visible to `tenancy`, or the read failed (logged at WARN) | degrade to the pre-E76.3 behaviour; never report it as a vacancy, and never admit a captain-gated write on it |

It never returns an error: every consumer is a best-effort enrichment that must
not fail its request. `tenancy` is the READER's account and is used ONLY for
visibility; it never picks the partition. A request handler passes the
caller's identity account; where a run is in hand its repo picks the
partition, and the issue-comment notifier passes the RUN's account as the
reader (`run.Run.AccountID`, through `issueCommentCaptainResolver`, which maps
an unparseable non-empty id to `unavailable` rather than an untenanted reader)
because it fires from transition hooks whose ctx carries no request identity.
A captain-gated WRITE (the first-officer seat gate, the dispatch-hold clear
authority) reads `readCurrentCaptain`, which keeps the cause, and refuses on a
resolution failure rather than admitting on `unavailable`.
The result is never an input to approval quorum or eligibility (ADR-083 rule 1).
The notifier consumes it through the narrow `issuecomment.CaptainResolver` seam
(nil = today's surfaces byte-for-byte); see `docs/issue-comment-surfaces.md`.
Later consumers — the push channel's page delivery (E60.3 #2292) and crew-message
paging (E77.6 #3740) — call the same helper rather than reading the store.

## Repository partition (#6207, Captain ruling D89)

`Store.Read` and `Store.Apply` are strict single-partition primitives: the
caller names the partition (`accountID`, nil = untenanted) and nothing else is
read or written. WHICH partition a repository's record lives in is the
server's rule, in `backend/internal/server/captain_partition.go`:

- **Keying.** The record is keyed by the REPOSITORY's partition: the workspace
  account of the installation that maps the repository, else untenanted.
  Never the newest run's account and never the caller's.
- **Resolution order** (`installationRepoPartitions`), each result carrying a
  basis:
  1. No installation registry wired (`Config.InstallationAccounts` nil, a
     database-less deployment): untenanted, `mapping_unwired`, no lookup.
  2. A registered GitLab project whose `project_path` equals the repo: its
     installation's account (`installation_account`), or untenanted
     `installation_unregistered` when that installation has none. More than
     one registered installation for the project is an ERROR, never a
     fall-through to GitHub (`ResolveGitLabProjectStrict`).
  3. Otherwise GitHub `GET /repos/{owner}/{repo}/installation` (an App-JWT
     call), then the installations table: a registered installation's account
     (`installation_account`), untenanted `installation_unregistered` when it
     is not registered, untenanted `app_not_installed` when GitHub answers 404
     (`forge.ErrNotInstalled`, genuinely unmapped).
  A wired registry with no GitHub client, a repo that is not exactly
  `owner/name`, a non-UUID account, and any forge or registry error are
  ERRORS, never untenanted.
- **Cache and forge dependency.** Successful resolutions (untenanted included)
  are cached per repository for 5 minutes (`captainPartitionCacheTTL`), so a
  newly registered or re-registered installation moves a repository's
  partition within at most that window. The cache is bounded
  (`captainPartitionCacheMax` = 1024; a full cache first drops entries past the
  stale grace, then the oldest), and concurrent misses for one repository
  share one resolution (singleflight). Errors are never cached. A refresh that
  errors serves the previous value for at most one more TTL
  (`captainPartitionStaleGrace`) with a WARN; past that the error stands. So
  the record's partition depends on the forge being reachable at least once
  per 10 minutes per repository.
- **Fail closed.** A resolution error is 503 `captain_partition_unavailable`
  (fixed message, no detail) on `GET /v0/captain` and on every captain-gated
  write: the five verbs, delegation confirm and lower, the watch-seat attach,
  the first-officer seat attach and retire, and the dispatch-hold clear
  authority. A read reports `unavailable`, never vacant and never another
  partition.
- **Read visibility.** The `ListRuns` rule (`captainPartitionVisible`): an
  untenanted reader sees every partition; a tenanted reader sees its own
  account's and the untenanted one. A tenanted caller of another account gets
  403 `account_forbidden` on `GET /v0/captain` and the delegation
  confirmation GET, `unavailable` from `currentCaptain`, and no captain block
  on the gate view.
- **Write refusal.** A verb, delegation confirm or lower, or watch-seat attach
  whose caller partition differs from the repository's is refused 409
  `captain_partition_mismatch` BEFORE any predicate, brief, filing or append.
  Its details carry no account id, and its remedy names the credential that
  writes in the repository's partition. No cross-partition write remains.
- **Strays.** `Store.Partitions(ctx, repo)` returns one `PartitionSummary`
  `{AccountID, Entries, LastSequence}` per partition holding captain entries
  for the repo, newest last sequence first. It is ONE read-only, lock-free
  query: `SELECT account_id, count(*), max(sequence) ... GROUP BY account_id`
  over the same filter as `Read` without the account predicate. The GET lists
  every partition other than the record's that the caller may see as a stray.
  A stray is surfacing only: it is NEVER the captain, the chain is never
  mutated to reconcile it, and claiming in the repository partition is the
  reconciliation. Its account id, captain and agreement reach only an
  untenanted credential or one in that account; anyone else sees them
  redacted.
- **RLS.** `Read` and `Partitions` query the pool directly, outside
  `WithTenant`, so their cross-partition reads (the repository's partition
  when it is not the caller's, and every stray) rely on the runtime database
  role bypassing row-level security. Under an RLS-enforced role they
  would read empty: the record would read vacant and no stray would surface.
  #6191 owns that migration. `Apply` always runs `WithTenant(P)` with P equal
  to the caller's partition, so writes are unaffected.
- **Not keyed this way.** All-stop release authority stays on the caller's
  partition (ruling V3); the follow-up is #6211.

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
| `PredicateTrivial` (spec parsed, declares no `min_permission` and no `member_of`) | admitted, `claim_verified: false` |
| `PredicateNonTrivialRejected` | `ErrPredicateRejected` |
| `PredicateUndeterminable` (no run, no cached spec, unparseable spec, identity provider unavailable/unconfigured) | `ErrPredicateUndeterminable` — fails CLOSED; an unreadable predicate is never trivial |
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
4. `audit.AppendGlobalChainedTx` in the SAME tx.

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
