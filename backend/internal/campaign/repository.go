package campaign

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ErrNotFound signals a missing campaign or campaign item. The Postgres
// adapter translates pgx.ErrNoRows into this; callers can errors.Is against
// it without depending on the database driver. Mirrors run.ErrNotFound.
var ErrNotFound = errors.New("not found")

// ErrCampaignNotFound and ErrCampaignItemNotFound REFINE ErrNotFound for the
// multi-row methods (today: ReopenCampaignForItemRestart), which can miss on
// EITHER the campaign row or the item row. Both WRAP ErrNotFound, so every
// existing `errors.Is(err, ErrNotFound)` caller is unaffected; a caller that
// needs to report WHICH row was missing — so a campaign-shaped miss is never
// reported under an item-shaped error code — errors.Is against the specific
// sentinel first and falls back to the umbrella.
//
// An item that exists but belongs to a DIFFERENT campaign is reported as
// ErrCampaignItemNotFound: from the named campaign's perspective that item
// does not exist, which is exactly what the item-shaped code says.
var (
	ErrCampaignNotFound     = fmt.Errorf("campaign: %w", ErrNotFound)
	ErrCampaignItemNotFound = fmt.Errorf("campaign item: %w", ErrNotFound)
)

// ErrGroomingOrderSuperseded is returned by CreateCampaign when a
// GroomingGuard was supplied and the guarded INSERT wrote no row — i.e. a
// strictly-newer approved grooming run of the same (repo, workflow, account,
// installation) as the source run was VISIBLE to the guard's subquery, so the
// campaign's source order had already been superseded (E54.17 / #2817).
//
// HONEST GUARANTEE (the guard is evaluated under the INSERT statement's Read
// Committed snapshot): any superseding approval COMMITTED BEFORE THE GUARDED
// STATEMENT BEGAN prevents creation and leaves no campaign row; an approval that
// commits AFTER the statement began is LATER than the campaign, not a
// supersession of it. This is NOT whole-request serializability, and it does NOT
// claim that no approval can land between predicate evaluation and the row
// write — the point is narrower and true: guard evaluation and the row commit
// are ONE statement under ONE snapshot, so the seconds-wide check-to-persist
// window (a forge round-trip) is collapsed to the duration of that one
// statement.
var ErrGroomingOrderSuperseded = errors.New("campaign: grooming order superseded before the campaign was created")

// GroomingCurrencyGuard carries the source grooming run's identity so
// CreateCampaign can decide the campaign's currency INSIDE the campaign row's
// own INSERT rather than in a check-then-act window ahead of it (E54.17 /
// #2817). When CreateCampaignParams.GroomingGuard is non-nil the guarded INSERT
// creates the row only WHERE NOT EXISTS a strictly-newer approved grooming run
// of the same (Repo, WorkflowID, AccountID, InstallationID); a zero-row result
// maps to ErrGroomingOrderSuperseded.
//
// THIS PREDICATE MIRRORS THE SERVER'S newerApprovedGroomingRun EXACTLY and the
// two must change together: the same strict (created_at, id) total order as
// groomingRunPrecedes (so the source run never supersedes itself), and the same
// exact-match tenancy as sameGroomingTenant — an empty AccountID matches only
// another unset account and a nil InstallationID matches only another nil
// installation (SQL `IS NOT DISTINCT FROM`), NOT every row. A drift between the
// two definitions would let the handler's pre-scan and the atomic guard disagree
// about what "superseded" means.
type GroomingCurrencyGuard struct {
	// SourceRunID is the grooming run whose ratified order this campaign is
	// built from. It is excluded from the superseding set (a run never
	// supersedes itself) and anchors the strict (created_at, id) comparison.
	SourceRunID uuid.UUID
	// Repo / WorkflowID scope the superseding set: only a run of the SAME
	// grooming workflow on the SAME repo can supersede this order.
	Repo       string
	WorkflowID string
	// AccountID is the source run's tenant account ("" for an untenanted run).
	// Matched EXACTLY: "" matches only another untenanted run, never every row.
	AccountID string
	// SourceInstallationID is the source run's forge installation (nil for none),
	// a mirror of the run row's nullable installation_id column (ADR-057 owns the
	// column's type; this follows it). Matched EXACTLY the same way, via SQL
	// `IS NOT DISTINCT FROM`.
	SourceInstallationID *int64
	// SourceCreatedAt anchors the strict (created_at, id) newer-than comparison.
	SourceCreatedAt time.Time
}

// CreateCampaignParams are the inputs needed to insert a new campaign.
//
// PausePolicy is OPTIONAL: a zero value is normalized to
// PausePolicyPauseCampaign by the adapter before insert (and by
// campaign.Persist before it builds these params), so callers that do not set
// a policy get the conservative block-the-campaign default and the column
// CHECK is never handed an empty string.
type CreateCampaignParams struct {
	Repo        string
	EpicRef     string
	PausePolicy PausePolicy
	// OperatorAgent is the OPTIONAL campaign-level delegation override, carried
	// as raw JSONB bytes (E25.12). Nil persists as NULL — no override. The
	// campaign package never interprets these bytes; the server validates them
	// against spec.OperatorAgent before they reach here.
	OperatorAgent []byte
	// IdempotencyKey, when non-nil, makes the create idempotent against
	// (Repo, *IdempotencyKey): a duplicate insert conflicts at the partial
	// unique index. The server resolves an Idempotency-Key header to the
	// existing campaign via GetCampaignByIdempotencyKey before insert (E25.13 /
	// #1455). Nil = no key (the unchanged default); mirrors
	// run.CreateRunParams.IdempotencyKey.
	IdempotencyKey *string
	// WorkingDir is the OPTIONAL campaign-level checkout binding (E48.87 /
	// #2527) every item run minted from the campaign inherits. Empty persists as
	// the '' no-binding default. Carried verbatim: absolute-path validation is
	// the caller's (the REST handler / MCP tool), not this package's.
	WorkingDir string
	// GroomingSource is the OPTIONAL durable provenance block for a campaign
	// created from an approved grooming order (E54.6 / #2238), carried as raw
	// JSONB bytes and written by the campaigns INSERT itself so the campaign row
	// and its provenance are created atomically. Nil persists as NULL — not
	// grooming-sourced. The campaign package never interprets these bytes.
	GroomingSource []byte
	// RunnerKind is the OPTIONAL campaign-level runner kind (#4485) every item
	// run minted from the campaign inherits. Empty persists as the '' not-recorded
	// default. Carried verbatim: validation against the known runner kinds is the
	// caller's (the REST handler), not this package's.
	RunnerKind string
	// GroomingGuard is the OPTIONAL grooming-currency guard (E54.17 / #2817).
	// Nil (the unchanged default for every epic_ref / explicit-items /
	// allow_superseded campaign) takes the byte-identical unguarded CreateCampaign
	// path. Non-nil routes to the guarded INSERT, which creates the row only when
	// no strictly-newer approved grooming run has superseded the source order;
	// a refusal returns ErrGroomingOrderSuperseded and writes NOTHING.
	GroomingGuard *GroomingCurrencyGuard
}

// CreateCampaignItemParams are the inputs needed to insert a new campaign
// item. RunID is intentionally absent: an item is created unlinked and the
// run is attached later via SetCampaignItemRun, mirroring how a run's PR URL
// is backfilled after the implement artifact lands.
type CreateCampaignItemParams struct {
	CampaignID uuid.UUID
	IssueRef   string
	DependsOn  []string
	// Autonomy is the item's autonomy tier (low|medium|high), persisted to the
	// campaign_items.autonomy column. CreateCampaignItem normalizes it, so ""
	// or an out-of-set value persists as the built-in medium (ADR-069 decision
	// 4, #5316); an unlabelled child normally arrives already carrying the
	// repository conventions' default. The column CHECK still admits '' only
	// for legacy rows.
	Autonomy string
	// Position is the item's 0-based place in the campaign queue, persisted to
	// campaign_items.queue_position (migration 0074). The caller assigns dense
	// ascending positions from the assembled item order; the column is not
	// unique, so a duplicate position degrades to the retained (created_at, id)
	// tiebreak rather than failing the insert.
	Position int
}

// AppendCampaignItemsParams is the input to Repository.AppendCampaignItems
// (E86.47 / #4358): new items to insert into an existing campaign plus
// add-only depends_on additions to existing members.
type AppendCampaignItemsParams struct {
	CampaignID uuid.UUID
	// NewItems are the items to insert. CampaignID and Position are assigned
	// by the adapter: Position is max(existing queue_position)+1+i, so appended
	// items queue after every existing item in request order — except an
	// EXPEDITED item (Expedite non-nil), which takes ExpeditedHeadPosition
	// (min(existing)-1, possibly negative) and heads the queue.
	NewItems []CreateCampaignItemParams
	// AddDependencies maps an EXISTING item id to depends_on refs to ADD. The
	// write is the monotone MergeDependsOn union: no persisted edge is ever
	// removed. An addition is applied only while the item is pending/blocked
	// with no run; a started item is reported in SkippedStarted and untouched.
	// A ref naming one of the item's RECORDED dropped edges (#4512) is skipped
	// under the item lock (FilterDroppedAdditions), so an operator drop is
	// never re-added; an addition left empty writes nothing.
	AddDependencies map[uuid.UUID][]string
	// AllowExternal admits a NEW item's depends_on edge onto a non-member
	// issue (held until released). False refuses it ErrExternalDependency.
	AllowExternal bool
	// Expedite, when non-nil, makes this an EXPEDITED (hotfix) append (#4234):
	// exactly one new item, no additions (ValidateExpedite, ErrExpediteInvalid),
	// placed at the head of the queue with its campaign_item_expedites row, and
	// — when Expedite.Hold is set — a dispatch hold, refused with
	// ErrDispatchHoldActive when the campaign already holds one. All of it is
	// written inside the same transaction, before Record.
	Expedite *ExpediteParams
	// Record, when non-nil, is called INSIDE the transaction after every write
	// and before commit. A non-nil error rolls the whole transaction back and
	// AppendCampaignItems returns it wrapped in ErrAppendUnrecorded, so an
	// unrecordable change writes nothing.
	Record func(ctx context.Context, out AppendOutcome) error
}

// AppliedAddition is one depends_on addition AppendCampaignItems wrote: Refs
// are the refs newly added (the union minus what was already persisted).
type AppliedAddition struct {
	ItemID   uuid.UUID
	IssueRef string
	Refs     []string
}

// AppendOutcome is what AppendCampaignItems wrote.
type AppendOutcome struct {
	// Campaign is the campaign row as locked by the transaction.
	Campaign *Campaign
	// Created are the inserted items, in NewItems order.
	Created []*Item
	// Added are the depends_on additions that changed a row.
	Added []AppliedAddition
	// SkippedStarted are the refs of items an addition targeted that had
	// already started (not pending/blocked, or carrying a run): never touched.
	SkippedStarted []string
	// Hold is the dispatch hold an expedited append placed; nil otherwise.
	Hold *DispatchHold
}

// DropCampaignItemDependenciesParams is the input to
// Repository.DropCampaignItemDependencies (#4512): the named held depends_on
// edges to release from one not-yet-started item.
type DropCampaignItemDependenciesParams struct {
	CampaignID uuid.UUID
	ItemID     uuid.UUID
	// Refs are the exact depends_on refs to drop. Each must be canonical,
	// distinct and held by the item, and must classify as external or
	// cancelled_member (ClassifyDrop); the drop is all or nothing.
	Refs []string
	// DroppedAt stamps each campaign_item_dropped_dependencies row. It is a
	// fishhawkd-clock value, never Postgres now(); zero is ErrDropInvalid.
	DroppedAt time.Time
	// Record is called INSIDE the transaction after every write and before
	// commit. It is REQUIRED (nil is ErrDropInvalid): a non-nil error rolls
	// the whole transaction back and the drop returns it wrapped in
	// ErrDropUnrecorded, so no edge is released that its audit row does not
	// describe.
	Record func(ctx context.Context, out DropOutcome) error
}

// DropOutcome is what DropCampaignItemDependencies wrote.
type DropOutcome struct {
	// Campaign is the campaign row as locked by the transaction.
	Campaign *Campaign
	// Item is the item AFTER the drop (its depends_on without the refs).
	Item *Item
	// Dropped are the released edges, in request order, each with its shape.
	Dropped []DroppedDependency
	// DependsOnBefore is the item's persisted depends_on before the drop.
	DependsOnBefore []string
}

// ListCampaignsFilter scopes a ListCampaigns query. Empty strings mean "no
// constraint" — same convention as run.ListRunsFilter and the underlying
// SQL. Limit must be > 0; Offset must be >= 0.
type ListCampaignsFilter struct {
	Repo  string
	State string
	// AccountID scopes the listing to a tenant workspace account
	// (ADR-057 / #1830). Empty = no constraint, mirroring
	// run.ListRunsFilter.AccountID. When set, the query keeps rows whose
	// account_id equals it OR whose account_id is NULL (untenanted
	// campaigns stay visible — the #1829 NULL-allow window) — the
	// account-scoped list contract the /v0/campaigns handler enforces
	// against the caller's Identity.AccountID.
	AccountID string
	Limit     int
	Offset    int
}

// --- Item start claims (#5266) ---

// Starters a StartClaim may name. The campaign_item_start_claims.starter
// column CHECK (migration 0119) admits exactly these two values.
const (
	// StarterOperator is the operator item start
	// (POST /v0/campaigns/{campaign_id}/runs).
	StarterOperator = "operator"
	// StarterCampaignDriver is the backend campaign driver's auto-start.
	StarterCampaignDriver = "campaign_driver"
)

// Item start claim lifetime and the budgets that keep a LIVE starter's claim
// from being stolen (#5266).
//
// ItemStartBudget bounds the start a claimant runs after it claims: the mint,
// the claimed link and the running transition. ItemStartCleanupBudget bounds
// the cleanup a failed start runs: the transition-failure unlink, the claim
// release, the run cancel and the abandon audit append. Cleanup runs on its
// OWN context, context.WithTimeout(context.WithoutCancel(ctx),
// ItemStartCleanupBudget), created where cleanup begins and never derived from
// the start's possibly expired context, so a start that used up its budget
// still releases, cancels and records.
//
// THE INVARIANT: the worst-case post-claim wall clock, ItemStartWorstCase
// (ItemStartBudget + ItemStartCleanupBudget, 4m30s), is under HALF of
// ItemStartClaimTTL, so a live starter's claim cannot expire under it unless
// the process stalls for more than the remaining 5m30s past its own
// deadlines. Even then the claim-bound link refuses StartConflictClaimLost, so
// the item still gets exactly one linked run.
// TestItemStartBudgets_WorstCasePostClaimUnderHalfTheClaimTTL pins the ratio.
// A crashed starter blocks its item for at most ItemStartClaimTTL.
const (
	ItemStartClaimTTL      = 10 * time.Minute
	ItemStartBudget        = 4 * time.Minute
	ItemStartCleanupBudget = 30 * time.Second
	ItemStartWorstCase     = ItemStartBudget + ItemStartCleanupBudget
)

// ErrStartClaimInvalid is returned by ClaimCampaignItemStart and
// LinkClaimedCampaignItemRun for malformed params (an unknown starter, a nil
// clock or a zero clock reading, a nil claim or run id). Nothing is written.
var ErrStartClaimInvalid = errors.New("campaign: invalid item start claim params")

// StartClaim is a campaign_item_start_claims row: a starter's TTL reservation
// of an item, taken BEFORE it mints a run so a losing starter never mints
// (#5266). ClaimedAt and ExpiresAt are fishhawkd-clock values, compared only
// against the caller's own clock (docs/agents/testing.md, #3048).
type StartClaim struct {
	ItemID    uuid.UUID
	ClaimID   uuid.UUID
	Starter   string
	ClaimedAt time.Time
	ExpiresAt time.Time
}

// Covers reports whether the claim's remaining lifetime at now is at least
// need. A starter checks it BEFORE minting with need = its start budget plus
// its cleanup budget (ItemStartWorstCase in production); a claim that does
// not cover the post-claim work is released and the start refused rather than
// minted under a claim that could expire mid-start (#5266 X4).
func (c *StartClaim) Covers(now time.Time, need time.Duration) bool {
	if c == nil {
		return false
	}
	return c.ExpiresAt.Sub(now) >= need
}

// ClaimCampaignItemStartParams is the input to
// Repository.ClaimCampaignItemStart.
type ClaimCampaignItemStartParams struct {
	ItemID uuid.UUID
	// Starter is StarterOperator or StarterCampaignDriver.
	Starter string
	// Clock is the caller's (fishhawkd) clock. The adapter reads it ONCE,
	// AFTER the item row lock is granted, and stamps ClaimedAt from that
	// reading and ExpiresAt = ClaimedAt + ItemStartClaimTTL (#5266 X4). A
	// claimant that waited on the lock therefore gets a full TTL from the
	// moment it actually holds the item, and the expiry comparison against a
	// live claim uses the same post-lock reading.
	Clock func() time.Time
}

// LinkClaimedCampaignItemRunParams is the input to
// Repository.LinkClaimedCampaignItemRun.
type LinkClaimedCampaignItemRunParams struct {
	ItemID  uuid.UUID
	ClaimID uuid.UUID
	RunID   uuid.UUID
}

// StartConflictReason says why an item start claim or claimed link was
// refused.
type StartConflictReason string

const (
	// StartConflictLinked means the item already has a run (WinnerRunID).
	StartConflictLinked StartConflictReason = "linked"
	// StartConflictClaimed means another live claim holds the item (HeldClaim).
	StartConflictClaimed StartConflictReason = "claimed"
	// StartConflictClaimLost means this starter's claim was replaced or released
	// before its link; HeldClaim is the replacing claim when one exists.
	StartConflictClaimLost StartConflictReason = "claim_lost"
)

// ItemStartConflictError is the refusal ClaimCampaignItemStart and
// LinkClaimedCampaignItemRun return when another starter owns the item.
// Match it with errors.As. Nothing is written on a refusal.
type ItemStartConflictError struct {
	ItemID uuid.UUID
	Reason StartConflictReason
	// WinnerRunID is the run the item is linked to (StartConflictLinked).
	WinnerRunID *uuid.UUID
	// HeldClaim is the claim holding the item (StartConflictClaimed, and
	// StartConflictClaimLost when another claim replaced this one).
	HeldClaim *StartClaim
}

func (e *ItemStartConflictError) Error() string {
	msg := fmt.Sprintf("campaign item %s start refused: %s", e.ItemID, e.Reason)
	if e.WinnerRunID != nil {
		msg += fmt.Sprintf(" (linked to run %s)", *e.WinnerRunID)
	}
	if e.HeldClaim != nil {
		msg += fmt.Sprintf(" (held by %s claim %s until %s)",
			e.HeldClaim.Starter, e.HeldClaim.ClaimID, e.HeldClaim.ExpiresAt.UTC().Format(time.RFC3339Nano))
	}
	return msg
}

// Repository persists campaigns and campaign items and applies
// state-machine transitions atomically.
//
// Implementations MUST guarantee that two concurrent transition calls
// observing the same prior state cannot both succeed. The Postgres adapter
// does this with row-level SELECT … FOR UPDATE inside a transaction; in-
// memory test fakes use a mutex. This is the same atomicity contract as
// run.Repository.
type Repository interface {
	// AccountGetter is a REQUIRED part of the interface (E44.11 / #2074):
	// every Repository implementation MUST be able to resolve a campaign's
	// owning tenant account, so the ownership gate can never be skipped by
	// a repo that happens not to carry the method.
	AccountGetter

	CreateCampaign(ctx context.Context, p CreateCampaignParams) (*Campaign, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (*Campaign, error)

	// GetCampaignByIdempotencyKey returns the existing campaign for
	// (repo, key) if one exists. Used by POST /v0/campaigns to resolve an
	// Idempotency-Key header to an already-created campaign. Returns
	// ErrNotFound when no row matches. Mirrors
	// run.Repository.GetRunByIdempotencyKey.
	GetCampaignByIdempotencyKey(ctx context.Context, repo, key string) (*Campaign, error)

	// ListCampaigns returns campaigns matching filter, ordered created_at
	// DESC with an id tiebreak. Caller owns the pagination math; this
	// method just hands back the page.
	ListCampaigns(ctx context.Context, f ListCampaignsFilter) ([]*Campaign, error)

	// TransitionCampaign moves a campaign to the target state. Returns
	// InvalidTransitionError if the campaign is in a state from which the
	// target is not reachable. Same-state (idempotent) calls return the
	// unchanged campaign.
	TransitionCampaign(ctx context.Context, id uuid.UUID, to State) (*Campaign, error)

	CreateCampaignItem(ctx context.Context, p CreateCampaignItemParams) (*Item, error)
	GetCampaignItem(ctx context.Context, id uuid.UUID) (*Item, error)

	// ListCampaignItemsForCampaign returns every item of a campaign in QUEUE
	// ORDER: queue_position ASC, then the historical (created_at, id) tiebreak.
	// queue_position is the durable assembled order (migration 0074) — for a
	// grooming-sourced campaign it is the ratified rank order — and this is the
	// order the engine's readiness partition is built in.
	ListCampaignItemsForCampaign(ctx context.Context, campaignID uuid.UUID) ([]*Item, error)

	// ListCampaignItemsForRun returns every campaign item linked to a run
	// via run_id — the reverse-discovery query ("which campaign owns this
	// run") served by the campaign_items_run_idx index. Empty (not an
	// error) when no item references the run.
	ListCampaignItemsForRun(ctx context.Context, runID uuid.UUID) ([]*Item, error)

	// SetCampaignItemRun attaches (or clears) the run linkage on an item.
	// Idempotent: setting the same run twice is a no-op against
	// updated_at. Returns ErrNotFound when the item doesn't exist.
	// It is UNCONDITIONAL — it ignores item start claims — and stays the path
	// for the unlink (nil), the operator restart reset and the reconcile
	// relink; a fresh start links through LinkClaimedCampaignItemRun (#5266).
	SetCampaignItemRun(ctx context.Context, itemID uuid.UUID, runID *uuid.UUID) (*Item, error)

	// ClaimCampaignItemStart reserves an item for one starter BEFORE it mints
	// a run (#5266), so a losing starter never creates a run the host
	// dispatcher could admit. LOCK ORDER is the package one: the
	// campaign_items row (SELECT … FOR UPDATE), then the claim row. Under the
	// item lock it reads p.Clock once (#5266 X4) and:
	//
	//   - item missing                   -> ErrNotFound
	//   - item already linked to a run   -> *ItemStartConflictError{StartConflictLinked, WinnerRunID}
	//   - a live claim (expires_at > now) -> *ItemStartConflictError{StartConflictClaimed, HeldClaim}
	//   - otherwise inserts a fresh claim, or REPLACES an expired one (crash
	//     recovery), stamped ClaimedAt = now, ExpiresAt = now + ItemStartClaimTTL.
	//
	// A claimant that waited on the item lock behind a committing link reads
	// the committed row and refuses linked. An unknown starter, a nil clock or
	// a zero reading is ErrStartClaimInvalid (the first two before any read).
	ClaimCampaignItemStart(ctx context.Context, p ClaimCampaignItemStartParams) (*StartClaim, error)

	// LinkClaimedCampaignItemRun links a minted run to the item ONLY while the
	// caller still holds its claim, consuming the claim in the same
	// transaction (#5266). LOCK ORDER: the item row, then the claim row.
	//
	//   - item missing                        -> ErrNotFound
	//   - item linked to p.RunID              -> idempotent re-link: deletes the
	//     caller's claim row (if still present) and returns the item
	//   - item linked to another run          -> *ItemStartConflictError{StartConflictLinked, WinnerRunID}
	//   - the caller's claim row is gone      -> *ItemStartConflictError{StartConflictClaimLost, HeldClaim (the replacer, when one exists)}
	//   - otherwise deletes the claim and sets run_id = p.RunID.
	//
	// An EXPIRED claim that nobody replaced still links: expiry only lets
	// ANOTHER claimant replace it. A nil ClaimID or RunID is
	// ErrStartClaimInvalid before any read. Unlike the item read paths, the
	// returned item does not carry Item.Expedite (like SetCampaignItemRun).
	LinkClaimedCampaignItemRun(ctx context.Context, p LinkClaimedCampaignItemRunParams) (*Item, error)

	// ReleaseCampaignItemStart deletes the caller's claim (item_id AND
	// claim_id), freeing the item for the next starter. Idempotent and
	// claim-scoped: a claim already consumed by a link, already released, or
	// replaced by another starter's claim is left alone and nil is returned.
	// It is one DELETE that touches only the claim row, so it never holds a
	// claim row while waiting on an item row (consistent with the lock order).
	ReleaseCampaignItemStart(ctx context.Context, itemID, claimID uuid.UUID) error

	// SetCampaignItemAutonomy overwrites the item's autonomy tier — the routing
	// metadata re-read from the issue's autonomy:* label on the reconcile-on-read
	// refresh (#2355), so relabelling a child unblocks a campaign parked on
	// attend_human_led instead of the tier staying frozen at assembly time. It
	// NORMALIZES the input to low, medium or high — "" or an out-of-set tier
	// persists as the built-in medium (ADR-069 decision 4, #5316), never "" and
	// never a migration-0049 column CHECK violation. Idempotent when the tier is
	// unchanged (the caller only writes on a real difference, but a same-value
	// write is harmless). Returns ErrNotFound for a missing item. Deliberately
	// NOT a lifecycle transition (autonomy is routing metadata, not state), so —
	// unlike TransitionCampaignItem — it needs no FOR UPDATE state guard.
	SetCampaignItemAutonomy(ctx context.Context, itemID uuid.UUID, autonomy string) (*Item, error)

	// TransitionCampaignItem moves an item to the target state. Returns
	// InvalidTransitionError if the item is in a state from which the
	// target is not reachable. Same-state (idempotent) calls return the
	// unchanged item.
	TransitionCampaignItem(ctx context.Context, id uuid.UUID, to ItemState) (*Item, error)

	// PauseCampaignItem transitions an item running → paused and records the
	// PauseReason, atomically under the same FOR UPDATE lock as the other
	// transitions. Returns InvalidTransitionError if the item is not in a
	// state from which paused is reachable (only running → paused is valid),
	// and ErrNotFound for a missing item. An already-paused item is an
	// idempotent no-op returning the unchanged item (its first PauseReason is
	// preserved). This is the driver's gate-handoff entry point (E25.7).
	PauseCampaignItem(ctx context.Context, id uuid.UUID, reason PauseReason) (*Item, error)

	// RestartCampaignItem resets an item in a restartable state — terminal
	// cancelled or failed, or the non-terminal plan-rejected replanning state
	// (#5379) — back to pending and clears its run link, atomically under the
	// same SELECT … FOR UPDATE lock as the other transitions — the
	// operator-driven restart reset behind fishhawk_start_campaign_item_run
	// (#1729). It deliberately lives OUTSIDE the campaignItemTransitions table
	// (transition.go), which treats every terminal state as terminal
	// (ValidCampaignItemTransition returns false for any terminal `from`) and
	// has no replanning → pending edge: a restart is an operator reset, not a
	// lifecycle transition, so it enforces its OWN guard here — `from` must be
	// in {cancelled, failed, replanning} — and returns InvalidTransitionError
	// for any other state (including running/succeeded/pending/blocked/paused)
	// and ErrNotFound for a missing item. A concurrent second call re-reads the
	// now-pending row under the lock and is rejected. On success the item is
	// pending with run_id NULL, ready to fall through the mint/link/transition
	// path for a fresh run.
	//
	// NOTE ON THE cancelled-vs-failed ASYMMETRY (RESOLVED by #2681): this
	// repository reset admits BOTH cancelled and failed, and the OPERATOR VERB
	// (handleStartCampaignItemRun) now reaches BOTH from-states. A failed item
	// whose siblings are all terminal drives DeriveState to campaign `failed`
	// (engine.go), which this method cannot recover on its own — it resets the
	// item but leaves the campaign terminal. That campaign-plus-item reset is
	// ReopenCampaignForItemRestart's job (below); RestartCampaignItem stays the
	// path for a still-pending/running campaign, where only the item needs
	// resetting. See also SettleCampaignItemOutOfBand — the sibling
	// guard-bypassing terminal transition that settles (rather than restarts) a
	// delivered item.
	RestartCampaignItem(ctx context.Context, id uuid.UUID) (*Item, error)

	// ReopenCampaignForItemRestart reopens a TERMINAL-FAILED campaign and resets
	// one of its restartable-terminal items in ONE transaction: the campaign
	// moves failed -> running AND the item moves {cancelled|failed} -> pending
	// with its run link cleared. It is the recovery primitive behind
	// fishhawk_start_campaign_item_run for the #2681 wedge — a campaign whose
	// LAST unsettled item failed goes terminal (DeriveState: anyFailed &&
	// allTerminal), and a terminal campaign refuses every recovery verb, so the
	// item was unrecoverable inside the campaign.
	//
	// SINGLE TRANSACTION, BOTH ROWS LOCKED. The two mutations are applied inside
	// one transaction holding SELECT … FOR UPDATE row locks on the campaign and
	// then the item (that fixed order — campaign row, then item row — is the
	// package-wide lock order; no other method locks an item before a campaign
	// inside one transaction, so this introduces no lock cycle). That is not
	// cosmetic: reconcileCampaignItemsOnRead runs on EVERY status read
	// (server/campaigns.go), and a running campaign whose every item is still
	// terminal derives straight back to failed. Splitting the pair into two
	// writes would expose exactly that window; one transaction means no
	// concurrent read can ever observe it.
	//
	// It lives OUTSIDE campaignTransitions/campaignItemTransitions
	// (transition.go refuses EVERY transition out of a terminal `from`, for the
	// campaign AND the item) because a reopen-for-restart is an operator
	// recovery, not a lifecycle transition — so, like RestartCampaignItem, it
	// enforces its OWN guards:
	//
	//   - campaign missing                 -> ErrCampaignNotFound
	//   - campaign state != failed         -> InvalidTransitionError{Kind:"campaign"}
	//     (a paused, cancelled, succeeded, running or pending campaign is NEVER
	//     reopened: cancellation and success are verdicts this verb must not
	//     undo, and a non-terminal campaign needs no reopen — RestartCampaignItem
	//     is its path)
	//   - item missing                     -> ErrCampaignItemNotFound
	//   - item owned by another campaign   -> ErrCampaignItemNotFound
	//   - item state not in {cancelled, failed}
	//     -> InvalidTransitionError{Kind:"campaign_item"}
	//
	// On ANY guard failure NOTHING is written — the whole point of the single
	// transaction. A caller may re-read both rows and find them byte-unchanged,
	// including in the case where the campaign guard PASSED and the item guard
	// then rejected (the campaign is still failed).
	ReopenCampaignForItemRestart(ctx context.Context, campaignID, itemID uuid.UUID) (*Campaign, *Item, error)

	// SettleCampaignItemOutOfBand settles a TERMINAL item (cancelled or failed)
	// to succeeded WITHOUT clearing the run link, atomically under the same
	// SELECT … FOR UPDATE lock as the other transitions — the out-of-band-delivery
	// settle behind reconcile-on-read pass 2 (#2029). It is the counterpart to
	// RestartCampaignItem: a re-shaped-then-delivered item whose linked run went
	// terminal-non-succeeded (cancelled/failed) but whose GitHub issue is now
	// closed-as-completed is settled succeeded so its rollup stops blocking
	// dependents and next_actions stops advising a restart of the closed,
	// delivered issue. Like RestartCampaignItem it lives OUTSIDE the
	// campaignItemTransitions table (transition.go), which refuses every terminal
	// `from` (ValidCampaignItemTransition returns false for any terminal state):
	// this is an operator/out-of-band settle, not a lifecycle transition, so it
	// enforces its OWN guard — `from` must be in {cancelled, failed} — and returns
	// InvalidTransitionError for any other state (including running/succeeded/
	// pending/blocked/paused) and ErrNotFound for a missing item. UNLIKE
	// RestartCampaignItem it deliberately RETAINS the run link (the dead run is
	// preserved as provenance to the run that was re-shaped and delivered
	// out-of-band). A concurrent second call re-reads the now-succeeded row under
	// the lock and is rejected.
	// It ALSO stamps the resolved_by provenance marker (ResolvedByIssueClosed)
	// atomically with the state write (#3563), so an out-of-band settle is
	// recorded as issue-closed exactly like the not-yet-run arm below.
	SettleCampaignItemOutOfBand(ctx context.Context, id uuid.UUID) (*Item, error)

	// SettleCampaignItemForClosedIssue settles a NOT-YET-RUN item (pending or
	// blocked), or a plan-rejected replanning item (#5379) whose rejected run is
	// no longer live, off a CLOSED issue and stamps campaign_items.resolved_by =
	// ResolvedByIssueClosed in the SAME statement (#3563 / migration 0085),
	// under the same SELECT … FOR UPDATE lock as the other item transitions.
	//
	// `to` is the issue-closure classifier's target: ItemStateSucceeded for a
	// closed-as-completed issue (delivery recognised out of band) and
	// ItemStateCancelled for a not_planned/duplicate closure (the work was
	// abandoned, never delivered). Both edges are already admitted by
	// campaignItemTransitions, so unlike RestartCampaignItem and
	// SettleCampaignItemOutOfBand this method bypasses NO guard — it exists
	// because the marker must be written ATOMICALLY with the state. A
	// two-statement settle would leave a window in which the item is already
	// cancelled and carries no marker, and in that window campaign.NextEligible
	// offers it as Restartable — start_run on an abandoned issue, the exact
	// thing the marker exists to prevent.
	//
	// Guards: `from` must be in {pending, blocked, replanning} and `to` in
	// {succeeded, cancelled}; any other pair is
	// InvalidTransitionError{Kind:"campaign_item"} and a missing item is
	// ErrNotFound. The run link is never touched, so a replanning item keeps
	// its rejected run as provenance. The marker is always
	// ResolvedByIssueClosed, normalized so an out-of-set value can never trip
	// the migration-0085 CHECK.
	SettleCampaignItemForClosedIssue(ctx context.Context, id uuid.UUID, to ItemState) (*Item, error)

	// AppendCampaignItems inserts p.NewItems into an existing campaign and
	// applies p.AddDependencies to existing not-yet-started items, in ONE
	// transaction (E86.47 / #4358).
	//
	// LOCK ORDER is the package-wide one: the campaign row (SELECT … FOR
	// UPDATE) first, then each addition's item row. Under the campaign lock it
	// re-runs ValidateAppend over the campaign's current items, so a check the
	// caller made before the lock cannot be raced: a missing campaign is
	// ErrCampaignNotFound, a terminal one (cancelled/succeeded/failed)
	// InvalidTransitionError{Kind:"campaign"}, and a malformed ref, duplicate,
	// unadmitted external edge on a NEW item, or a cycle through a NEW node is
	// refused with nothing written.
	//
	// RECORD-BEFORE-COMMIT: p.Record runs inside the transaction after every
	// write; its error rolls everything back (ErrAppendUnrecorded), so no
	// member or edge exists that its audit row does not describe.
	//
	// RECORDED DROPS (#4512): under each addition's item lock the item's
	// recorded dropped edges are read and filtered out of the addition
	// (FilterDroppedAdditions) before the MergeDependsOn union. Every drop
	// writer takes the campaign row lock first, so the record cannot change
	// under this transaction, and an edge dropped after the caller's own
	// pre-filter read is still never re-added. AppendOutcome.Added names only
	// the refs actually written.
	//
	// EXPEDITE (#4234): a non-nil p.Expedite is validated under the lock by
	// ValidateExpedite (ErrExpediteInvalid). The item takes
	// ExpeditedHeadPosition, its campaign_item_expedites row is inserted, and
	// when p.Expedite.Hold is set the campaign's hold row is read FOR UPDATE —
	// an existing hold refuses ErrDispatchHoldActive with nothing written —
	// and the hold is inserted. All of it precedes p.Record, so an
	// unrecordable expedite leaves no item, expedite row or hold.
	AppendCampaignItems(ctx context.Context, p AppendCampaignItemsParams) (*AppendOutcome, error)

	// GetDispatchHold returns the campaign's active dispatch hold, or (nil,
	// nil) when it holds none (#4234). It is a plain read: a hold past its
	// expires_at is still returned until ReleaseDispatchHold deletes it, so the
	// caller decides due-ness with HoldReleaseReason against its own clock.
	GetDispatchHold(ctx context.Context, campaignID uuid.UUID) (*DispatchHold, error)

	// ListDispatchHolds returns the dispatch hold rows of the campaigns in s's
	// account window on s.Repo, ordered by held_at then campaign_id (#4234,
	// #4586): campaigns stamped with s.AccountID plus legacy untenanted
	// (NULL-account) campaigns, and for an empty s.AccountID the NULL-account
	// campaigns only — never every account. A hold on another account's
	// campaign, or on another repository, is not listed. It is a plain read
	// like GetDispatchHold (a hold past its expires_at is still listed),
	// executed inside a transaction scoped to s.AccountID so the campaigns
	// tenant policy cannot hide the stage's own campaign. An invalid scope
	// (ValidateDispatchHoldScope) is refused ErrExpediteInvalid before any
	// read, and a read error is returned, never "no holds", so the caller
	// fails closed. The host-dispatch guard reads it only when a stage's
	// campaign ancestry is unresolvable, to decide whether a hold that could
	// be the stage's own still applies.
	ListDispatchHolds(ctx context.Context, s DispatchHoldScope) ([]*DispatchHold, error)

	// ReleaseDispatchHold deletes the campaign's dispatch hold, RECORDED
	// BEFORE COMMIT (#4234). Lock order is the package-wide one: the campaign
	// row, then the hold row (FOR UPDATE). No hold, or a hold naming a
	// different HotfixItemID, is an idempotent no-op returning (nil, nil) — a
	// concurrent release that won the race leaves the loser nothing to do.
	// Otherwise it deletes the row and calls p.Record before commit; a Record
	// error rolls the delete back and wraps ErrHoldReleaseUnrecorded, so the
	// hold is still active. An unknown reason (ErrExpediteInvalid) or a nil
	// Record (ErrHoldReleaseUnrecorded) is refused before any read. On success
	// it returns the released hold.
	ReleaseDispatchHold(ctx context.Context, p ReleaseDispatchHoldParams) (*DispatchHold, error)

	// DropCampaignItemDependencies releases the named held depends_on edges
	// from one not-yet-started item and RECORDS each one, in ONE transaction
	// (#4512). It is the only writer that removes a persisted depends_on edge.
	//
	// LOCK ORDER: the campaign row (SELECT … FOR NO KEY UPDATE) first; then
	// the dropping item's row; then each member TARGET row being dropped, in
	// queue order (queue_position, created_at, id: the
	// ListCampaignItemsForCampaign order), skipping the item itself. Every
	// writer that locks more than one campaign_items row takes the campaign row
	// first (FOR UPDATE or FOR NO KEY UPDATE, which conflict), so those
	// serialize on it. Every other campaign_items writer locks exactly one item
	// row; the only campaign-row lock such a writer can take while holding it
	// is the FOR KEY SHARE of a re-run campaign_id foreign-key check (a second
	// UPDATE of a row its own transaction wrote, as RestartCampaignItem does),
	// which FOR NO KEY UPDATE does not conflict with, so no lock cycle can form.
	//
	// RE-VALIDATION FROM THE LOCKED ROWS: ValidateDropTarget runs on the locked
	// item row and ClassifyDrop over the member list with every locked target
	// row substituted in, so a concurrent restart that reset a cancelled target
	// to pending before the drop locked it refuses the drop
	// (ErrUnsafeDependencyDrop) rather than releasing an edge onto a live
	// member.
	//
	// On success it rewrites depends_on without the refs (RemoveDependsOn,
	// persisted order kept), upserts one campaign_item_dropped_dependencies row
	// per ref stamped p.DroppedAt, then calls p.Record before commit.
	//
	// Errors, each with NOTHING written:
	//
	//   - nil Record or zero DroppedAt          -> ErrDropInvalid (before any read)
	//   - campaign missing                      -> ErrCampaignNotFound
	//   - campaign terminal                     -> InvalidTransitionError{Kind:"campaign"}
	//   - item missing or in another campaign   -> ErrCampaignItemNotFound
	//   - item started (not pending/blocked, or linked) -> *ItemNotDroppableError (ErrItemNotDroppable)
	//   - a non-canonical ref                   -> ErrInvalidDependencyRef
	//   - no refs, or a duplicate ref           -> ErrDropInvalid
	//   - a ref the item does not hold          -> *DependencyNotHeldError (ErrDependencyNotHeld)
	//   - a ref onto a live member              -> *UnsafeDependencyDropError (ErrUnsafeDependencyDrop)
	//   - p.Record failed                       -> ErrDropUnrecorded wrapping the callback error
	DropCampaignItemDependencies(ctx context.Context, p DropCampaignItemDependenciesParams) (*DropOutcome, error)

	// ListDroppedDependencies returns the campaign's recorded dropped edges as
	// item id -> refs, each item's refs sorted (#4512). An item with none is
	// absent. A read error is returned, NEVER reported as "no drops", so a
	// caller deciding whether to re-add an edge fails closed.
	ListDroppedDependencies(ctx context.Context, campaignID uuid.UUID) (map[uuid.UUID][]string, error)
}

// AccountGetter is the cheap tenant-account lookup (ADR-057 / #1830) that
// returns just a campaign's account_id ("" for an untenanted NULL row, the
// account UUID string otherwise) without the domain Campaign type carrying the
// column.
//
// It is REQUIRED, not optional: Repository embeds it (E44.11 / #2074),
// mirroring run.AccountGetter. The named interface survives as a readable name
// for the capability and as the anchor for the
// `var _ campaign.AccountGetter = campaign.Repository(nil)` compile-time
// assertion a future refactor must break rather than silently restore the
// skip-the-gate path.
//
// enforceCampaignAccount (GET /v0/campaigns/{id}) calls it UNCONDITIONALLY for
// the ownership check — caller's Identity.AccountID vs the campaign's account,
// untenanted ("") allowed, mismatch 403, and any lookup ERROR fails CLOSED with
// 503. BaseFake provides a stub so a fake embedding it satisfies Repository.
type AccountGetter interface {
	GetCampaignAccountID(ctx context.Context, id uuid.UUID) (string, error)
}

// TerminalCampaignObserver is called with the committed campaign after
// TransitionCampaign lands in a terminal state (completed, failed, cancelled;
// #5935). The run package's TerminalRunObserver contract applies: it runs
// POST-COMMIT and synchronously on the caller's goroutine, it is best-effort
// (it returns nothing, so it can never fail or roll back the transition), and
// it may fire again for a same-state re-application, so it must be idempotent.
// fishhawkd wires it, through captainrequest.InstallRetirementHooks, to the
// captain-request evaluator's campaign_terminal hook.
type TerminalCampaignObserver func(ctx context.Context, c *Campaign)

// TerminalCampaignObservable is an OPTIONAL capability on the concrete
// postgres repo (#5935): install (or, with nil, clear) the campaign-terminal
// observer. Only TransitionCampaign fires it; ReopenCampaignForItemRestart
// moves a campaign OUT of a terminal state and does not. A terminal write
// outside TransitionCampaign is repaired by the captain-request sweep.
//
// Kept OFF the Repository interface so in-memory fakes keep compiling.
type TerminalCampaignObservable interface {
	SetCampaignTerminalObserver(TerminalCampaignObserver)
}
