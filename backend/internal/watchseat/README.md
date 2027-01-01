# watchseat

The ADR-151 D1/D2 officer-of-the-watch seat (E116.2 / #5711). `watchseat.go`
is standard library only: the subject grammar, the D2 grant names and their
dependency, the seat parameters, the scope profile, and the route and `/mcp`
tool allow-lists. `store.go` is the pgx store over `watch_seats` (migration
0123) with the `WithLiveSeat` retirement-race primitive, plus an in-memory
`MemoryRepository` for tests. Server enforcement (bearer resolution, the
fence, the refusal record, the lifecycle routes and the captain-event
retirement) lives in `backend/internal/server/watch_seat*.go`; the migration
exclusion lives in `backend/internal/tokenmigrate`.

## Identity

A watch seat is an API token whose subject is `watch/<repository>`, minted
account-bound when the sitting captain attaches the seat. `<repository>` is
two or more `/`-separated segments of `[A-Za-z0-9._-]`, with no empty, `.` or
`..` segment, at most 255 bytes. Two or more segments admit GitLab nested
groups. `ParseSubject` and `SubjectFor` round-trip byte-exact. `IsSubject` is
a PREFIX match: a malformed `watch/` subject is still a watch, so it is
classified as an agent and refused, never treated as a human.

## Grants (ADR-151 D2)

| Grant | D2 | Requires | Parameter |
|---|---|---|---|
| `hold_dispatch` | (a) | | `delay_threshold_minutes`: default 240, 15..10080 |
| `all_stop` | (b) | | |
| `promotion` | (c) | | |
| `maintenance_window` | (d) | `all_stop` | |
| `verification_jobs` | (e) | | `spend_cap_usd`: required, >= 0 |

`ValidateGrant` refuses an unknown name, a duplicate and an unmet dependency
with a `*GrantError` that names the grant and, for a dependency, what it
requires. An empty grant is valid: a read-only seat. `ValidateParameters`
checks the parameters as STORED: each is present exactly when its grant is
held and is within bounds. A caller that applies the 240-minute default does
so first. The grant and its parameters are fixed for the seat's life; no
update verb exists.

## Scope profile

`Scopes()` = `read:runs`, `read:audit`, `write:messages`, `write:runs` (a
fresh slice per call). `write:messages` (E116.4 / #5713, ADR-151 D7; the first-officer seat
precedent, ADR-089) admits only the crew-message send, which the route table
and the server's watch lane confine to a notice or an escalation, to captain
or operator, anchored inside the seat's repository
(`backend/internal/server/docs/crew.md` § "Watch seat"). A seat attached
before E116.4 holds a `read:runs` + `read:audit` token: it is inside the
profile, so it still reads, but its send is `insufficient_scope` until the
captain retires the seat and attaches again. `write:runs` (E116.5 / #5714,
ADR-151 D2(a)) admits the dispatch hold, the two promotions and all-stop
engage and release, each under its own grant. Together with the crew send
and `POST /mcp` these are the seven writes the fence admits
(`TestWatchSeat_WriteRoutesFencedExceptWatchVerbs`). A seat attached before
E116.5 can still read. For writes requiring `write:runs` the captain must
retire and reattach the seat. Its new generation cannot release old stops.
`ClampScopes(in)` returns `in ∩ Scopes()`. `OutsideProfile` names what a
stored token holds beyond the profile, which the server refuses as
over-scoped instead of clamping. Later E116 items widen the profile and flip
their route entries live in the same change, so a widened profile cannot
expose a sibling grant's unguarded handler.

## Route allow-list

`MatchRoute(method, escapedPath)` matches by `hostdispatcher.RouteAllowed`'s
rules. A trailing slash, an empty or dot segment, an escaped slash, an
unparseable escape or a method mismatch (HEAD is not GET) never matches.
`Match.PathValue` returns a `{name}` segment, because the fence runs before
the mux.

| Route | Grant | Status | Binding |
|---|---|---|---|
| `GET /v0/runs/{run_id}` | | live | `run_path` |
| `GET /v0/runs/{run_id}/stages` | | live | `run_path` |
| `GET /v0/runs/{run_id}/audit` | | live | `run_path` |
| `GET /v0/watch-seats` | | live | `repository_query` |
| `GET /v0/repos/{owner}/{name}/watch-status` | | live | `repository_path` |
| `GET /v0/repos/{owner}/{name}/watch-events` | | live | `repository_path` |
| `POST /mcp` | | live | `transport` |
| `POST /v0/crew-messages` | | live | `payload` |
| `GET /v0/crew-messages` | | live | `repository_query` |
| `GET /v0/crew-messages/{sequence}` | | live | `payload` |
| `POST /v0/runs/{run_id}/dispatch-hold` | `hold_dispatch` | live | `run_path` |
| `POST /v0/stages/{stage_id}/concurrency/promote` | `promotion` | live | `payload` |
| `POST /v0/runs/{run_id}/merge-queue/promote` | `promotion` | live | `run_path` |
| `GET /v0/all-stop` | `all_stop` | live | `payload` |
| `POST /v0/all-stop/engage` | `all_stop` | live | `payload` |
| `POST /v0/all-stop/release` | `all_stop` | live | `payload` |
| `POST /v0/specialist-jobs` | `verification_jobs` | pending | `payload` |

- **Status.** The dispatch-hold entry is live since E116.5 (#5714): its
  handler's watch arm (setter generation, release condition, evidence,
  lineage bound, own-generation clear and renew) commits under the live seat
  (`backend/internal/server/docs/dispatch.md`). The two promotion entries
  are live since #6019: each handler's watch arm (in-flight pass, latest
  non-agent or unrecorded promotion, cross-repository waiter, held verify
  pass, grant) decides inside the store's promotion, which runs on the live
  seat's own transaction (one connection; it commits or rolls back with the
  seat lock) (`backend/internal/server/watch_promotion.go`); the stage route
  is `payload` bound, so that arm binds the stage's run to the seat's
  repository (403 `watch_repository_mismatch`). The three all-stop routes
  are live under `all_stop` (#6186). Status requires `read:runs` and the
  two writes require `write:runs`. The server checks the exact `repo`,
  including nested groups, and commits both acts under the live seat.
  `verification_jobs` remains pending. Its route refuses a seat holding
  the grant with `watch_verb_unavailable`. The `maintenance_window` grant
  still requires `all_stop` and has no live window verb.
- **Binding.** `run_path`: the `{run_id}` run must be in the seat's account
  and repository. `repository_query`: the `repository` query parameter must
  equal the seat's repository. `repository_path` (#5845): the `{owner}` and
  `{name}` path segments, joined by `/`, must equal the seat's repository
  byte-exact (a case variant is refused), else 403
  `watch_repository_mismatch` with one `watch_action_refused` row; a seat
  whose repository has three or more segments (a GitLab nested group)
  cannot match these two-segment routes. `transport`: each tool call is fenced by the
  tool table, and its REST dial-back by this table. `payload`: the handler
  resolves the target itself (the body's anchor, the stored row, or the
  stage's run), so the entry may flip live only with a handler-side
  repository check. The crew-message send is bound by `authorizeWatchSend`
  and the read-one by `authorizeCrewRead`'s watch arm; the three all-stop
  routes by `watchAllStopRepoBound`, which refuses a `repo` (query or body)
  other than the seat's own 403 `watch_repository_mismatch`; the crew list's
  `repository_query` binding is also its anchor filter, so the watch lists
  only its own repository anchor.
- **No query widening.** A live read is bound to its run, not just its path.
  Any `include` (`campaign_link`, `dispatch_budget`: both walk runs outside
  the bound run) and any `chain=true` (the complete feed, which carries other
  runs' scope-overlap records) is refused `watch_route_forbidden` by the
  server fence, the same widenings a run-bound token is refused. A watch
  read of a run's audit feed also withholds the cross-run scope-overlap set
  run-bound reads withhold. A later item that needs one of these reads widens
  it here with its own pin; `TestWatchSeat_QueryWideningRefused` pins today's
  refusal.

Every route not in the table is refused `watch_route_forbidden` before its
handler. That covers approve, reject, merge, waive, amendment decisions,
start, cancel, retry, reap, the host-dispatch marker, work items, tokens and
the crew-message decision verbs (respond, escalation-decision,
convert-to-concern). `TestAllowLists_Pinned` pins the table literally, and
`TestMatchRoute_WithheldVerbsMiss` pins the withheld verbs. Widening the
table is a reviewed contract change: update both pins and this README.

## `/mcp` tool allow-list

| Tool | Grant | Status |
|---|---|---|
| `fishhawk_list_audit` | | live |
| `fishhawk_get_watch_status` | | live |
| `fishhawk_await_watch_events` | | live |
| `fishhawk_send_crew_message` | | live |
| `fishhawk_read_crew_messages` | | live |
| `fishhawk_hold_dispatch` | `hold_dispatch` | live |
| `fishhawk_promote_queued_stage` | `promotion` | live |
| `fishhawk_promote_merge_queue_entry` | `promotion` | live |
| `fishhawk_all_stop` | `all_stop` | live |

A tool is live only if every REST route it dials is a live route entry.
`fishhawk_list_audit` dials only `GET /v0/runs/{run_id}/audit`;
`fishhawk_hold_dispatch` dials only `POST /v0/runs/{run_id}/dispatch-hold`.
`fishhawk_promote_merge_queue_entry` dials only `POST
/v0/runs/{run_id}/merge-queue/promote`; `fishhawk_promote_queued_stage`
dials `POST /v0/stages/{stage_id}/concurrency/promote` and, for its next
action, `GET /v0/runs/{run_id}/stages` (#6019).
`fishhawk_all_stop` dials only `GET /v0/all-stop`, `POST
/v0/all-stop/engage` and `POST /v0/all-stop/release`. The tool and routes
require `all_stop` (`watch_grant_not_held` without it). Engage requires
a future expiry within `FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY` (default 24h).
Expiry alerts the captain if still engaged and keeps admission blocked.
The engagement alert is independent of the run audience. Run notices give
the reason by reference. A tenant cannot follow that reference to an
untenanted act or read its captain message (#6635), but sees the stop ID,
expiry and guidance. Only the owning generation can release as watch.
A configured applicable lease blocks watch release with 403
`watch_all_stop_release_charter_lease`. An unverifiable check returns 503
`charter_lease_unverifiable`. Without a reader the check is inactive.
`fishhawk_get_watch_status` dials `GET /v0/repos/{owner}/{name}/watch-status`
and `fishhawk_await_watch_events` dials `.../watch-events` (#5845).
`fishhawk_send_crew_message` dials `POST /v0/crew-messages`, and
`fishhawk_read_crew_messages` dials `GET /v0/crew-messages?repository=` and
`GET /v0/crew-messages/{sequence}`. A `fishhawk_read_crew_messages` listing
by `run_id`, `issue_ref` or `decision_record_id` dials the same list route
without the seat's `repository`, so the fence refuses it
`watch_repository_mismatch`.

**Read confinement (#5845, ADR-151 D1/D3).** The `repository_path` fence is
the first refusal. Behind it, the watch reads' handler
(`authorizeWatchRead` in `backend/internal/server/watch_status.go`) confines
a watch subject to its seat's repository as defense in depth: another
repository, or a watch subject with no seat on the request, is 403
`repo_forbidden`. Every run and campaign row needs an EXACT account match,
and a referenced run in another repository is omitted. Account- and
host-wide state is withheld and named in `unavailable[]` with reason
`withheld`: `host_dispatchers[]` (and the events `snapshots.runners`,
`snapshots.dispatchers` and `snapshots.host_thresholds`), an item's
`awaiting.host_dispatcher` `daily_cap`, `spawns_today`, `last_heartbeat_at`
and `budget_source`, and `limit`, `position` and `other_holders` of a
host-scoped concurrency group (`host:*`, `local-implement:*`,
`local-verify:*`). The seat's own stages keep their dispatcher state and
cause (`state`, `host`, the refusal fields, `tick_failure_code`,
`cap_resets_at`, `stranded_stages` and `dispatcher_blocked_stages`) and its
own holders. The full contract is the "Watch seat" paragraph under each
read in `backend/internal/server/docs/endpoints.md`.
The watch's own stage promote on a host-scoped group (#6019) follows the
same rule: its 200 and `promoted:false` bodies, the tool's message and the
`stage_concurrency_promoted` act row withhold `limit`, `old_position`,
`new_position` and `holders[]`.
A lookout seat, on either anchor (`first_officer/` subjects), stays refused
the reads `watch_status_subject_forbidden`.
`fishhawk_get_run_status` also reads routes outside the table, so it is not
listed. `fishhawk_request_specialist_job` stays off the list even after
`verification_jobs` goes live, because it spawns a runner on the daemon host
(the first-officer seat precedent).

## Store (`watch_seats`, migration 0123)

- **One live seat** per (account, repository): a partial UNIQUE index over
  rows with `retired_at IS NULL`. A re-attach inserts a new row with the next
  `generation`. Both unique indexes key on `COALESCE(account_id, nil UUID)`,
  so untenanted seats collide too. `Attach` maps either index's violation to
  `ErrSeatExists`.
- **Immutable.** The `watch_seats_refuse_update` trigger refuses a change to
  any attach fact and any change to a retired row. The only legal UPDATE
  retires a live row once.
- **Account partition.** Every method takes the caller's account and matches
  it EXACTLY, inside `postgres.WithTenant` and with an explicit account WHERE
  (the runtime superuser bypasses RLS). `GetByToken(account, token)` resolves
  only a seat in the token's own partition.
- **Revocation input.** `Seat.TokenID` is the seat's own token (UNIQUE). Every
  retirement path revokes exactly that token. Never sweep the subject: the
  api-token subject lookup has no account predicate.
- **Retire.** `Retire` takes the seat gate, locks the row FOR UPDATE and sets
  `retired_at` once. An
  already-retired seat returns that seat and `ErrSeatRetired`, unchanged.
  `RetireLive(account, repository, eventSequence, ...)` is the captain hook's
  verb. It retires the live seat only when the seat's `captain_sequence` is
  BELOW the event's sequence. Otherwise it returns `ErrSeatNewerThanEvent`,
  so a delayed hook never retires a seat that the new captain attached.
- **Clock domain.** `attached_at` and `retired_at` come from the database
  clock (`clock_timestamp()`). `retired_at` is read after the row lock is
  held.

## `WithLiveSeat`: the ADR-151 D1 retirement race

`WithLiveSeat(account, seatID, fn)` locks the seat FOR SHARE. It returns
`ErrSeatRetired` when the seat is retired (`ErrNotFound` when absent), and
otherwise runs `fn(ctx, tx, seat)` in the same transaction, committing on
success. FOR SHARE conflicts with `Retire`'s FOR UPDATE. A retire waits until
every in-flight `fn` commits. A call queued behind a retire re-reads the row
once the retire commits and is refused. So an act committed under
`WithLiveSeat` either commits before `retired_at` or is refused.
`TestPostgresRepository_WithLiveSeatRetireRace` proves this.

**The stop stays live.** PostgreSQL row locks are not writer-fair: a new FOR
SHARE joins the current share holders while a FOR UPDATE waits, so gapless
overlapping acts could starve a retire indefinitely. Every `Retire` and
`RetireLive` therefore takes a per-(account, repository) advisory gate
(`pg_advisory_xact_lock`) exclusive, and every `WithLiveSeat` takes it shared
(`pg_advisory_xact_lock_shared`), BEFORE its row lock and in the same
transaction. The advisory-lock queue is fair: an act that starts after a
retire began waiting queues behind the retire, so the retire waits only for
the acts already in flight. The key is `seatGateKey`
(sha256 over `fishhawk:watch-seat:`, the account and the repository; the
repository is an immutable attach fact).
`TestPostgresRepository_RetireIsNotStarvedByOverlappingActs` proves the
bound for both verbs.

The grant verbs and the advisory answer below commit under this gate.
`MemoryRepository.WithLiveSeat` gives the same exclusion with a nil `pgx.Tx`.

### Advisory answers under the live seat (#6188)

After ordinary stage and page work, `plan_submitted` and
`scope_amendment_pending` use a read-only probe for a live seat in the
run's exact repository and account. The captain subject and assignment
sequence must still match. The probe never retires a seat. The server
reconfirms the seat id, generation, binding and captain before recording.
An expired probe gets one bounded confirmation to report `unknown/check_timeout`.
An unconfirmed or lost seat produces neither answer nor notice. Neither
watch status overlap nor these checks require `verification_jobs`.

`WithLiveSeat` protects the hold read and `watch_clearance_answered` append
on one transaction. The shared gate and seat row precede subject and ancestor
locks in UUID order. All run locks share two seconds from entry to
`WithLiveSeat`, ending at least 100 ms before the row deadline. From callback
entry through commit, `ClearanceFnBudget` (5 s) or the row deadline applies,
whichever comes first. No repository session lock is taken. Retirement can
wait for this transaction but does not wait for delivery.

The watch seat and authorized operators can read this INTERNAL row on the run.
Run-bound readers cannot. The answer records exact-account ids and counts,
never paths. Two runs with no account share a partition. An account-bound
run counts a code peer without an account anonymously. The captain notice
uses the subject's partition. If the answer write fails, the notice cites
only the run and warns of a possible repeat. See `server/docs/crew.md` for
triage and `TestWatchClearanceVisibilityPG` for the read boundaries.

The check is advisory. The captain or a watch granted `hold_dispatch` can
set a hold explicitly with `fishhawk_hold_dispatch`. A recommendation can
arrive after the next stage starts. A hold then stops only later stages.
ADR-151 D4’s automatic `until_merged` hold for confirmed overlap with the
`hold_dispatch` grant follows in #6632.

## `WithLiveSeatClearance`: dormant hold and release path (#6036)

`WithLiveSeatClearance(account, seatID, repository, fn)` wraps `WithLiveSeat`
in one advisory lock per (account, repository). The dormant act path in
`server/watch_clearance_commit.go` re-reads peer holds and serializes changes
to prevent two concurrent reciprocal holds. Neither advisory trigger uses it.

- **ADR-108 shape.** The lock is a `pglock.WithSessionLock` session lock on
  the pool's ONE `pglock.BudgetFor(pool)` budget, taken in
  `NewPostgresRepository`. It adds no private connection budget, and the
  `pglock.ReservedConns` reserve stays intact. A holder uses one lock
  connection plus one fn connection: `WithLiveSeat`'s transaction. `fn`
  does every locked read and write on that `tx`
  (`audit.ListForRunByCategoryTx` reads peer chains on it). It never
  acquires from the pool, never takes another pglock lock (the context
  carries pglock's nesting marker, so one is refused `ErrNestedLock`) and
  never calls back into the store.
- **Key.** `clearanceLockKey` is the first 8 bytes of sha256 over
  `fishhawk:watch-clearance:`, the account UUID (or the literal
  `untenanted`), `0x00` and the repository. It is computed in Go, so an
  untenanted call has a key of its own, never a NULL one. It uses the
  `seatGateKey` encoding under its own prefix. Disjointness from the seat
  gate is load-bearing: the holder's own transaction takes the seat gate
  SHARED while its session holds this key EXCLUSIVE.
  `TestClearanceLockKey` pins both.
- **Order.** Clearance lock, then (in fn's transaction) the shared seat
  gate, the seat row FOR SHARE, then the row locks fn takes. The hold verb
  and `Retire` never take the clearance lock, so no cycle exists.
- **Wait.** The budget slot, connection and try-lock poll run on the
  caller's context, bounded by `ClearanceLockWait` (5s). A call that never
  held the lock (the wait ended, the budget stayed full, the pool is below
  `pglock.MinPoolConns`, or the call is nested) returns an error wrapping
  `ErrClearanceLockUnavailable` and pglock's or the context's error, and fn
  never ran. The clearance maps that to unknown /
  `clearance_lock_unavailable`, never to a clearance. A cancelled waiter
  returns within one `pglock.Poll` and holds no connection.
- **fn budget and commit.** Once the lock is held, BEGIN, the seat reads,
  fn and COMMIT run on a context that keeps pglock's values, drops the
  caller's cancellation and is bounded by `ClearanceFnBudget` (5s, also the
  pglock `FnTimeout`). The caller can abandon the wait, but it cannot abandon
  a transaction that holds the lock. A nil return therefore means COMMIT
  succeeded, and an outcome is claimed only from a nil return (V7). A
  non-nil return after the lock was held is fn's, the transaction's or
  `pglock.ErrLockLapsed`. A lapse means fn's writes committed, but the
  exclusion may have lapsed, so the clearance reports unknown /
  `clearance_lock_lapsed` (never `commit_failed`) and still runs the
  committed row's notice and delay calls.
- **Repository check.** `repository` must be the seat's, because the lock
  is keyed by it. Otherwise the call returns `ErrClearanceRepositoryMismatch`
  and fn never runs.
- **Memory.** `MemoryRepository` keeps one 1-slot channel per (account,
  repository). The wait is cancellable and bounded the same way, fn runs on
  the same detached context with a nil `pgx.Tx`, and there is no connection
  budget.

Pins (`store_test.go`; the Postgres ones use two pools on one database, so
one pool's budget never masks the lock):
`TestWithLiveSeatClearance_SerializesPerRepository` (tenanted and
untenanted), `_RetiredSeat`, `_RepositoryMismatch`, `_LockRefusals`,
`_CancelledWaiterReleases`, `_FnDeadlineDetached`,
`_CommitSurvivesCallerCancel`, `_SaturationProgressesOrRefuses` (MaxConns+2
callers on a production-sized pool: each commits or is refused within the
stated bound, connections stay within the pglock budget, and an unrelated
query completes), `_PglockHoldersShareTheBudget` (pglock holders beside
clearance callers), and `TestMemoryWithLiveSeatClearance_Serializes`.
