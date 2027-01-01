# `backend/internal/oauthstore` — OAuth 2.1 authorization-server storage

Anchor: #2433 (E66.18), ADR-076. Migrations
`0063_oauth_as_storage` (four tables: `oauth_clients`,
`oauth_authorization_codes`, `oauth_access_tokens`, `oauth_refresh_tokens`) and
`0064_oauth_clients_drop_provider` (#2437, E66.20 — `oauth_clients` is not
forge-scoped; see Schema below).
First consumer: #2391 (the HTTP endpoints), which has not landed.

## Why persistence lives here and not in `internal/oauthas`

`oauthas` is the pure domain core — PKCE, RFC 8252 redirect matching, typed RFC
6749 errors, CIMD fetch. Its `TestPackage_ImportsNeitherServerNorDatabase`
machine-enforces that it imports no `internal/server`, no `internal/postgres`,
no `internal/db` and no `jackc/pgx`, in **both** `Imports` and `TestImports`. A
storage file added there fails that test immediately.

So this is `oauthas`'s sibling persistence package. The dependency direction is
**one-way**: `oauthstore` imports `oauthas` for its value types
(`ClientMetadata`, `CodeChallengeMethod`), never the reverse — which is what
keeps that boundary test passing unchanged, and is itself the falsifying signal
if the placement were ever wrong.

## What this package is NOT

No HTTP handler, no `/.well-known` metadata document, no bearer middleware, no
CIMD fetching. #2391 owns the endpoints and composes this store with `oauthas`.

## Schema

| Table | Holds | Notes |
|---|---|---|
| `oauth_clients` | CIMD-derived registrations | `UNIQUE (client_id)` — **no `provider` column**; `client_id` is the CIMD document URL |
| `oauth_authorization_codes` | issued codes | `code_hash` UNIQUE; **both** `expires_at` and `consumed_at`, with distinct predicates |
| `oauth_access_tokens` | bearer tokens | `authorization_code_id` **NOT NULL** — the lineage edge |
| `oauth_refresh_tokens` | rotating refresh chain | `authorization_code_id` **NOT NULL** too; plus `access_token_id` and the nullable self-referential `replaced_by_id` |

All four carry a nullable `account_id` from day one, so Mode 2 workspace
issuance (ADR-057 / E44) needs no token-schema migration later.

**Only the THREE credential tables carry the forge `provider` discriminator**
(`github`/`gitlab`, CHECK-constrained): `oauth_authorization_codes`,
`oauth_access_tokens`, `oauth_refresh_tokens`. Each records a **subject** — who
authenticated — which genuinely is forge-scoped.

`oauth_clients` does **not**, and its column was dropped by 0064 (#2437). A
client registration names *which software is asking* — its `client_id` **is** a
CIMD document URL — not who authenticated, so it has no identity provider. 0063
applied the uniform discriminator rule one table too far. The column was dropped
rather than retained as informational metadata because it could not be populated
with a true value: the natural writer is a CIMD fetch on the **pre-identity**
`/authorize` path, which by construction has no provider, so the column could
only ever record a hardcoded `'github'` or its own DEFAULT — and a reader would
believe it. A retained column with a CHECK and a DEFAULT is also visually
indistinguishable from the three siblings' genuine discriminator, so absence is
the only enforcement that survives the reflex that produced the defect.
`TestSchema_OAuthClientsKeyedOnClientIDAlone` asserts against the live catalog
that the column is gone, the CHECK is gone, exactly one unique-or-PK constraint
has the column set `{client_id}`, and no constraint's column set includes
`provider`; `TestMigrateDown_OAuthClientsProviderReversal` (in
`internal/postgres`) pins 0064 in both directions and pins the blast radius —
the three siblings keep their column either way.

## Credentials are hashed at rest; plaintext exists only at mint

Each credential is a prefixed random string over 32 crypto/rand bytes
(`fhc_` code, `fho_` access token, `fhr_` refresh token), RawURLEncoding base64.
Only its **hex sha256** is persisted — the api_tokens pattern.

`PlainText` on `AuthorizationCode` / `AccessToken` / `RefreshToken` is populated
**exactly once**, by the mint path that generated the value, and is never
re-derivable. Every row mapper leaves it empty by construction, so this is
structural rather than conventional.
`TestCredentials_PlaintextReturnedOnlyAtMint` asserts it **exhaustively over the
interface**, not illustratively: every exported method that can return a
credential struct appears. The three mint paths return a non-empty `PlainText`;
the five non-mint paths that return one — `LookupAuthorizationCode`, the code
carried on `RedeemAuthorizationCode`'s grant, `AuthenticateAccessToken`,
`RevokeAccessToken` and `RevokeRefreshToken` — return it empty.

`RevokeRefreshToken` is the load-bearing addition: it is the **only** public path
that hands back a *persisted* refresh-token row, so without it the refresh class
would be asserted on mint output alone — a row that never made the round trip
through the database. The assertions are paired with an identity/`revoked_at`
check so an empty struct could not satisfy them vacuously. (`GetClientByID` /
`UpsertClient` return a `*Client`, which carries no `PlainText` field at all;
`GetRefreshTokenByHash` lives only in the generated layer, as an implementation
detail of `RotateRefreshToken`.)

Distinct prefixes per class are load-bearing: presenting an access token where a
refresh token is expected fails at `HashPlaintext` with `ErrMalformedCredential`
and **no database round-trip**.

## Client registrations REFRESH on fetch — they are not pinned

`UpsertClient` **overwrites** the metadata columns on a `client_id` conflict —
the conflict target is `client_id` **alone** (0064), so one CIMD document URL is
one registration globally and `GetClientByID` can never resolve to an ambiguous
pair. A CIMD document is authoritative and client-controlled by design, so a
legitimate client that rotates its redirect URIs must not be permanently broken
by a first-use snapshot; the `oauthas` fetcher's TTL bounds staleness. Pinning
would also give only illusory protection — an attacker who can rewrite the
client's document already controls the client.

**`account_id` is the one exception, and it is sticky.** It is a *tenant
discriminator*, not CIMD document metadata: nothing in the client-controlled
document determines it, so "the document is authoritative" — the argument that
justifies overwriting `redirect_uris`, `grant_types` and the rest — does not
reach it. Overwriting it would let a later fetch made in a **different account
context** silently re-assign the registration's tenant. So the `DO UPDATE`
`COALESCE`s it: an established tenant survives every refresh, a row first seen
untenanted can still be adopted once, and a registration can never be **moved**
between tenants. That is inert today (no shipped query filters on
`oauth_clients.account_id`), which is exactly why it is pinned now —
`TestUpsertClient_AccountIDIsStickyAcrossRefreshes` walks all four transitions,
and the load-bearing one is the refresh under tenant B that leaves the row on
tenant A. When a later child adds the RLS policy 0063's header anticipates, a
regression there is a cross-tenant move rather than a cosmetic change.

**The table's only writer is the operator CLI.** `resolveOAuthClient` prefers a
pre-registered row over a CIMD fetch but deliberately performs no `UpsertClient`
on the authorize hot path (that would make the store-first branch shadow every
later refresh and turn the fetcher's bounded TTL into a permanent pin), so the
sole caller of `UpsertClient` is `fishhawkd oauth client register` (E66.21 /
#2438). `ListClients` and `DeleteClient` back its `list` / `remove` verbs.
`ListClients` returns every registration ordered by `client_id` — an empty table
is an **empty slice, not `ErrNotFound`** (absence of any registration is not a
lookup failure) — and carries no tenant filter (0063 header part (c): a
registration read is not a database-level tenant decision). `DeleteClient`
returns **`ErrNotFound`** when no row carried that `client_id`, so a caller that
believes it revoked a registration is never handed a success on a typo;
`TestDeleteClient_UnknownIDDeletesNothing` counts rows before and after a miss,
because an error-identity assertion alone cannot distinguish a fired guard from a
rolled-back over-broad delete.

`first_seen_at` is preserved across refreshes (it is not in the `DO UPDATE` SET
list); `updated_at` moves.
`TestUpsertClient_RefreshesOnClientIDConflict` asserts that a changed
document updates the persisted row, that `first_seen_at` does not move, that
`updated_at` is **strictly** later, and — the #2437 inversion — that a second
registration of the same `client_id` returns the **same** row id with exactly
one row persisted for that `client_id`, where under 0063 it produced a distinct
forge-scoped registration. The strictness matters: an `after || equal` form
would permit an unchanged `updated_at`, so dropping `updated_at = now()` from the
`DO UPDATE` would pass it — the assertion would no longer be load-bearing for the
"`updated_at` moves" half of the claim.

## Row-level security: these four tables sit OUTSIDE it, deliberately

0057 enabled `ENABLE + FORCE ROW LEVEL SECURITY` with a
`<table>_tenant_isolation` policy on every account-scoped root table. These four
have **no policy and no RLS flag**. The full four-part rationale is written into
0063's header; in summary:

- **(a) The bootstrap read is pre-identity by construction.** `POST /oauth/token`
  receives an authorization code and nothing else that names a tenant; the code
  **row** is what carries `account_id`. 0057's predicate compares against the
  very value the read exists to *discover*, so under that policy an unset GUC
  would make every tenanted code invisible to the only query that needs it.
- **(b) Wrong class of table.** These are credential-issuance tables on the
  authentication path — the same class as `users`, `mcp_tokens` and
  `signing_keys`, all of which 0057 deliberately leaves outside RLS.
- **(c) What isolation they actually have — stated precisely, no more.** Every
  *credential* read is keyed on a 256-bit unguessable hash, so reaching another
  tenant's row requires already holding that tenant's plaintext credential.
  Every *ID-based* operation (`RevokeAccessToken` / `RevokeRefreshToken` by id,
  `RevokeGrantsForCode`) carries **no database-level tenant check whatsoever**;
  those are reachable only from an already-authenticated caller in #2391, which
  is where the authorization decision belongs. That is an application-layer
  control, not a database one. **No shipped query in this package filters on
  `account_id`** — the column is present so a later policy needs no migration.
- **(d) The future mechanism is named**, not punted: either a `BYPASSRLS` system
  context for the single pre-identity code lookup, or a policy whose `USING`
  clause permits an unset-GUC read of `oauth_authorization_codes` only, with
  `SET LOCAL app.account_id` issued immediately after the code resolves. Neither
  is urgent — 0057's policies are inert in production today because the runtime
  role `fishhawk` is a superuser and superusers bypass RLS even under `FORCE`.

The **absence** is machine-enforced: `TestMigrateDown_OAuthASStorageReversal`
asserts `pg_policies` carries zero rows for all four tables and
`pg_class.relrowsecurity` is false for all four, so a later accidental policy
addition is caught rather than assumed away.

## Verify-before-consume is orderable by the caller

A consume-then-return signature would burn a legitimate client's code on a
failed check, so it is explicitly foreclosed by the interface shape:

- `LookupAuthorizationCode` is a **read-only** load. It never touches
  `consumed_at`, so #2391 can validate `client_id`, `redirect_uri`, PKCE and
  resource and render a typed `oauthas` error **without burning the grant**.
- `RedeemAuthorizationCode(ctx, plaintext, verify, redeem)` is the transactional
  seam, with an ordering **contract**: one transaction → `SELECT … FOR UPDATE` →
  refuse consumed (`ErrCodeConsumed`) → refuse expired (`ErrExpired`) → call
  `verify` → conditional consume + mint **only** when `verify` returns nil.
  `verify` gets the transaction, so what it reads and locks holds until the
  tokens are written. The server checks the approving workspace entry there
  (`grant_id` and `grant_revision` of the code, migration 0146). A
  consumed or expired code never reaches `verify`. A verify error is returned
  **unchanged** and rolls the transaction back.

`TestRedeemAuthorizationCode_VerifyRejectionRollsBack` is the concrete proof: an
intercepted code plus a wrong verifier leaves `consumed_at` NULL and mints zero
tokens, and the legitimate client's later redemption still succeeds.

- `RotateRefreshToken(ctx, plaintext, verify, rotate)` carries the **same** seam,
  for the same reason. Deriving authority (below) stops a token holder minting
  under *someone else's* authority; it does not stop a **thief** presenting a
  stolen token and receiving a valid successor under the *victim's* authority.
  Only RFC 6749 §6's "was this refresh token issued to the authenticated
  client?" check does that, and an opaque plaintext API with no read seam gives
  #2391 nowhere to make it. `verify` receives the transaction, the presented
  row and the authorization code it descends from (`PlainText` empty) after classification and before anything is minted or consumed; its
  error is returned **unchanged** and rolls back.
  `TestRotateRefreshToken_VerifyRejectionRollsBack` asserts the rejected rotation
  leaves `consumed_at`/`replaced_by_id` NULL, mints zero rows, and does not
  prevent the legitimate rotation that follows.
  `TestRotateRefreshToken_ClassificationSkipsVerify` is the ordering half: a
  revoked, reused or expired token never reaches `verify`, and the reuse sweep
  fires regardless, because a security response must not be gated on the caller's
  callback.

  **Which of those two is a counterfactual vehicle, stated precisely.** Only the
  second. Dropping the `verify` call or ignoring its error reddens the first, but
  its rollback assertions are **not** independently observable: `pgx.BeginFunc`
  rolls back on any non-nil callback return, so moving `verify` *below* the mint
  leaves that test green — checked empirically, not argued. So it is an
  **invariant** check that the seam sits inside the one transaction. The ordering
  claim is individually observable in the call counter next door: hoist `verify`
  above the classification block and `ClassificationSkipsVerify` goes red on all
  three of the revoked, reused and expired paths.

**The client binding is the caller's, not the database's.** Neither
`RedeemAuthorizationCode` nor `RotateRefreshToken` takes a `client_id` or
enforces a binding itself;
`TestRedeemAuthorizationCode_VerifySeesTheLoadedRow` exercises the caller-supplied
verify seam standing in for #2391's token endpoint. Do not read either as a
database-enforced binding.

## The single-use controls, and which one is load-bearing

There are two, deliberately redundant. **The design decision is recorded so the
redundancy is intentional rather than accidental:**

| Control | Role | Pinned by | Counterfactual |
|---|---|---|---|
| `ConsumeAuthorizationCode`'s `AND consumed_at IS NULL` | **LOAD-BEARING** — still holds if a future caller reaches the UPDATE without taking the row lock | `TestConsumeAuthorizationCode_PredicateRejectsConsumedRow` (issues the UPDATE on a plain pool connection, no lock, no repository check in front) | (a) delete the predicate → RED |
| the post-lock `IsConsumed()` check in `RedeemAuthorizationCode` | **redundant short-circuit** — kept because it yields a typed refusal without paying for the caller's `verify` | `TestRedeemAuthorizationCode_ConsumedCodeSkipsVerify` (verify-call counter) | (b) delete the check → RED on the counter |

`TestRedeemAuthorizationCode_ConcurrentSingleUse` proves the **conjunction**
under real contention (8 racers, exactly one winner, exactly N−1
`ErrCodeConsumed`, exactly one access-token row). It is **not** a counterfactual
vehicle for either control and cannot be made into one: because the two are
redundant, deleting either alone leaves the other rejecting every loser and the
test stays green. This was verified empirically, not just argued — see the PR's
Test plan. Mandating a red there would mandate an unattainable result, which is
why each control is pinned where it is *individually* observable.

## BOTH mint paths derive EVERY authority field, not just the lineage

`RedemptionRequest` and `RotationRequest` are the whole of what a caller
supplies: the pair's two expiries. Subject, `client_id`, audience, scopes,
provider, `account_id` **and** `authorization_code_id` are read off a row the
store already owns — the authorization code this transaction consumed, or the
presented refresh token.

| Mint path | Input | Authority derived from | Audience |
|---|---|---|---|
| `RedeemAuthorizationCode` | `RedemptionRequest` (2 expiries) | the code row consumed under the lock | the code's RFC 8707 `resource` |
| `RotateRefreshToken` | `RotationRequest` (2 expiries) | the presented refresh token's row | inherited verbatim |

The reason is the one below generalised. Making only the lineage store-owned
closes the *escaping-the-sweep* hole and leaves a wider one: a caller that still
supplied the authority fields could present one credential and mint a pair under
a **different client, subject, audience, scope set, forge provider or tenant** —
authorization escalation that no chaining test can see, because chaining tests
pass the expected values. So the same remedy applies at the same strength: the
wrong value is **inexpressible**, not validated.

**Redemption was the unclosed half** and is the more consequential one. The code
row carries `subject`, `scopes`, `client_id`, `resource`, `provider` and
`account_id` — a prior authority record *exactly* analogous to a presented
refresh token's, loaded under lock at the moment of mint. While those six came
from the caller instead, a github, untenanted code issued for `github:octocat`
with `runs:read` could be redeemed into `gitlab:victim` tokens for a newly
supplied tenant, a different audience and a **widened** `runs:read runs:write`
scope set. That made #2391 responsible for perfectly reconstructing and
validating every field, rather than the store enforcing the boundary. The
earlier "there is no prior token row to inherit from" justification was
factually weak, and is retracted.

The audience mapping is the one non-identity projection, so it is stated
plainly: a redeemed pair's `audience` is the code's RFC 8707 `resource`
indicator, recorded at `/authorize`. A code with no resource mints an **empty**
audience — the store will not invent one the authorization request never named.

Scope **narrowing** (RFC 6749 §3.3 at redemption, §6 at rotation) is deliberately
not expressible today — the pair inherits the scope set verbatim. A narrowing
field is additive later and must be validated as a strict subset; **widening must
stay inexpressible.**

`TestRedeemAuthorizationCode_AuthorityIsDerivedNotCallerSupplied` and
`TestRotateRefreshToken_AuthorityIsDerivedNotCallerSupplied` each keep both
halves: a reflection guard over the request type's fields plus a behavioural half
that mints a grant distinctive on every axis — tenanted account, non-default
`gitlab` provider, two scopes, the alternate client, its own resource indicator
— and reads all six columns of **both** persisted rows back over raw SQL. An
implementation taking authority from the request would write its zero values, and
`provider` in particular would come back as the column-defaulted `github`, so the
assertions cannot pass vacuously.

**Which half is the counterfactual vehicle: the reflection guard.** Once the
field is gone there is no divergent value left to pass, so no behavioural test
can distinguish "derived" from "the caller happened to pass the right thing" —
the same blindness that let the redemption hole survive the first review. The
guard reddens the instant a refactor makes the escalation expressible again,
which is before any wrong behaviour can be written.

## Lineage is store-owned; reuse revocation is COMMITTED before the error returns

`authorization_code_id` is `NOT NULL` on **both** token tables. That is what
makes `RevokeGrantsForCode` — the RFC 6749 §4.1.2 replay response — reachable at
all. The trade is named: a future grant type with no originating code
(`client_credentials`) needs a follow-up migration relaxing the column.

Neither `RedemptionRequest` nor `RotationRequest` carries an authorization-code
id. `RedeemAuthorizationCode` stamps the code it just consumed, and
`RotateRefreshToken` **derives** the id from the presented refresh token's own
row. A caller cannot supply a wrong value because neither input type can express
one — so a successor can never be minted outside the sweep's reach.
`TestRotateRefreshToken_LineageIsDerivedNotCallerSupplied` keeps that structural
with a reflection guard (a future refactor re-adding the field reddens it) plus
the behavioural half: rotating code A's token while an unrelated grant B is live
alongside it still produces a successor swept by `RevokeGrantsForCode(A)` and
untouched by `RevokeGrantsForCode(B)`.

### Why the reuse verdict cannot be returned from inside the transaction

`pgx.BeginFunc` **rolls back** whenever its callback returns a non-nil error.
The reuse path performs the whole-lineage revocation *inside* that callback — so
returning `ErrRefreshReused` from within it would undo the very revocation the
error signals, and a caller reading the store afterwards would observe an
un-revoked lineage behind a reuse error. The returned error would be identical
either way, so error identity alone cannot detect the bug.

The fix is **commit-then-signal-outside**: the reuse path sets a captured
`reused` flag and returns `nil`, so `BeginFunc` commits; the verdict is mapped to
`ErrRefreshReused` after the transaction closes. One transaction (rather than a
second standalone one) keeps the `FOR UPDATE` lock and the sweep atomic. This is
a **guarantee of the API**: when `RotateRefreshToken` returns `ErrRefreshReused`,
the lineage revocation is already committed.

`TestRotateRefreshToken_ReuseRevokesLineageAfterReturn` reads `revoked_at` back
over raw SQL from a pool connection acquired **after** the call returned — never
from inside the repository's transaction — which is exactly what a
rollback-on-error implementation cannot satisfy. Counterfactual (c) reintroduces
that shape and the test goes red on those assertions while the returned error is
unchanged.

### The lineage lock — why the guarantee also holds under CONCURRENCY

Committing the sweep is necessary but **not sufficient**. Per-token row locks do
not serialize a rotation against a sweep of the same lineage: the sweep's
`UPDATE … WHERE authorization_code_id = $1` fixes its statement snapshot when the
statement starts, so a rotation that INSERTs a successor pair and commits after
that instant produces rows the sweep can never see. The reuse verdict would
return with a **live descendant credential still usable** — the exact failure the
guarantee forbids.

So the **authorization-code row is the mutex for its whole lineage**.
`RotateRefreshToken` and `RevokeGrantsForCode` both take it `FOR UPDATE`
(`LockAuthorizationCodeByID`) *before* reading or mutating any descendant;
`RedeemAuthorizationCode` already held the same lock via
`LockAuthorizationCodeByHash`, so the ordering is uniform across the package and
deadlock-free. Rotation therefore runs in three steps: (1) an unlocked read that
resolves **only** the immutable `authorization_code_id` and decides nothing, (2)
the lineage lock, (3) the authoritative re-read under it. Step 3 is what lets a
rotation queued behind a sweep observe `revoked_at` and mint nothing.

Only two interleavings remain, both safe: the rotation commits first and the
sweep's later snapshot includes its successor, or the sweep commits first and the
rotation returns `ErrRevoked`.

| Test | Role |
|---|---|
| `TestRotateRefreshToken_ReuseSweepSerializesOnLineage` | **counterfactual vehicle.** An outside transaction holds the code row's `FOR UPDATE` lock and the reuse call must BLOCK. Delete `lockLineage` and it sails through (the sweep's UPDATEs never touch the code row) → RED, deterministically |
| `TestRotateRefreshToken_ReuseLeavesNoLiveDescendantUnderConcurrency` | the end-to-end **invariant** under a real race: after a concurrent rotate + replay, zero live rows remain in the lineage and a winning rotation's access token does not authenticate. Deliberately *not* the counterfactual vehicle — the losing interleaving is timing dependent, so removing the lock would make it flaky rather than reliably red |

### `RevokeGrantsForSubject` — the operator sweep rides the same lock (E66.5 / #2393)

`RevokeGrantsForSubject(ctx, subject, clientID) (accessRevoked, refreshRevoked,
err)` backs `fishhawkd oauth token revoke`: every still-live access AND refresh
token issued to `subject`, optionally narrowed to one `client_id` (empty means
every client), is stamped `revoked_at`. Three properties are the contract:

- **One transaction, refresh FIRST.** A refresh token is the credential that
  can mint more, so `RevokeRefreshTokensForSubject` runs before
  `RevokeAccessTokensForSubject` and both commit together. A failure anywhere
  rolls back everything: an operator never observes a half-revoked subject (a
  live refresh token behind revoked access tokens, or the reverse).
- **Serialized with rotation.** Before either UPDATE, the transaction takes `FOR
  UPDATE` on EVERY lineage root for the subject
  (`LockAuthorizationCodesForSubject`, `ORDER BY id` so two overlapping sweeps
  queue rather than deadlock) — the same lock, at the same point, that
  `RotateRefreshToken` and `RevokeGrantsForCode` take. Without it the sweep
  UPDATEs fix their snapshot at statement start and a successor pair a
  concurrent rotation inserts after that instant survives. With it only two
  interleavings remain: the rotation commits first and the sweep's later
  snapshot includes its successor, or the sweep commits first and the rotation's
  post-lock re-read observes `revoked_at` and mints nothing.
- **Counts are transitions, and zero is not an error.** `AND revoked_at IS
  NULL` on both UPDATEs means an already-revoked row is never double-counted
  (a second sweep reports `(0, 0, nil)` and the first stamp is preserved), and an
  unknown subject is a committed no-op, `(0, 0, nil)`. Only an empty or
  whitespace-only subject is refused — `ErrSubjectRequired`, before any
  round-trip — because an empty predicate would match nothing and report a
  "nothing to revoke" the operator would believe.

| Test | Role |
|---|---|
| `TestRevokeGrantsForSubject_EndToEnd` | cross-boundary walk: mint through `RedeemAuthorizationCode`, revoke by subject, then BOTH `AuthenticateAccessToken` and `RotateRefreshToken` refuse with `ErrRevoked` |
| `TestRevokeGrantsForSubject_LeavesOtherSubjectsLive` | **counterfactual vehicle for the `subject = $1` predicate** — reads the OTHER subject's rows back after the call (committed state, not error identity) |
| `TestRevokeGrantsForSubject_ClientFilterSparesOtherClients` | **counterfactual vehicle for the client filter**, same read-back shape |
| `TestRevokeGrantsForSubject_RefreshRevokedBeforeAccess` | pins the ORDER: a `BEFORE UPDATE` trigger on `oauth_access_tokens` records how many refresh rows were already revoked inside the same transaction when the access sweep fired |
| `TestRevokeGrantsForSubject_PartialSweepRollsBack` | **counterfactual vehicle for the single transaction** — a trigger raises on the SECOND statement; the refresh rows must read back live |
| `TestRevokeGrantsForSubject_SerializesOnLineage` | **counterfactual vehicle for the lineage locks** — an outside transaction holds one code row `FOR UPDATE` and the sweep must BLOCK, exactly as `TestRotateRefreshToken_ReuseSweepSerializesOnLineage` pins rotation |
| `TestRevokeGrantsForSubject_RacesRotationLeavesNoLiveToken` | the end-to-end invariant under a real race: a rotation chain vs. the sweep, five rounds; no live row survives for the subject and the last successor is `ErrRevoked` |
| `TestRevokeGrantsForSubject_AlreadyRevokedNotDoubleCounted` / `_UnknownSubjectReturnsZeroNotError` / `_RefusesEmptySubject` | the counts contract and the one refusal (the last is pool-free: a nil pool panics if the guard ever reaches the database) |

### Classification order: revoked → REUSED → expired

`revoked` first, so a third presentation of an already-swept token reports
`ErrRevoked` rather than replaying the sweep.

`reused` **before** `expired` is a deliberate decision, not an accident of
ordering. A replayed rotated token is precisely the compromise signal the sweep
exists for, and the *presented* token's expiry says nothing about its
**successors** — they carry later expiries and are the credentials actually at
risk. Classifying expiry first would silently drop the signal exactly when a
stolen token is replayed late, leaving the live successors unrevoked. So
`ErrExpired` on this path means "lapsed and **never rotated**";
`TestRotateRefreshToken_ExpiredReuseStillSweepsLineage` pins the combination
(counterfactual: hoist the `IsExpired` check above `IsConsumed` → red on both the
returned error and the unswept successor), and
`TestRotateRefreshToken_ExpiredUnknownAreDistinct` keeps the never-rotated case.

### The unreachable consume branch is not the reuse sentinel

`ConsumeRefreshToken`'s conditional UPDATE cannot match zero rows on this path:
step 3 read `consumed_at` as NULL while holding both the lineage lock and the
row's own `FOR UPDATE`. If it ever did, returning `ErrRefreshReused` there would
break the commit-then-signal guarantee above — that return **rolls the
transaction back**, so the caller would receive the reuse sentinel with no
committed revocation. It returns a wrapped internal error instead: an invariant
violation is not a reuse verdict.

## Revoked is an observable state, not an absence

`GetAccessTokenByHash` and `GetRefreshTokenByHash` are **unfiltered** on
`revoked_at`. The filter's absence is the control: it lets the repository
classify `revoked → ErrRevoked`, `expired → ErrExpired`, and `ErrNotFound` **only**
when no row carries the hash at all. A future "optimization" re-adding
`AND revoked_at IS NULL` is a regression, not a speedup — the `token_hash` UNIQUE
constraint's btree index serves the lookup either way, which is also why no
active-only partial index exists.

`ErrRevoked` and `ErrNotFound` stay distinct at this API even though #2391 will
collapse them into one opaque HTTP response, because audit and the
lineage-revocation tests read the distinction.
`TestAuthenticateAccessToken_RevokedExpiredUnknownAreDistinct` asserts all three
in one test with `errors.Is` on each sentinel, so collapsing any pair fails.

## Store unavailability is never a sentinel

A database error must surface as a raw error from every entry point — never
`ErrNotFound`, which would tell the token endpoint "no such credential" when the
truth is "we could not look".
`TestRepository_DatabaseErrorsAreNotMisclassified` drives all ten entry points
against a closed pool and asserts none of the six sentinels is returned.

## Generated layer

`db/` is sqlc v1.31.1 output for `queries.sql`, registered in
`backend/sqlc.yaml` so a clean `sqlc generate` reproduces it. One hand step:
sqlc emits a model struct for **every** table in the migration schema, so
`db/models.go` is trimmed to the four `Oauth*` types — the same convention
`internal/repoacl/db` (2 types) and `internal/account/db` (3) already follow.
`Queries.WithTx` is load-bearing: `RedeemAuthorizationCode` and
`RotateRefreshToken` run through `oauthstoredb.New(tx)`.
