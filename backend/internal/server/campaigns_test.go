package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/gitlabclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
	workmgmtgitlab "github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt/gitlab"
)

// --- in-memory campaign repository fake ---

// fakeCampaignRepo is an in-memory campaign.Repository for handler tests.
// The Postgres adapter is exercised in backend/internal/campaign/postgres_test.go
// (and by the cross-boundary e2e below), so this fake only needs to satisfy
// the contract well enough that handler logic gets coverage. It embeds
// BaseFake so it doesn't have to stub the transition/run-linkage methods the
// REST handlers never call.
type fakeCampaignRepo struct {
	// idempotencyLookupDelay makes GetCampaignByIdempotencyKey slow on purpose;
	// see the comment on that method (#3113).
	idempotencyLookupDelay time.Duration
	campaign.BaseFake
	mu         sync.Mutex
	campaigns  map[uuid.UUID]*campaign.Campaign
	itemsByCmp map[uuid.UUID][]*campaign.Item

	// lastCreateParams records the most recent CreateCampaign params so a test
	// can assert the grooming-currency guard (E54.17 / #2817) was actually
	// THREADED onto CreateCampaignParams — a handler that dropped it would leave
	// GroomingGuard nil and the guarded INSERT would never run. lastCreateParamsSet
	// distinguishes "no create yet" from a zero-value params.
	lastCreateParams    campaign.CreateCampaignParams
	lastCreateParamsSet bool

	// error injections so the 5xx surfaces are reachable.
	createErr    error
	getErr       error
	getIdempErr  error
	listErr      error
	itemsErr     error
	transCmpErr  error
	transItemErr error
	setRunErr    error
	restartErr   error
	reopenErr    error

	// itemsErrOnCall, when non-zero, fails ListCampaignItemsForCampaign on
	// exactly that 1-based call number (others succeed), so a test can exercise
	// reconcile's re-list-after-settle swallow path without also failing the
	// read's initial list. itemsCalls counts the invocations it gates on.
	itemsErrOnCall int
	itemsCalls     int

	// transItemErrOnCall, when non-zero, fails TransitionCampaignItem on exactly
	// that 1-based call number (others succeed), so the cancel verb's MID-loop
	// partial-failure convergence can be driven — the first item cancels, the Nth
	// errors, leaving the campaign GENUINELY half-cancelled (#2355 condition 2), a
	// state a whole-loop transItemErr can never produce. transItemCalls counts.
	transItemErrOnCall int

	// lastListFilter records the most recent ListCampaigns filter so handler
	// tests can assert the account-scope wire-up (ADR-057 / #1830).
	lastListFilter campaign.ListCampaignsFilter

	// accounts maps campaign id -> workspace account for the AccountGetter
	// capability override below; a campaign absent from the map is
	// untenanted ("").
	accounts map[uuid.UUID]string

	// call counters so idempotency tests can assert a no-op re-poll performs no
	// further mutation.
	transItemCalls int
	transCmpCalls  int
	setRunCalls    int
	restartCalls   int
	reopenCalls    int
	settleOOBCalls int
	// settleClosedIssueCalls counts SettleCampaignItemForClosedIssue calls (#3563).
	settleClosedIssueCalls int
	// onSettleClosedIssue, when set, runs at the start of each
	// SettleCampaignItemForClosedIssue call (under the fake's mutex) so a test
	// can observe what was already audited before the state change (#5379).
	onSettleClosedIssue func()
	// settleClosedIssueErr, when set, fails every SettleCampaignItemForClosedIssue
	// call after the hook and the counter run, so a test can observe a state
	// write failing AFTER its audit-first append landed (#5379).
	settleClosedIssueErr error

	// afterReopen, when set, is invoked AFTER ReopenCampaignForItemRestart
	// releases the fake's mutex and commits both mutations — the seam the
	// interleaving test uses to drive a REAL reconciling GET /status into the
	// post-commit window. Note the fake's "atomicity" is a MUTEX, not a
	// transaction: this seam proves the SHAPE of the interleaving, never Postgres
	// visibility (that is proven at the repository layer, in
	// campaign/postgres_test.go).
	afterReopen func()

	// setAutonomyErr injects a SetCampaignItemAutonomy failure so the
	// best-effort refresh's fail-open branch is reachable (#2355);
	// setAutonomyCalls counts invocations so the no-op-write guarantee can be
	// asserted (an unchanged tier performs ZERO writes).
	setAutonomyErr   error
	setAutonomyCalls int

	// holds is the per-campaign dispatch-hold store (#4234) shared by the
	// expedited AppendCampaignItems, GetDispatchHold and ReleaseDispatchHold
	// (campaign_append_test.go). holdErr fails GetDispatchHold, releaseErr
	// fails ReleaseDispatchHold before any write; releaseCalls counts calls.
	holds        map[uuid.UUID]*campaign.DispatchHold
	holdErr      error
	releaseErr   error
	releaseCalls int

	// Item start claims (#5266), with the Postgres adapter's semantics against
	// the caller's clock: linked, live claim held, expired reclaim, claim_lost
	// and the idempotent claim-scoped release. claimErr fails
	// ClaimCampaignItemStart before any read; linkErr fails
	// LinkClaimedCampaignItemRun before any write. claimCalls, linkCalls and
	// claimReleaseCalls count invocations. ctxChecked makes the claim, link,
	// release, item-list and campaign-transition methods return ctx.Err() on a
	// done context, the pgx behaviour a client-disconnect test needs to see.
	claims            map[uuid.UUID]*campaign.StartClaim
	claimErr          error
	linkErr           error
	claimCalls        int
	linkCalls         int
	claimReleaseCalls int
	ctxChecked        bool
	// afterTransItem, when set, runs after a SUCCESSFUL TransitionCampaignItem
	// releases the fake's mutex (the X1 client-disconnect seam).
	afterTransItem func()

	// Recorded dependency drops (#4512), shared by DropCampaignItemDependencies,
	// ListDroppedDependencies and the under-lock filter in AppendCampaignItems
	// (campaign_drop_dependencies_test.go, campaign_append_test.go).
	// droppedDeps is item id -> sorted dropped refs. listDroppedErr fails
	// ListDroppedDependencies; listDroppedCalls counts its calls. dropErr fails
	// DropCampaignItemDependencies after its counter, before any read;
	// dropCalls counts calls. beforeDrop, when set, runs at the start of each
	// drop BEFORE the fake's lock (the under-lock race seam).
	droppedDeps      map[uuid.UUID][]string
	listDroppedErr   error
	listDroppedCalls int
	dropErr          error
	dropCalls        int
	beforeDrop       func()
}

// ClaimCampaignItemStart mirrors the Postgres adapter (#5266): under the
// fake's mutex (the item lock) it reads the caller's clock once, refuses a
// linked item naming its run, refuses a live claim naming its holder, and
// otherwise inserts a fresh claim or replaces an expired one.
func (f *fakeCampaignRepo) ClaimCampaignItemStart(ctx context.Context, p campaign.ClaimCampaignItemStartParams) (*campaign.StartClaim, error) {
	if p.Starter != campaign.StarterOperator && p.Starter != campaign.StarterCampaignDriver || p.Clock == nil {
		return nil, campaign.ErrStartClaimInvalid
	}
	if f.ctxChecked && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimCalls++
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	it := f.findItemLocked(p.ItemID)
	if it == nil {
		return nil, campaign.ErrNotFound
	}
	now := p.Clock()
	if now.IsZero() {
		return nil, campaign.ErrStartClaimInvalid
	}
	if it.RunID != nil {
		w := *it.RunID
		return nil, &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictLinked, WinnerRunID: &w}
	}
	if f.claims == nil {
		f.claims = map[uuid.UUID]*campaign.StartClaim{}
	}
	if held := f.claims[it.ID]; held != nil && held.ExpiresAt.After(now) {
		cp := *held
		return nil, &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictClaimed, HeldClaim: &cp}
	}
	cl := &campaign.StartClaim{ItemID: it.ID, ClaimID: uuid.New(), Starter: p.Starter, ClaimedAt: now, ExpiresAt: now.Add(campaign.ItemStartClaimTTL)}
	f.claims[it.ID] = cl
	cp := *cl
	return &cp, nil
}

// LinkClaimedCampaignItemRun mirrors the Postgres adapter (#5266): an
// idempotent re-link of the same run, a linked-to-other refusal, a
// claim_lost refusal when the caller's claim is gone, else it consumes the
// claim and links.
func (f *fakeCampaignRepo) LinkClaimedCampaignItemRun(ctx context.Context, p campaign.LinkClaimedCampaignItemRunParams) (*campaign.Item, error) {
	if p.ClaimID == uuid.Nil || p.RunID == uuid.Nil {
		return nil, campaign.ErrStartClaimInvalid
	}
	if f.ctxChecked && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.linkCalls++
	if f.linkErr != nil {
		return nil, f.linkErr
	}
	it := f.findItemLocked(p.ItemID)
	if it == nil {
		return nil, campaign.ErrNotFound
	}
	held := f.claims[it.ID]
	if it.RunID != nil {
		if *it.RunID == p.RunID {
			if held != nil && held.ClaimID == p.ClaimID {
				delete(f.claims, it.ID)
			}
			return it, nil
		}
		w := *it.RunID
		return nil, &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictLinked, WinnerRunID: &w}
	}
	if held == nil || held.ClaimID != p.ClaimID {
		conflict := &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictClaimLost}
		if held != nil {
			cp := *held
			conflict.HeldClaim = &cp
		}
		return nil, conflict
	}
	delete(f.claims, it.ID)
	rid := p.RunID
	it.RunID = &rid
	it.UpdatedAt = time.Now().UTC()
	return it, nil
}

// ReleaseCampaignItemStart deletes the caller's claim only (item AND claim
// id); idempotent.
func (f *fakeCampaignRepo) ReleaseCampaignItemStart(ctx context.Context, itemID, claimID uuid.UUID) error {
	if f.ctxChecked && ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimReleaseCalls++
	if held := f.claims[itemID]; held != nil && held.ClaimID == claimID {
		delete(f.claims, itemID)
	}
	return nil
}

// claimCount returns how many item start claims the fake currently holds.
func (f *fakeCampaignRepo) claimCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.claims)
}

// findItemLocked returns the item with that id; the caller holds f.mu.
func (f *fakeCampaignRepo) findItemLocked(id uuid.UUID) *campaign.Item {
	for _, items := range f.itemsByCmp {
		for _, it := range items {
			if it.ID == id {
				return it
			}
		}
	}
	return nil
}

func newFakeCampaignRepo() *fakeCampaignRepo {
	return &fakeCampaignRepo{
		campaigns:  map[uuid.UUID]*campaign.Campaign{},
		itemsByCmp: map[uuid.UUID][]*campaign.Item{},
		accounts:   map[uuid.UUID]string{},
		holds:      map[uuid.UUID]*campaign.DispatchHold{},
	}
}

func (f *fakeCampaignRepo) CreateCampaign(_ context.Context, p campaign.CreateCampaignParams) (*campaign.Campaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Record BEFORE the error injection so a superseded-mapping test can still
	// assert the guard was threaded even when createErr forces a refusal.
	f.lastCreateParams = p
	f.lastCreateParamsSet = true
	if f.createErr != nil {
		return nil, f.createErr
	}
	now := time.Now().UTC()
	c := &campaign.Campaign{
		ID:             uuid.New(),
		Repo:           p.Repo,
		EpicRef:        p.EpicRef,
		State:          campaign.StatePending,
		PausePolicy:    p.PausePolicy,
		OperatorAgent:  p.OperatorAgent,
		IdempotencyKey: p.IdempotencyKey,
		// The campaign-level checkout binding (E48.87 / #2527) is carried
		// verbatim, mirroring the Postgres adapter — so a handler that fails to
		// thread it onto the assembly is caught here rather than masked by a fake
		// that drops the field.
		WorkingDir: p.WorkingDir,
		// The durable grooming provenance (E54.6 / #2238) is carried verbatim for
		// the same reason WorkingDir is: a fake that dropped the field would let a
		// handler that never threaded it onto the assembly pass, which is exactly
		// the unprovenanced-campaign hole binding condition K3 forbids.
		GroomingSource: p.GroomingSource,
		// The campaign-level runner kind (#4485) is carried verbatim for the
		// same reason: a fake that dropped it would mask a handler that never
		// threaded it onto the assembly.
		RunnerKind: p.RunnerKind,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	f.campaigns[c.ID] = c
	return c, nil
}

// GetCampaignByIdempotencyKey scans for a campaign matching (repo, key),
// mirroring the Postgres adapter's ErrNotFound-on-miss contract. getIdempErr
// injects a non-NotFound error so the handler's 500 lookup-failed branch is
// reachable.
func (f *fakeCampaignRepo) GetCampaignByIdempotencyKey(_ context.Context, repo, key string) (*campaign.Campaign, error) {
	// idempotencyLookupDelay is the PRE-RESOLUTION latency seam
	// TestCreateCampaign_NoEpic_BudgetAnchoredAtRequestStart needs (E54.59 /
	// #3113): this lookup runs between handler entry and the issue-set resolver
	// call, so delaying it SEPARATES the two candidate anchors far enough for a
	// threshold to discriminate between them. Zero (every other test) is a
	// no-op.
	if f.idempotencyLookupDelay > 0 {
		time.Sleep(f.idempotencyLookupDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getIdempErr != nil {
		return nil, f.getIdempErr
	}
	for _, c := range f.campaigns {
		if c.Repo == repo && c.IdempotencyKey != nil && *c.IdempotencyKey == key {
			return c, nil
		}
	}
	return nil, campaign.ErrNotFound
}

// TransitionCampaign moves a campaign to the target state, mirroring the
// Postgres adapter's idempotent same-state + InvalidTransitionError contract.
func (f *fakeCampaignRepo) TransitionCampaign(ctx context.Context, id uuid.UUID, to campaign.State) (*campaign.Campaign, error) {
	if f.ctxChecked && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transCmpCalls++
	if f.transCmpErr != nil {
		return nil, f.transCmpErr
	}
	c, ok := f.campaigns[id]
	if !ok {
		return nil, campaign.ErrNotFound
	}
	if !campaign.ValidCampaignTransition(c.State, to) {
		return nil, campaign.InvalidTransitionError{Kind: "campaign", From: string(c.State), To: string(to)}
	}
	c.State = to
	c.UpdatedAt = time.Now().UTC()
	return c, nil
}

// TransitionCampaignItem moves an item (found by id across all campaigns) to
// the target state with the same idempotent/InvalidTransition contract.
func (f *fakeCampaignRepo) TransitionCampaignItem(_ context.Context, id uuid.UUID, to campaign.ItemState) (out *campaign.Item, outErr error) {
	// Registered BEFORE the unlock defer, so it runs AFTER the mutex is
	// released (deferred calls run last-in, first-out).
	if hook := f.afterTransItem; hook != nil {
		defer func() {
			if outErr == nil {
				hook()
			}
		}()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transItemCalls++
	if f.transItemErr != nil {
		return nil, f.transItemErr
	}
	if f.transItemErrOnCall != 0 && f.transItemCalls == f.transItemErrOnCall {
		return nil, errInjected
	}
	for _, items := range f.itemsByCmp {
		for _, it := range items {
			if it.ID != id {
				continue
			}
			if !campaign.ValidCampaignItemTransition(it.State, to) {
				return nil, campaign.InvalidTransitionError{Kind: "campaign_item", From: string(it.State), To: string(to)}
			}
			it.State = to
			it.UpdatedAt = time.Now().UTC()
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

// SetCampaignItemRun links (or, with nil, unlinks) an item to its run, mirroring
// the Postgres adapter's run-linkage write so the start handler's link step is
// exercised.
func (f *fakeCampaignRepo) SetCampaignItemRun(_ context.Context, itemID uuid.UUID, runID *uuid.UUID) (*campaign.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setRunCalls++
	if f.setRunErr != nil {
		return nil, f.setRunErr
	}
	for _, items := range f.itemsByCmp {
		for _, it := range items {
			if it.ID != itemID {
				continue
			}
			it.RunID = runID
			it.UpdatedAt = time.Now().UTC()
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

// RestartCampaignItem resets a restartable-terminal item (cancelled or failed)
// back to pending and clears its run link, mirroring the Postgres adapter's
// InvalidTransitionError/ErrNotFound contract so the start handler's restart
// path is exercised. restartErr injects a non-terminal error so the 500 branch
// is reachable; restartCalls counts invocations for the audit/mutation asserts.
func (f *fakeCampaignRepo) RestartCampaignItem(_ context.Context, id uuid.UUID) (*campaign.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restartCalls++
	if f.restartErr != nil {
		return nil, f.restartErr
	}
	for _, items := range f.itemsByCmp {
		for _, it := range items {
			if it.ID != id {
				continue
			}
			// Mirrors the Postgres from-guard: cancelled, failed, or (#5379)
			// replanning.
			if it.State != campaign.ItemStateCancelled && it.State != campaign.ItemStateFailed &&
				it.State != campaign.ItemStateReplanning {
				return nil, campaign.InvalidTransitionError{Kind: "campaign_item", From: string(it.State), To: string(campaign.ItemStatePending)}
			}
			it.State = campaign.ItemStatePending
			it.RunID = nil
			it.UpdatedAt = time.Now().UTC()
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

// ReopenCampaignForItemRestart mirrors the Postgres primitive's guard contract
// (#2681): campaign must be FAILED, item must exist, belong to that campaign,
// and be in {cancelled, failed}; on any guard failure NOTHING is mutated. Both
// mutations are applied under the fake's single mutex — an in-memory stand-in
// for the real single transaction, sufficient for handler-flow coverage but NOT
// evidence of Postgres transactional visibility (see afterReopen's note).
// reopenErr injects a failure so the handler's error arms are reachable;
// reopenCalls counts invocations for the ordering/no-op assertions.
func (f *fakeCampaignRepo) ReopenCampaignForItemRestart(_ context.Context, campaignID, itemID uuid.UUID) (*campaign.Campaign, *campaign.Item, error) {
	cmp, item, err := func() (*campaign.Campaign, *campaign.Item, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reopenCalls++
		if f.reopenErr != nil {
			return nil, nil, f.reopenErr
		}
		c, ok := f.campaigns[campaignID]
		if !ok {
			return nil, nil, campaign.ErrCampaignNotFound
		}
		if c.State != campaign.StateFailed {
			return nil, nil, campaign.InvalidTransitionError{Kind: "campaign", From: string(c.State), To: string(campaign.StateRunning)}
		}
		for _, items := range f.itemsByCmp {
			for _, it := range items {
				if it.ID != itemID {
					continue
				}
				if it.CampaignID != campaignID {
					return nil, nil, campaign.ErrCampaignItemNotFound
				}
				if it.State != campaign.ItemStateCancelled && it.State != campaign.ItemStateFailed {
					return nil, nil, campaign.InvalidTransitionError{Kind: "campaign_item", From: string(it.State), To: string(campaign.ItemStatePending)}
				}
				now := time.Now().UTC()
				it.State = campaign.ItemStatePending
				it.RunID = nil
				it.UpdatedAt = now
				c.State = campaign.StateRunning
				c.UpdatedAt = now
				return c, it, nil
			}
		}
		return nil, nil, campaign.ErrCampaignItemNotFound
	}()
	if err == nil && f.afterReopen != nil {
		// Fired with the mutex RELEASED so the hook can re-enter the repo — the
		// post-commit window a concurrent reconciling read would land in.
		f.afterReopen()
	}
	return cmp, item, err
}

// SettleCampaignItemOutOfBand settles a terminal-non-succeeded item (cancelled
// or failed) to succeeded while RETAINING its run link, mirroring the Postgres
// adapter's guard-bypassing contract (#2029) so reconcile-on-read's class-B
// (out-of-band terminal) settle path is exercised. Any other from-state is
// rejected InvalidTransitionError; settleOOBCalls counts invocations for the
// mutation asserts.
func (f *fakeCampaignRepo) SettleCampaignItemOutOfBand(_ context.Context, id uuid.UUID) (*campaign.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settleOOBCalls++
	for _, items := range f.itemsByCmp {
		for _, it := range items {
			if it.ID != id {
				continue
			}
			if it.State != campaign.ItemStateCancelled && it.State != campaign.ItemStateFailed {
				return nil, campaign.InvalidTransitionError{Kind: "campaign_item", From: string(it.State), To: string(campaign.ItemStateSucceeded)}
			}
			it.State = campaign.ItemStateSucceeded
			// Marker stamped atomically with the state (#3563), mirroring the
			// Postgres adapter's single-statement settle.
			it.ResolvedBy = campaign.ResolvedByIssueClosed
			// Run link RETAINED (unlike RestartCampaignItem, which clears it).
			it.UpdatedAt = time.Now().UTC()
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

// SettleCampaignItemForClosedIssue settles a not-yet-run item (pending or
// blocked) onto the issue-closure classifier's target while stamping
// resolved_by=issue_closed in the SAME operation, mirroring the Postgres
// adapter's single-statement contract (#3563) so reconcile-on-read's class-A
// settle path is exercised with its real guards. Any other from-state, or a `to`
// outside {succeeded, cancelled}, is rejected InvalidTransitionError;
// settleClosedIssueCalls counts invocations for the mutation asserts.
func (f *fakeCampaignRepo) SettleCampaignItemForClosedIssue(_ context.Context, id uuid.UUID, to campaign.ItemState) (*campaign.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settleClosedIssueCalls++
	if f.onSettleClosedIssue != nil {
		f.onSettleClosedIssue()
	}
	if f.settleClosedIssueErr != nil {
		return nil, f.settleClosedIssueErr
	}
	for _, items := range f.itemsByCmp {
		for _, it := range items {
			if it.ID != id {
				continue
			}
			// Mirrors the Postgres from-guard: pending, blocked, or (#5379)
			// replanning; the run link is never touched (provenance retained).
			if it.State != campaign.ItemStatePending && it.State != campaign.ItemStateBlocked &&
				it.State != campaign.ItemStateReplanning {
				return nil, campaign.InvalidTransitionError{Kind: "campaign_item", From: string(it.State), To: string(to)}
			}
			if to != campaign.ItemStateSucceeded && to != campaign.ItemStateCancelled {
				return nil, campaign.InvalidTransitionError{Kind: "campaign_item", From: string(it.State), To: string(to)}
			}
			it.State = to
			it.ResolvedBy = campaign.ResolvedByIssueClosed
			it.UpdatedAt = time.Now().UTC()
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

// SetCampaignItemAutonomy overwrites an item's autonomy tier (found by id across
// all campaigns), mirroring the Postgres adapter's normalize-then-write contract
// (#2355) so the reconcile-on-read + start-verb autonomy refresh is exercised.
// It normalizes "" and an out-of-set tier to medium exactly as
// workmgmt.NormalizeAutonomyTier does (#5316), counts invocations for the
// no-op-write assertion, and honors setAutonomyErr so the fail-open branch is
// reachable.
func (f *fakeCampaignRepo) SetCampaignItemAutonomy(_ context.Context, itemID uuid.UUID, autonomy string) (*campaign.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setAutonomyCalls++
	if f.setAutonomyErr != nil {
		return nil, f.setAutonomyErr
	}
	autonomy = workmgmt.NormalizeAutonomyTier(autonomy)
	for _, items := range f.itemsByCmp {
		for _, it := range items {
			if it.ID != itemID {
				continue
			}
			it.Autonomy = autonomy
			it.UpdatedAt = time.Now().UTC()
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

func (f *fakeCampaignRepo) CreateCampaignItem(_ context.Context, p campaign.CreateCampaignItemParams) (*campaign.Item, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now().UTC()
	it := &campaign.Item{
		ID:         uuid.New(),
		CampaignID: p.CampaignID,
		IssueRef:   p.IssueRef,
		DependsOn:  p.DependsOn,
		Autonomy:   p.Autonomy,
		State:      campaign.ItemStatePending,
		// Queue position (migration 0074) carried verbatim, so a handler that
		// failed to permute into ratified rank order is caught here.
		Position:  p.Position,
		CreatedAt: now,
		UpdatedAt: now,
	}
	f.itemsByCmp[p.CampaignID] = append(f.itemsByCmp[p.CampaignID], it)
	return it, nil
}

// GetCampaignAccountID overrides BaseFake's ErrNotFound no-op so handler
// tests can exercise the GET /v0/campaigns/{id} ownership check
// (ADR-057 / #1830): a campaign seeded into the accounts map is tenanted;
// everything else is untenanted ("").
func (f *fakeCampaignRepo) GetCampaignAccountID(_ context.Context, id uuid.UUID) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.campaigns[id]; !ok {
		return "", campaign.ErrNotFound
	}
	return f.accounts[id], nil
}

func (f *fakeCampaignRepo) GetCampaign(_ context.Context, id uuid.UUID) (*campaign.Campaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	c, ok := f.campaigns[id]
	if !ok {
		return nil, campaign.ErrNotFound
	}
	return c, nil
}

func (f *fakeCampaignRepo) ListCampaigns(_ context.Context, fil campaign.ListCampaignsFilter) ([]*campaign.Campaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastListFilter = fil
	if f.listErr != nil {
		return nil, f.listErr
	}
	var matched []*campaign.Campaign
	for _, c := range f.campaigns {
		if fil.Repo != "" && c.Repo != fil.Repo {
			continue
		}
		if fil.State != "" && string(c.State) != fil.State {
			continue
		}
		matched = append(matched, c)
	}
	// Deterministic order: created_at DESC, id DESC (matches the SQL contract).
	for i := 0; i < len(matched); i++ {
		for j := i + 1; j < len(matched); j++ {
			if matched[j].CreatedAt.After(matched[i].CreatedAt) ||
				(matched[j].CreatedAt.Equal(matched[i].CreatedAt) && matched[j].ID.String() > matched[i].ID.String()) {
				matched[i], matched[j] = matched[j], matched[i]
			}
		}
	}
	if fil.Offset >= len(matched) {
		return nil, nil
	}
	end := fil.Offset + fil.Limit
	if end > len(matched) {
		end = len(matched)
	}
	return matched[fil.Offset:end], nil
}

func (f *fakeCampaignRepo) ListCampaignItemsForCampaign(ctx context.Context, id uuid.UUID) ([]*campaign.Item, error) {
	if f.ctxChecked && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.itemsCalls++
	if f.itemsErr != nil {
		return nil, f.itemsErr
	}
	if f.itemsErrOnCall != 0 && f.itemsCalls == f.itemsErrOnCall {
		return nil, errInjected
	}
	out := make([]*campaign.Item, len(f.itemsByCmp[id]))
	copy(out, f.itemsByCmp[id])
	// MIRROR THE REAL LISTING ORDER (queue_position ASC, then insertion), so a
	// server test asserting a campaign's queue order is asserting the same thing
	// Postgres does. A fake that returned bare insertion order would mask a lost
	// queue position — the failure binding condition K1 exists to catch.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Position < out[j].Position })
	return out, nil
}

// seedCampaignWithItems stores a campaign and its items directly, bypassing
// the assemble path, for the read-handler tests.
// seededCampaignWorkingDir is the absolute checkout seedCampaignWithItems binds
// on every campaign it creates (E48.87 / #2527). Absolute so it passes the
// inherit rung's re-validation; never touched on disk.
const seededCampaignWorkingDir = "/fishhawk/test-checkout"

func (f *fakeCampaignRepo) seedCampaignWithItems(repo, epicRef string, items []*campaign.Item) *campaign.Campaign {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now().UTC()
	c := &campaign.Campaign{
		ID:      uuid.New(),
		Repo:    repo,
		EpicRef: epicRef,
		State:   campaign.StateRunning,
		// Seeded campaigns carry a working_dir binding by default (E48.87 /
		// #2527), because that is what a post-#2527 campaign looks like: an item
		// run started with runner_kind local and NO per-item working_dir inherits
		// this, which is the whole point of the feature. Before #2527 those
		// starts left the minted run unbound; now an unbound LOCAL start is
		// refused working_dir_required, so a test that wants an unbound campaign
		// clears this explicitly (TestStartCampaignItemRun_LocalUnboundCampaign_Refused,
		// TestStartCampaignItemRun_UnboundCampaign_NonLocal_Allowed).
		WorkingDir: seededCampaignWorkingDir,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	f.campaigns[c.ID] = c
	for _, it := range items {
		it.CampaignID = c.ID
		if it.ID == uuid.Nil {
			it.ID = uuid.New()
		}
	}
	f.itemsByCmp[c.ID] = items
	return c
}

// --- fake epic-children provider ---

// fakeEpicProvider is a workmgmt.Provider that ALSO implements
// EpicChildrenQuerier, so the create handler's provider resolution + epic
// query seam is exercised. It records the request it received and returns a
// canned result (or a configured error).
type fakeEpicProvider struct {
	name     string
	result   *workmgmt.EpicChildrenResult
	queryErr error
	called   bool
	captured workmgmt.EpicChildrenRequest
}

func (f *fakeEpicProvider) Name() string { return f.name }

func (f *fakeEpicProvider) File(_ context.Context, _ workmgmt.ProviderRequest) (*workmgmt.CreatedItem, error) {
	return &workmgmt.CreatedItem{Provider: f.name}, nil
}

func (f *fakeEpicProvider) EpicChildren(_ context.Context, req workmgmt.EpicChildrenRequest) (*workmgmt.EpicChildrenResult, error) {
	f.called = true
	f.captured = req
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return f.result, nil
}

// registerEpicProvider registers p under the default conventions' provider id
// so the handler's workmgmt.Get resolves it. The registry is process-global
// with no deregister, so each test re-registers a fresh fake.
func registerEpicProvider(t *testing.T, p *fakeEpicProvider) {
	t.Helper()
	if p.name == "" {
		p.name = workmgmt.Default().Provider
	}
	workmgmt.Register(p)
}

// smallDAG is the canonical two-item DAG used across the create tests:
// issue 100 has no deps (wave 0, eligible), issue 101 depends on 100
// (wave 1, blocked until 100 succeeds).
func smallDAG() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 100, Title: "first"}, {Number: 101, Title: "second"}},
		Edges:    []workmgmt.DependsEdge{{From: 101, To: 100}},
	}
}

// recordingInstallGitHubClient builds a *githubclient.Client whose
// installation endpoint records the (owner, name) it was queried with, so a
// test can assert the create handler called GetRepoInstallation with the
// request's RepoRef.
type installRecorder struct {
	mu    sync.Mutex
	owner string
	name  string
	hits  int
}

func recordingInstallGitHubClient(t *testing.T, installID int64, rec *installRecorder) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{name}/installation", func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.owner = r.PathValue("owner")
		rec.name = r.PathValue("name")
		rec.hits++
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%d}`, installID)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  &fakeTokenProvider{tok: "ghs_t"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "ghs_jwt", nil },
	}
}

// postCampaign POSTs a create body to handleCreateCampaign with an operator
// identity (scope bypass) and returns the recorder.
func postCampaign(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.handleCreateCampaign(w, withAuth(req))
	// Join the detached campaign_started board sweep (#5266) so no sweep
	// goroutine outlives the call and races a later test's seam swap.
	s.waitCampaignBoardSweeps()
	return w
}

// postCampaignWithKey POSTs a create body carrying an Idempotency-Key header
// (E25.13), otherwise identical to postCampaign.
func postCampaignWithKey(t *testing.T, s *Server, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	s.handleCreateCampaign(w, withAuth(req))
	// Join the detached campaign_started board sweep (#5266) so no sweep
	// goroutine outlives the call and races a later test's seam swap.
	s.waitCampaignBoardSweeps()
	return w
}

func decodeCampaignError(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, w.Body.String())
	}
	return env.Error.Code
}

// decodeCampaignErrorDetails returns the error code AND the details map so a
// test can assert the campaign_dangling_dependency category keys the MCP tool
// branches on (#2120).
func decodeCampaignErrorDetails(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, w.Body.String())
	}
	return env.Error.Code, env.Error.Details
}

// decodeCampaignErrorMessage returns the error message string so a test can
// assert the operator-facing remedy prose (#3648).
func decodeCampaignErrorMessage(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, w.Body.String())
	}
	return env.Error.Message
}

// --- create handler tests ---

// TestCreateCampaign_CrossBoundary_E2E drives the full surface end-to-end
// against a real Postgres CampaignRepo: request payload -> GitHub install
// resolution -> workmgmt provider EpicChildren -> campaign.Assemble ->
// Postgres persistence -> GET /status render. A per-layer unit would miss a
// broken seam (#618); this asserts the rollup partition AND next_action
// cross the wire intact.
func TestCreateCampaign_CrossBoundary_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)

	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)

	gh := recordingInstallGitHubClient(t, 7788, &installRecorder{})
	s := New(Config{CampaignRepo: repo, GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	if created.ID == uuid.Nil {
		t.Fatal("created campaign id is zero")
	}
	if created.Repo != "kuhlman-labs/fishhawk" || created.EpicRef != "issue:99" {
		t.Errorf("created = %+v, want repo/epic_ref echoed", created)
	}
	if created.State != string(campaign.StatePending) {
		t.Errorf("state = %q, want pending", created.State)
	}

	// GET /status and assert the partition + next_action crossed the wire.
	statusReq := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+created.ID.String()+"/status", nil)
	statusReq.SetPathValue("campaign_id", created.ID.String())
	sw := httptest.NewRecorder()
	s.handleGetCampaignStatus(sw, withAuth(statusReq))
	if sw.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200 (body=%s)", sw.Code, sw.Body.String())
	}
	var status struct {
		Campaign   campaignResponse          `json:"campaign"`
		Items      []campaignItemResponse    `json:"items"`
		Rollup     campaignRollupPayload     `json:"rollup"`
		NextAction campaignNextActionPayload `json:"next_action"`
	}
	if err := json.Unmarshal(sw.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v (body=%s)", err, sw.Body.String())
	}
	if len(status.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(status.Items))
	}
	// issue 100 has no deps -> eligible; issue 101 depends on 100 -> blocked.
	if len(status.Rollup.Eligible) != 1 || status.Rollup.Eligible[0] != "issue:100" {
		t.Errorf("rollup.Eligible = %v, want [issue:100]", status.Rollup.Eligible)
	}
	if len(status.Rollup.Blocked) != 1 || status.Rollup.Blocked[0] != "issue:101" {
		t.Errorf("rollup.Blocked = %v, want [issue:101]", status.Rollup.Blocked)
	}
	if status.NextAction.Action != "start_run" || status.NextAction.IssueRef != "issue:100" {
		t.Errorf("next_action = %+v, want start_run issue:100", status.NextAction)
	}
	// The blocked item carries its depends_on edge across the wire.
	var blocked *campaignItemResponse
	for i := range status.Items {
		if status.Items[i].IssueRef == "issue:101" {
			blocked = &status.Items[i]
		}
	}
	if blocked == nil || len(blocked.DependsOn) != 1 || blocked.DependsOn[0] != "issue:100" {
		t.Errorf("issue:101 depends_on = %+v, want [issue:100]", blocked)
	}
}

// threeChildDAG is a three-item fixture for the subset tests: 100 has no deps
// (wave 0), 101 and 102 each depend on 100 (wave 1).
func threeChildDAG() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{
			{Number: 100, Title: "first"},
			{Number: 101, Title: "second"},
			{Number: 102, Title: "third"},
		},
		Edges: []workmgmt.DependsEdge{
			{From: 101, To: 100},
			{From: 102, To: 100},
		},
	}
}

// TestCreateCampaign_ItemsSubset_CrossBoundary_E2E drives the subset filter
// (#2003) end-to-end: a POST naming a subset of the epic's children assembles
// the DAG over ONLY those items (request payload -> FilterToSubset -> Assemble
// -> Postgres -> GET /status render).
func TestCreateCampaign_ItemsSubset_CrossBoundary_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)

	fp := &fakeEpicProvider{result: threeChildDAG()}
	registerEpicProvider(t, fp)

	gh := recordingInstallGitHubClient(t, 7788, &installRecorder{})
	s := New(Config{CampaignRepo: repo, GitHub: gh})

	// Scope to {100, 101}, dropping 102 and its edge.
	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:100","issue:101"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}

	statusReq := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+created.ID.String()+"/status", nil)
	statusReq.SetPathValue("campaign_id", created.ID.String())
	sw := httptest.NewRecorder()
	s.handleGetCampaignStatus(sw, withAuth(statusReq))
	if sw.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200 (body=%s)", sw.Code, sw.Body.String())
	}
	var status struct {
		Items []campaignItemResponse `json:"items"`
	}
	if err := json.Unmarshal(sw.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v (body=%s)", err, sw.Body.String())
	}
	if len(status.Items) != 2 {
		t.Fatalf("items = %d, want 2 (subset {100,101})", len(status.Items))
	}
	refs := map[string]bool{}
	for _, it := range status.Items {
		refs[it.IssueRef] = true
	}
	if !refs["issue:100"] || !refs["issue:101"] || refs["issue:102"] {
		t.Errorf("item refs = %v, want exactly {issue:100, issue:101}", refs)
	}
}

// TestCreateCampaign_ItemNotChild_422 is the fail-closed branch: a requested
// item that is not a child of the epic returns 422 campaign_item_not_child.
func TestCreateCampaign_ItemNotChild_422(t *testing.T) {
	fp := &fakeEpicProvider{result: threeChildDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:100","issue:999"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_item_not_child" {
		t.Errorf("error code = %q, want campaign_item_not_child", code)
	}
}

// TestCreateCampaign_EpicPath_MalformedItemRef_422 is the epic-path half of the
// #2176 split, driven CROSS-BOUNDARY: request JSON -> handleCreateCampaign ->
// the REAL campaign.FilterToSubset (no fake sits on that seam) -> writeError ->
// the decoded HTTP body. A ref that does not PARSE now answers 422
// campaign_item_ref_invalid instead of claiming it "is not a child of the epic";
// the STATUS is unchanged, only the code gains precision.
//
// The assertion is on the SHIPPED body (status + code + details.items + the
// message), so a comment-only or no-op touch of campaigns.go leaves it RED. Per
// operator condition 3 it also pins that the message NAMES the offending ref and
// carries no third-party text: the cause is our own parse error.
//
// COUNTERFACTUAL (operator condition 4, plan step 8-i) — OBSERVED, not reasoned:
// deleting the epic-branch `errors.Is(err, workmgmt.ErrInvalidItemRef)` arm in
// campaigns.go and running this test produced:
//
//	--- FAIL: TestCreateCampaign_EpicPath_MalformedItemRef_422
//	    campaigns_test.go:865: status = 500, want 422 (body={"error":{"code":"internal_error","message":"filter campaign items to subset failed",...}})
//
// (500, not 422 campaign_item_not_child — parseItemRef no longer wraps
// ErrItemNotChild, so the deleted arm falls through to the invariant 500 arm.)
// Restored byte-identically; green again.
func TestCreateCampaign_EpicPath_MalformedItemRef_422(t *testing.T) {
	fp := &fakeEpicProvider{result: threeChildDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["not-a-ref"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, w.Body.String())
	}
	if env.Error.Code != "campaign_item_ref_invalid" {
		t.Fatalf("error code = %q, want campaign_item_ref_invalid (body=%s)", env.Error.Code, w.Body.String())
	}
	assertShippedItemsEcho(t, env.Error.Details, "not-a-ref")
	assertOwnParseMessage(t, env.Error.Message, "not-a-ref")
	if epicRef, _ := env.Error.Details["epic_ref"].(string); epicRef != "issue:99" {
		t.Errorf("details.epic_ref = %q, want issue:99", epicRef)
	}
}

// TestCreateCampaign_EpicPath_HashRefForm_Succeeds is the epic-path
// cross-boundary acceptance test for #3314: the MCP remedy string
// ("pass a bare number (101), #101, or issue:101") now round-trips through
// the REAL campaign.FilterToSubset the handler calls — the exact operator
// retry the misleading pre-fix remedy sent into a second refusal now
// succeeds. Posts items in BOTH the "#101" and "issue:100" forms.
func TestCreateCampaign_EpicPath_HashRefForm_Succeeds(t *testing.T) {
	fp := &fakeEpicProvider{result: threeChildDAG()}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["#101","issue:100"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	refs := map[string]bool{}
	for _, it := range items {
		refs[it.IssueRef] = true
	}
	if len(items) != 2 || !refs["issue:100"] || !refs["issue:101"] {
		t.Fatalf("persisted items = %+v, want exactly {issue:100, issue:101}", items)
	}
}

// TestCreateCampaign_EpicPath_NonPositiveItemRef_422 is the handler-level
// sibling of the workmgmt.ParseIssueRef n<=0 tightening (#3314): "0" now
// answers 422 campaign_item_ref_invalid (a parse-classified failure) rather
// than the looser campaign_item_not_child it drew before the shared parser
// rejected non-positive numbers.
func TestCreateCampaign_EpicPath_NonPositiveItemRef_422(t *testing.T) {
	fp := &fakeEpicProvider{result: threeChildDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["0"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_item_ref_invalid" {
		t.Errorf("error code = %q, want campaign_item_ref_invalid", code)
	}
}

// TestCreateCampaign_EpicPath_DoubleIssuePrefix_422 is the handler-level half
// of the operator-constraint-(1) single-normalization pin (#3314): the SAME
// ref the github package's TestProvider_DoubleIssuePrefix_RejectedOnEveryPath
// exercises at the provider layer is refused end to end at the HTTP boundary.
func TestCreateCampaign_EpicPath_DoubleIssuePrefix_422(t *testing.T) {
	fp := &fakeEpicProvider{result: threeChildDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:issue:101"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_item_ref_invalid" {
		t.Errorf("error code = %q, want campaign_item_ref_invalid", code)
	}
}

// assertShippedItemsEcho asserts the SHIPPED details map echoes the request's
// items, so the operator can see which set drew the refusal. It reads the
// decoded body, not the map the handler built, so a future redaction change
// covering 4xx would redden every caller.
func assertShippedItemsEcho(t *testing.T, details map[string]any, want string) {
	t.Helper()
	items, ok := details["items"].([]any)
	if !ok {
		t.Fatalf("details.items missing or not a list in the SHIPPED body: %+v", details)
	}
	for _, it := range items {
		if s, _ := it.(string); s == want {
			return
		}
	}
	t.Fatalf("details.items = %v, want it to contain %q", items, want)
}

// assertOwnParseMessage is operator condition 3: err.Error() is only acceptable
// in the 422 message because the cause is OUR OWN parse error naming the
// caller's ref. It pins both halves — the offending ref IS named, and no
// third-party (forge/API response) text rides along.
func assertOwnParseMessage(t *testing.T, msg, ref string) {
	t.Helper()
	if !strings.Contains(msg, ref) {
		t.Errorf("message %q does not name the offending ref %q", msg, ref)
	}
	if !strings.Contains(msg, "is not a valid issue ref") && !strings.Contains(msg, "not a numeric issue reference") {
		t.Errorf("message %q is not our own parse error text", msg)
	}
	// A third-party cause would arrive as a forge/HTTP response fragment. None
	// of these may appear: the message is ours end to end.
	for _, forbidden := range []string{"github rejected", "api.github.com", "status code", "HTTP "} {
		if strings.Contains(msg, forbidden) {
			t.Errorf("message %q carries third-party text %q", msg, forbidden)
		}
	}
}

// TestCreateCampaign_SubsetIncludedDependsOnExcludedIncomplete_422 is the
// re-classified DroppedEdges path: including 101 (depends on 100) while
// excluding the INCOMPLETE 100 makes 101's dependency dangling, surfaced as 422
// campaign_dangling_dependency with the dangling_excluded_incomplete details key
// the MCP tool branches on (#2120).
func TestCreateCampaign_SubsetIncludedDependsOnExcludedIncomplete_422(t *testing.T) {
	fp := &fakeEpicProvider{result: threeChildDAG()} // 100 not complete
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:101"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_dangling_dependency" {
		t.Errorf("error code = %q, want campaign_dangling_dependency", code)
	}
	// The categorized details name the excluded-incomplete edge so the MCP tool
	// renders the include/omit remedy; the not_child key is absent here.
	if _, ok := details["dangling_excluded_incomplete"]; !ok {
		t.Errorf("details = %+v, want a dangling_excluded_incomplete key", details)
	}
	if _, ok := details["dangling_not_child"]; ok {
		t.Errorf("details = %+v, want NO dangling_not_child key (this is an excluded-incomplete cause)", details)
	}
	if refs, ok := details["dangling_excluded_incomplete"].([]any); !ok || len(refs) != 1 || refs[0] != "issue:101->issue:100" {
		t.Errorf("dangling_excluded_incomplete = %v, want [issue:101->issue:100]", details["dangling_excluded_incomplete"])
	}
}

// completeDepDAG is threeChildDAG but with the excluded dependency target #100
// marked closed-and-completed — the state the subset filter reads to treat 101's
// dependency as satisfied (#2120).
func completeDepDAG() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{
			{Number: 100, Title: "first", Complete: true}, // already merged
			{Number: 101, Title: "second"},
			{Number: 102, Title: "third"},
		},
		Edges: []workmgmt.DependsEdge{
			{From: 101, To: 100},
			{From: 102, To: 100},
		},
	}
}

// TestCreateCampaign_SubsetExcludesCompletedDepChild_201 is the #2120 done-means
// end to end (request -> FilterToSubset -> Assemble -> Persist -> GET /status):
// scoping the campaign to {101} while EXCLUDING its dependency #100 now SUCCEEDS
// 201 because #100 is closed-and-completed — the satisfied dependency is dropped
// silently instead of failing the whole subset campaign_dangling_dependency —
// and the assembled items are exactly {101}.
func TestCreateCampaign_SubsetExcludesCompletedDepChild_201(t *testing.T) {
	fp := &fakeEpicProvider{result: completeDepDAG()}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:101"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 1 || items[0].IssueRef != "issue:101" {
		t.Fatalf("persisted items = %+v, want exactly [issue:101]", items)
	}
	// The satisfied dependency is not carried onto the item — #100 is not in the
	// campaign, so 101 has no depends_on within the subset.
	if len(items[0].DependsOn) != 0 {
		t.Errorf("item issue:101 depends_on = %v, want none (dependency already complete)", items[0].DependsOn)
	}
}

// satisfiedDepDAG is a two-item DAG whose child #100 depends on an out-of-set
// target #1639 that the provider already classified as closed-and-completed and
// recorded in SatisfiedEdges (#2953). The elision is not dangling.
func satisfiedDepDAG() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 100, Title: "first"}, {Number: 101, Title: "second"}},
		Edges:    []workmgmt.DependsEdge{{From: 101, To: 100}},
		SatisfiedEdges: []workmgmt.SatisfiedEdge{
			{From: 100, To: 1639, State: "closed", StateReason: "completed"},
		},
	}
}

// TestCreateCampaign_SatisfiedDependenciesSurfaced is the cross-boundary seam
// (#2953): a resolved result carrying SatisfiedEdges yields 201 whose body's
// satisfied_dependencies block carries the OBSERVED state, AND a
// campaign_dependency_elided audit is appended — proving provider -> Assemble ->
// Assembly -> response -> audit is wired end to end, not just each layer alone.
func TestCreateCampaign_SatisfiedDependenciesSurfaced(t *testing.T) {
	fp := &fakeEpicProvider{result: satisfiedDepDAG()}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: repo, AuditRepo: aud}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	want := satisfiedDependencyPayload{From: 100, To: 1639, State: "closed", StateReason: "completed"}
	if len(created.SatisfiedDependencies) != 1 || created.SatisfiedDependencies[0] != want {
		t.Fatalf("satisfied_dependencies = %+v, want [%+v]", created.SatisfiedDependencies, want)
	}
	if n := aud.count(auditCampaignDependencyElided); n != 1 {
		t.Errorf("%s audit entries = %d, want exactly 1", auditCampaignDependencyElided, n)
	}
}

// TestCreateCampaign_NoElision_OmitsSatisfiedBlockAndAudit is the negative
// control: a result with NO SatisfiedEdges yields a 201 with no
// satisfied_dependencies key and no elided audit — the block is create-only and
// only when something was actually elided (#2953).
func TestCreateCampaign_NoElision_OmitsSatisfiedBlockAndAudit(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: repo, AuditRepo: aud})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "satisfied_dependencies") {
		t.Errorf("body carries satisfied_dependencies with nothing elided: %s", w.Body.String())
	}
	if n := aud.count(auditCampaignDependencyElided); n != 0 {
		t.Errorf("%s audit entries = %d, want 0 (nothing elided)", auditCampaignDependencyElided, n)
	}
}

// TestCreateCampaign_NewDropReasons_422DetailsKeys asserts the two new #2953
// drop reasons surface as the new campaign_dangling_dependency details keys, so
// the MCP consumer can branch its remedy on them.
func TestCreateCampaign_NewDropReasons_422DetailsKeys(t *testing.T) {
	result := &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 100, Title: "A"}, {Number: 101, Title: "B"}},
		DroppedEdges: []workmgmt.DependsEdge{
			{From: 100, To: 1641, Reason: workmgmt.DropTargetClosedIncomplete},
			{From: 101, To: 1700, Reason: workmgmt.DropTargetStateUnreadable},
		},
	}
	fp := &fakeEpicProvider{result: result}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if env.Error.Code != "campaign_dangling_dependency" {
		t.Fatalf("code = %q, want campaign_dangling_dependency", env.Error.Code)
	}
	if _, ok := env.Error.Details["dangling_closed_incomplete"]; !ok {
		t.Errorf("details missing dangling_closed_incomplete: %+v", env.Error.Details)
	}
	if _, ok := env.Error.Details["dangling_state_unreadable"]; !ok {
		t.Errorf("details missing dangling_state_unreadable: %+v", env.Error.Details)
	}
}

// TestCreateCampaign_OmittedItems_SweepsAllChildren is the backward-compat
// regression guard: omitting items assembles the campaign over EVERY child,
// unchanged from the pre-subset behavior.
func TestCreateCampaign_OmittedItems_SweepsAllChildren(t *testing.T) {
	fp := &fakeEpicProvider{result: threeChildDAG()}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 3 {
		t.Errorf("persisted items = %d, want 3 (all children swept)", len(items))
	}
}

// TestCreateCampaign_SubsetExcludesCrossEpicDepChild_201 is the #2087 done-means
// across the handler -> FilterToSubset -> Assemble -> Persist path: the provider
// result carries a real cross-epic DroppedEdges entry from child C to an
// out-of-epic issue, but a POST scoping the campaign to {A,B} (excluding C)
// now succeeds 201 — C's cross-epic dependency is dropped silently rather than
// failing the whole subset campaign_dangling_dependency — and the assembled
// items are exactly {A,B}.
func TestCreateCampaign_SubsetExcludesCrossEpicDepChild_201(t *testing.T) {
	// A=100, B=101 are clean siblings; C=102 carries a cross-epic depends_on
	// (102 -> out-of-epic #1823) the provider surfaced as a dropped edge.
	result := &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{
			{Number: 100, Title: "A"},
			{Number: 101, Title: "B"},
			{Number: 102, Title: "C"},
		},
		DroppedEdges: []workmgmt.DependsEdge{{From: 102, To: 1823}},
	}
	fp := &fakeEpicProvider{result: result}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:100","issue:101"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}

	// GET /status: the assembled items must be exactly {A,B} — C and its
	// cross-epic dropped edge are excluded from the subset.
	statusReq := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+created.ID.String()+"/status", nil)
	statusReq.SetPathValue("campaign_id", created.ID.String())
	sw := httptest.NewRecorder()
	s.handleGetCampaignStatus(sw, withAuth(statusReq))
	if sw.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200 (body=%s)", sw.Code, sw.Body.String())
	}
	var status struct {
		Items []campaignItemResponse `json:"items"`
	}
	if err := json.Unmarshal(sw.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v (body=%s)", err, sw.Body.String())
	}
	if len(status.Items) != 2 {
		t.Fatalf("items = %d, want 2 (subset {100,101})", len(status.Items))
	}
	refs := map[string]bool{}
	for _, it := range status.Items {
		refs[it.IssueRef] = true
	}
	if !refs["issue:100"] || !refs["issue:101"] || refs["issue:102"] {
		t.Errorf("item refs = %v, want exactly {issue:100, issue:101}", refs)
	}
}

// --- no-epic (items-without-epic_ref) create tests (E48.36 / #2051) ---

// fakeIssueSetProvider is a workmgmt.Provider that implements
// IssueSetDependencyResolver (the no-epic campaign source) — and NOTHING else,
// so the handler's items-without-epic_ref branch + resolver-capability assertion
// is exercised. It records the request it received and returns a canned result
// (or a configured error).
type fakeIssueSetProvider struct {
	name          string
	result        *workmgmt.EpicChildrenResult
	resolveErr    error
	resolveCalled bool
	captured      workmgmt.IssueSetRequest
	// capturedDeadline / capturedHasDeadline record the deadline the handler
	// bounded the resolution with (E54.59 / #3113), so the budget's VALUE and
	// its ANCHOR are both assertable.
	capturedDeadline    time.Time
	capturedHasDeadline bool
	// capturedCallTime is when the resolver was ENTERED, the second candidate
	// anchor the budget could have been measured from.
	capturedCallTime time.Time
	// beforeResolve, when set, runs INSIDE ResolveDependencies — after the
	// handler's supersession scan and before campaign.Persist. It is the injection
	// seam the grooming-currency window test (E54.17 / #2817) uses to commit a
	// superseding approval strictly inside the check-to-persist window.
	beforeResolve func()
}

func (f *fakeIssueSetProvider) Name() string { return f.name }

func (f *fakeIssueSetProvider) File(_ context.Context, _ workmgmt.ProviderRequest) (*workmgmt.CreatedItem, error) {
	return &workmgmt.CreatedItem{Provider: f.name}, nil
}

func (f *fakeIssueSetProvider) ResolveDependencies(ctx context.Context, req workmgmt.IssueSetRequest) (*workmgmt.EpicChildrenResult, error) {
	f.resolveCalled = true
	f.captured = req
	if f.beforeResolve != nil {
		f.beforeResolve()
	}
	// The DEADLINE is captured, not the ctx: the effective issue-set budget is
	// only observable as the deadline the handler hands the resolver, and
	// storing a context in a struct is what containedctx flags.
	f.capturedDeadline, f.capturedHasDeadline = ctx.Deadline()
	f.capturedCallTime = time.Now()
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	return f.result, nil
}

func registerIssueSetProvider(t *testing.T, p *fakeIssueSetProvider) {
	t.Helper()
	if p.name == "" {
		p.name = workmgmt.Default().Provider
	}
	workmgmt.Register(p)
}

// fakeDualProvider implements BOTH EpicChildrenQuerier and
// IssueSetDependencyResolver, so a single fixture can prove which branch the
// handler dispatches on: with epic_ref present the epic sweep must run and the
// resolver must NOT (the epic_ref-present regression pin).
type fakeDualProvider struct {
	name          string
	epicResult    *workmgmt.EpicChildrenResult
	resolveResult *workmgmt.EpicChildrenResult
	epicCalled    bool
	resolveCalled bool
	// epicHadDeadline records whether the EPIC branch's context carried a
	// deadline: the issue-set budget must NOT bound the epic sweep, which reads
	// the sibling set in one ListSubIssues call (E54.59 / #3113).
	epicHadDeadline bool
}

func (f *fakeDualProvider) Name() string { return f.name }

func (f *fakeDualProvider) File(_ context.Context, _ workmgmt.ProviderRequest) (*workmgmt.CreatedItem, error) {
	return &workmgmt.CreatedItem{Provider: f.name}, nil
}

func (f *fakeDualProvider) EpicChildren(ctx context.Context, _ workmgmt.EpicChildrenRequest) (*workmgmt.EpicChildrenResult, error) {
	f.epicCalled = true
	_, f.epicHadDeadline = ctx.Deadline()
	return f.epicResult, nil
}

func (f *fakeDualProvider) ResolveDependencies(_ context.Context, _ workmgmt.IssueSetRequest) (*workmgmt.EpicChildrenResult, error) {
	f.resolveCalled = true
	return f.resolveResult, nil
}

// noEpicDAG is the canonical no-epic fixture: 101 has no deps (wave 0), 102
// depends on 101 (wave 1) — the resolver's edges are over exactly the named set.
func noEpicDAG() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 101, Title: "first"}, {Number: 102, Title: "second"}},
		Edges:    []workmgmt.DependsEdge{{From: 102, To: 101}},
	}
}

// TestCreateCampaign_NoEpic_ServerBranch is the server-handler complement: an
// items-only POST (epic_ref absent) routes to the IssueSetDependencyResolver,
// forwards the named items, and assembles + persists over EXACTLY those issues.
func TestCreateCampaign_NoEpic_ServerBranch(t *testing.T) {
	fp := &fakeIssueSetProvider{result: noEpicDAG()}
	registerIssueSetProvider(t, fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101","issue:102"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !fp.resolveCalled {
		t.Fatal("ResolveDependencies was not called on the no-epic branch")
	}
	// The named items are forwarded verbatim to the resolver.
	if got := fp.captured.Items; len(got) != 2 || got[0] != "issue:101" || got[1] != "issue:102" {
		t.Errorf("resolver got items = %v, want [issue:101 issue:102]", got)
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	// A no-epic campaign persists an empty epic_ref (the items-only sentinel) and
	// the response renders it verbatim without panic/mis-render.
	if created.EpicRef != "" {
		t.Errorf("epic_ref = %q, want empty (no-epic variant)", created.EpicRef)
	}
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("persisted items = %+v, want exactly {101,102}", items)
	}
	refs := map[string]bool{}
	for _, it := range items {
		refs[it.IssueRef] = true
	}
	if !refs["issue:101"] || !refs["issue:102"] {
		t.Errorf("item refs = %v, want {issue:101, issue:102}", refs)
	}
}

// TestCreateCampaign_WhitespaceEpicRef_PersistsEmptySentinel proves a
// whitespace-only epic_ref with items present routes to the no-epic branch (the
// handler branches on the TRIMMED value) AND persists Campaign.EpicRef == ""
// (the documented items-only sentinel), not the raw "   " — so a future surface
// parsing Campaign.EpicRef never sees a non-empty, non-ref value.
func TestCreateCampaign_WhitespaceEpicRef_PersistsEmptySentinel(t *testing.T) {
	fp := &fakeIssueSetProvider{result: noEpicDAG()}
	registerIssueSetProvider(t, fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"   ","items":["issue:101","issue:102"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !fp.resolveCalled {
		t.Fatal("ResolveDependencies was not called: whitespace-only epic_ref must route to the no-epic branch")
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	if created.EpicRef != "" {
		t.Errorf("epic_ref = %q, want empty (the no-epic sentinel, not the raw whitespace)", created.EpicRef)
	}
}

// TestCreateCampaign_NoEpic_DanglingEdge_422 is the fail-closed dangling branch:
// a resolver result whose edge targets an issue OUTSIDE the named set surfaces
// 422 campaign_dangling_dependency (the same Assemble contract the epic path
// gives).
func TestCreateCampaign_NoEpic_DanglingEdge_422(t *testing.T) {
	fp := &fakeIssueSetProvider{result: &workmgmt.EpicChildrenResult{
		Children:     []workmgmt.EpicChild{{Number: 101, Title: "a"}},
		DroppedEdges: []workmgmt.DependsEdge{{From: 101, To: 999, Reason: workmgmt.DropNotChild}},
	}}
	registerIssueSetProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_dangling_dependency" {
		t.Errorf("error code = %q, want campaign_dangling_dependency", code)
	}
	if _, ok := details["dangling_not_child"]; !ok {
		t.Errorf("details = %+v, want a dangling_not_child key", details)
	}
}

// TestCreateCampaign_NoEpic_ResolverError_502 is the resolver-transport-failure
// branch: a resolver that returns an error surfaces 502 issue_set_resolution_failed
// (mirroring the epic path's epic_children_query_failed).
func TestCreateCampaign_NoEpic_ResolverError_502(t *testing.T) {
	fp := &fakeIssueSetProvider{resolveErr: errors.New("github rejected the request")}
	registerIssueSetProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "issue_set_resolution_failed" {
		t.Errorf("error code = %q, want issue_set_resolution_failed", code)
	}
}

// TestCreateCampaign_NoEpic_MalformedItemRef_422 is the DEFECT the issue names:
// an operator typo in items used to triage as 502 issue_set_resolution_failed —
// a transport-class code sending the reader after a provider problem that never
// happened. It now answers 422 campaign_item_ref_invalid (#2176).
//
// RESIDUAL, stated rather than papered over: this test necessarily substitutes
// fakeIssueSetProvider (the real github provider needs an installation and a
// package-private fake API client), so no single test crosses the whole
// provider->handler boundary. The seam is pinned by a PAIR: this test proves the
// HANDLER classifies the sentinel, and
// TestProvider_ResolveDependencies_FailClosed in
// backend/internal/workmgmt/github proves the REAL ResolveDependencies WRAPS it.
// The fake therefore returns the exact sentinel-wrapped SHAPE the real resolver
// now produces.
//
// COUNTERFACTUAL (operator condition 4, plan step 8-ii) — OBSERVED, not
// reasoned: deleting the no-epic `errors.Is(err, workmgmt.ErrInvalidItemRef)`
// arm in campaigns.go and running this test produced:
//
//	--- FAIL: TestCreateCampaign_NoEpic_MalformedItemRef_422
//	    campaigns_test.go:1439: status = 502, want 422 (body={"error":{"code":"issue_set_resolution_failed",...}})
//
// Restored byte-identically; green again.
func TestCreateCampaign_NoEpic_MalformedItemRef_422(t *testing.T) {
	// The shape the real resolver returns: multi-%w carrying BOTH the shared
	// sentinel and the underlying parse cause, with the ref named.
	fp := &fakeIssueSetProvider{resolveErr: fmt.Errorf("workmgmt/github: item %q: %w: %w",
		"not-a-ref", workmgmt.ErrInvalidItemRef, errors.New("not a numeric issue reference"))}
	registerIssueSetProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["not-a-ref"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, w.Body.String())
	}
	if env.Error.Code != "campaign_item_ref_invalid" {
		t.Fatalf("error code = %q, want campaign_item_ref_invalid (body=%s)", env.Error.Code, w.Body.String())
	}
	assertShippedItemsEcho(t, env.Error.Details, "not-a-ref")
	assertOwnParseMessage(t, env.Error.Message, "not-a-ref")
	// No-epic: the epic_ref key must be ABSENT — the message and details must not
	// assume an epic that does not exist on this path.
	if _, ok := env.Error.Details["epic_ref"]; ok {
		t.Errorf("details = %+v, want NO epic_ref key on the no-epic path", env.Error.Details)
	}
}

// --- issue-set resolution budget + 504 timeout (E54.59 / #3113) ---

// TestCreateCampaign_NoEpic_ResolutionTimeout_504 is the typed-deadline branch:
// a resolver returning *workmgmt.IssueSetResolutionTimeout must surface 504
// issue_set_resolution_timeout carrying the counts — and the counts must SURVIVE
// the 5xx default-deny detail redactor, which is the coupling that makes
// errors.go load-bearing here. The assertion is on the SHIPPED BODY (through the
// real writeError), not on the details map the handler built, so deleting any of
// the four redactableDetailKeys entries reddens this test.
func TestCreateCampaign_NoEpic_ResolutionTimeout_504(t *testing.T) {
	fp := &fakeIssueSetProvider{resolveErr: &workmgmt.IssueSetResolutionTimeout{
		Resolved: 12, Total: 60, SuggestedLimit: 12, Phase: "fetch_items",
	}}
	registerIssueSetProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`)
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "issue_set_resolution_timeout" {
		t.Fatalf("error code = %q, want issue_set_resolution_timeout (body=%s)", code, w.Body.String())
	}
	for key, want := range map[string]float64{
		"resolved":                       12,
		"items_total":                    60,
		"suggested_grooming_order_limit": 12,
		"budget_seconds":                 float64(DefaultIssueSetResolutionBudget / time.Second),
	} {
		got, ok := details[key].(float64)
		if !ok {
			t.Errorf("detail %q missing or not a number in the SHIPPED body (redacted away?): %+v", key, details)
			continue
		}
		if got != want {
			t.Errorf("detail %q = %v, want %v", key, got, want)
		}
	}
}

// TestCreateCampaign_NoEpic_ResolutionTimeout_NoSuggestion omits the suggestion
// key when the resolver could PROVE no fitting limit (SuggestedLimit 0), while
// still shipping the counts. A 0 rendered as a suggestion would read as "request
// zero items", which is not what the resolver meant.
func TestCreateCampaign_NoEpic_ResolutionTimeout_NoSuggestion(t *testing.T) {
	fp := &fakeIssueSetProvider{resolveErr: &workmgmt.IssueSetResolutionTimeout{
		Resolved: 0, Total: 60, SuggestedLimit: 0, Phase: "fetch_items",
	}}
	registerIssueSetProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`)
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "issue_set_resolution_timeout" {
		t.Fatalf("error code = %q, want issue_set_resolution_timeout", code)
	}
	if _, present := details["suggested_grooming_order_limit"]; present {
		t.Errorf("suggested_grooming_order_limit must be OMITTED when no limit could be proven to fit: %+v", details)
	}
	if got, _ := details["items_total"].(float64); got != 60 {
		t.Errorf("items_total = %v, want 60 (the counts must still ship)", details["items_total"])
	}
}

// TestCreateCampaign_NoEpic_BudgetAnchoredAtRequestStart pins operator condition
// 1(b): the budget is anchored at HANDLER ENTRY rather than at the resolver
// call, so the unbounded per-item pre-resolution work is folded INTO the
// server-bounded span instead of sitting outside it. (This is not a literal
// "same span" as the caller's client timeout — the residual accounting is in
// handleCreateCampaign's requestStart comment — but the anchor is what keeps the
// unbounded work inside the budget, and that is what this test discriminates.)
//
// The discrimination is strict-`<=` against a timestamp taken BEFORE the
// request: with the deadline anchored at the resolver call, everything the
// handler does first (auth, decode, provider resolution) pushes the deadline
// PAST beforeRequest+budget and this test goes red. It also pins the budget's
// VALUE — the default, since Config leaves the field zero.
func TestCreateCampaign_NoEpic_BudgetAnchoredAtRequestStart(t *testing.T) {
	fp := &fakeIssueSetProvider{result: noEpicDAG()}
	registerIssueSetProvider(t, fp)
	repo := newFakeCampaignRepo()
	// Separate the two candidate anchors by a measurable, scale-derived gap.
	// The idempotency lookup runs AFTER handler entry and BEFORE the resolver
	// call, so this delay is exactly the pre-resolution work condition 1(b)
	// named as unbounded.
	preResolutionDelay := timescale.D(200 * time.Millisecond)
	repo.idempotencyLookupDelay = preResolutionDelay
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaignWithKey(t, s,
		`{"repo":"kuhlman-labs/fishhawk","items":["issue:101","issue:102"]}`, "anchor-probe")
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !fp.capturedHasDeadline {
		t.Fatal("the no-epic resolution ran with NO deadline: the issue-set budget was not applied")
	}
	// Threshold placed BETWEEN the two anchors. Anchored at handler entry the
	// deadline is ~preResolutionDelay EARLIER than resolverCall+budget, so it
	// lands below; anchored at the resolver call it is ~resolverCall+budget,
	// which lands above. Half the delay is the margin on both sides, and it
	// scales with timescale.D so the ratio holds on a loaded runner.
	threshold := fp.capturedCallTime.Add(DefaultIssueSetResolutionBudget - preResolutionDelay/2)
	if fp.capturedDeadline.After(threshold) {
		t.Errorf("resolution deadline %s is later than resolverCall+budget-%s: the budget is anchored at the RESOLVER CALL, so the %s of pre-resolution work sits outside the span the caller's client timeout measures (operator condition 1(b))",
			fp.capturedDeadline.Format(time.RFC3339Nano), preResolutionDelay/2, preResolutionDelay)
	}
}

// TestCreateCampaign_NoEpic_BudgetClampedAtReadSite pins operator condition
// 1(a): a Config constructed DIRECTLY above MaxIssueSetResolutionBudget — no
// fishhawkd flag handling in the picture — must still resolve to the ceiling.
// This is what makes "the effective budget never exceeds the maximum" a
// construction-level property rather than one entry point's startup check.
func TestCreateCampaign_NoEpic_BudgetClampedAtReadSite(t *testing.T) {
	fp := &fakeIssueSetProvider{result: noEpicDAG()}
	registerIssueSetProvider(t, fp)
	over := MaxIssueSetResolutionBudget + time.Hour
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), IssueSetResolutionBudget: over})

	if got := s.issueSetResolutionBudget(); got != MaxIssueSetResolutionBudget {
		t.Fatalf("issueSetResolutionBudget() = %s for a Config set to %s, want the %s ceiling", got, over, MaxIssueSetResolutionBudget)
	}

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101","issue:102"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !fp.capturedHasDeadline {
		t.Fatal("the no-epic resolution ran with NO deadline")
	}
	// The deadline is anchored at handler entry, which PRECEDES the resolver
	// call, so resolverCall+ceiling is a sound upper bound: an unclamped
	// over-maximum Config would put the deadline an hour past it.
	if latest := fp.capturedCallTime.Add(MaxIssueSetResolutionBudget); fp.capturedDeadline.After(latest) {
		t.Errorf("resolution deadline %s exceeds the %s ceiling: an over-maximum Config was honoured verbatim",
			fp.capturedDeadline.Format(time.RFC3339Nano), MaxIssueSetResolutionBudget)
	}
}

// TestIssueSetResolutionBudget covers the read-site resolver's three branches
// directly: non-positive -> default, in-range -> honoured verbatim, above the
// maximum -> clamped.
func TestIssueSetResolutionBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  time.Duration
		want time.Duration
	}{
		{"zero uses the default", 0, DefaultIssueSetResolutionBudget},
		{"negative uses the default", -time.Second, DefaultIssueSetResolutionBudget},
		{"in-range is honoured", 45 * time.Second, 45 * time.Second},
		{"at the maximum is honoured", MaxIssueSetResolutionBudget, MaxIssueSetResolutionBudget},
		{"above the maximum is clamped", MaxIssueSetResolutionBudget + time.Nanosecond, MaxIssueSetResolutionBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{IssueSetResolutionBudget: tc.cfg})
			if got := s.issueSetResolutionBudget(); got != tc.want {
				t.Errorf("issueSetResolutionBudget() = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestCreateCampaign_EpicPath_NoIssueSetBudget pins that the issue-set budget
// does NOT bound the epic sweep. EpicChildren reads the sibling set in one
// ListSubIssues call, so it never had the per-item cost this budget exists for,
// and bounding it would be a silent behaviour change on the epic path.
func TestCreateCampaign_EpicPath_NoIssueSetBudget(t *testing.T) {
	fp := &fakeDualProvider{
		name:       workmgmt.Default().Provider,
		epicResult: noEpicDAG(),
	}
	workmgmt.Register(fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), IssueSetResolutionBudget: time.Second})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:7"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !fp.epicCalled {
		t.Fatal("EpicChildren was not called on the epic_ref path")
	}
	if fp.epicHadDeadline {
		t.Error("the epic sweep ran under a deadline: the issue-set budget must not bound the epic branch")
	}
}

// TestCreateCampaign_NoEpic_Cycle_400 is the cycle branch: a resolver result
// whose edges form a cycle among the named set surfaces 400 validation_failed —
// determinately 400, NOT 422 (binding condition 2).
func TestCreateCampaign_NoEpic_Cycle_400(t *testing.T) {
	fp := &fakeIssueSetProvider{result: &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 101, Title: "a"}, {Number: 102, Title: "b"}},
		Edges:    []workmgmt.DependsEdge{{From: 101, To: 102}, {From: 102, To: 101}},
	}}
	registerIssueSetProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101","issue:102"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("error code = %q, want validation_failed (cycle is 400, never 422)", code)
	}
}

// TestCreateCampaign_NeitherEpicRefNorItems_400 is the empty-request guard:
// neither epic_ref nor items → 400 validation_failed on the epic_ref field.
func TestCreateCampaign_NeitherEpicRefNorItems_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("error code = %q, want validation_failed", code)
	}
}

// --- epic_ref classifier refusals (#3648) ---

// TestCreateCampaign_GroupEpicRef_422 pins the group-epic refusal on a provider
// that DOES serve items mode: `mygroup&5` returns 422
// campaign_epic_ref_group_unsupported, the message names GitLab group epics AND
// the items alternative, the details carry epic_ref_form=gitlab_group_epic, and
// the backend provider was NEVER called (no forge round-trip). This is the
// items-supported arm of operator condition 1.
func TestCreateCampaign_GroupEpicRef_422(t *testing.T) {
	fp := &fakeIssueSetProvider{result: noEpicDAG()} // serves items mode
	registerIssueSetProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"mygroup&5"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_epic_ref_group_unsupported" {
		t.Fatalf("code = %q, want campaign_epic_ref_group_unsupported (body=%s)", code, w.Body.String())
	}
	if form, _ := details["epic_ref_form"].(string); form != "gitlab_group_epic" {
		t.Errorf("epic_ref_form = %v, want gitlab_group_epic", details["epic_ref_form"])
	}
	msg := decodeCampaignErrorMessage(t, w)
	for _, want := range []string{"group epic", "items"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q missing %q (items-supported arm must name the items alternative)", msg, want)
		}
	}
	if fp.resolveCalled {
		t.Error("ResolveDependencies was called — a group-epic ref must be refused before any forge round-trip")
	}
}

// TestCreateCampaign_GroupEpicRef_NoItemsSupport_422 pins the OTHER arm of
// operator condition 1: on a provider that serves NEITHER campaign source (a
// File-only provider, here fakeWorkProvider — the gitlab provider serves both
// since #3658), the group-epic remedy must NOT
// recommend items mode (which also fails there) and instead point at driving
// issues standalone.
func TestCreateCampaign_GroupEpicRef_NoItemsSupport_422(t *testing.T) {
	workmgmt.Register(&fakeWorkProvider{name: workmgmt.Default().Provider}) // serves neither
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"mygroup&5"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_epic_ref_group_unsupported" {
		t.Fatalf("code = %q, want campaign_epic_ref_group_unsupported", code)
	}
	// The supported-sources list is empty on a provider serving neither.
	srcs, ok := details["campaign_sources_supported"].([]any)
	if !ok || len(srcs) != 0 {
		t.Errorf("campaign_sources_supported = %v, want an empty list on a neither-source provider", details["campaign_sources_supported"])
	}
	msg := decodeCampaignErrorMessage(t, w)
	if !strings.Contains(msg, "standalone") {
		t.Errorf("message %q must name a remedy that works (standalone) when the provider serves neither source", msg)
	}
}

// TestCreateCampaign_CrossRepoEpicRef_422 pins the cross-repo refusal: an
// owner/name#N ref returns 422 campaign_epic_ref_invalid with
// epic_ref_form=cross_repo_issue, refused before any forge round-trip.
func TestCreateCampaign_CrossRepoEpicRef_422(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"owner/name#25"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_epic_ref_invalid" {
		t.Fatalf("code = %q, want campaign_epic_ref_invalid (body=%s)", code, w.Body.String())
	}
	if form, _ := details["epic_ref_form"].(string); form != "cross_repo_issue" {
		t.Errorf("epic_ref_form = %v, want cross_repo_issue", details["epic_ref_form"])
	}
}

// TestCreateCampaign_UnrecognizedEpicRef_422 pins the RECLASSIFICATION the issue
// headlines: `abc` returns 422 campaign_epic_ref_invalid with
// epic_ref_form=unrecognized. Pre-#3648 this input reached the epic path and
// surfaced 502 epic_children_query_failed (a transport code for caller input).
func TestCreateCampaign_UnrecognizedEpicRef_422(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"abc"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_epic_ref_invalid" {
		t.Fatalf("code = %q, want campaign_epic_ref_invalid (body=%s)", code, w.Body.String())
	}
	if form, _ := details["epic_ref_form"].(string); form != "unrecognized" {
		t.Errorf("epic_ref_form = %v, want unrecognized", details["epic_ref_form"])
	}
}

// TestCreateCampaign_IssueEpicRef_NotRefusedByClassifier proves the classifier
// is NON-REGRESSIVE: every accepted issue-form ref (#25 / issue:25 / 25) reaches
// the existing epic path and produces the existing 201. This is the
// backward-compatibility guard; deleting the classifier's issue-form arm makes
// it go red.
func TestCreateCampaign_IssueEpicRef_NotRefusedByClassifier(t *testing.T) {
	for _, ref := range []string{"#25", "issue:25", "25"} {
		fp := &fakeEpicProvider{result: smallDAG()}
		registerEpicProvider(t, fp)
		s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

		w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"`+ref+`"}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("epic_ref %q: status = %d, want 201 (body=%s)", ref, w.Code, w.Body.String())
		}
		if !fp.called {
			t.Errorf("epic_ref %q: EpicChildren was not called — the classifier refused an accepted issue-form ref", ref)
		}
	}
}

// TestCreateCampaign_EpicChildrenUnsupported_NamesSupportedSources asserts the
// 501 epic_children_unsupported refusal carries campaign_sources_supported and
// that the key SURVIVES 5xx redaction — the value is decoded from the SHIPPED
// body, which is only true if errors.go admits the key. A provider serving
// neither source yields an empty list. Deleting the redactableDetailKeys entry
// makes this go red.
func TestCreateCampaign_EpicChildrenUnsupported_NamesSupportedSources(t *testing.T) {
	workmgmt.Register(&fakeWorkProvider{name: workmgmt.Default().Provider}) // serves neither
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "epic_children_unsupported" {
		t.Fatalf("code = %q, want epic_children_unsupported", code)
	}
	srcs, ok := details["campaign_sources_supported"].([]any)
	if !ok {
		t.Fatalf("campaign_sources_supported missing from the SHIPPED 501 body (redacted away?): %+v", details)
	}
	if len(srcs) != 0 {
		t.Errorf("campaign_sources_supported = %v, want an empty list on a neither-source provider", srcs)
	}
}

// TestCreateCampaign_IssueSetUnsupported_NamesSupportedSources is the no-epic
// sibling: the 501 issue_set_resolution_unsupported refusal carries the same
// key, surviving 5xx redaction.
func TestCreateCampaign_IssueSetUnsupported_NamesSupportedSources(t *testing.T) {
	workmgmt.Register(&fakeWorkProvider{name: workmgmt.Default().Provider}) // serves neither
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "issue_set_resolution_unsupported" {
		t.Fatalf("code = %q, want issue_set_resolution_unsupported", code)
	}
	if _, ok := details["campaign_sources_supported"].([]any); !ok {
		t.Fatalf("campaign_sources_supported missing from the SHIPPED 501 body (redacted away?): %+v", details)
	}
}

// TestCreateCampaign_NoEpic_ProviderNotResolver_501 is the capability-missing
// branch: an items-only POST against a provider that does NOT implement
// IssueSetDependencyResolver (fakeEpicProvider implements EpicChildrenQuerier
// only) surfaces 501 issue_set_resolution_unsupported.
func TestCreateCampaign_NoEpic_ProviderNotResolver_501(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()} // EpicChildrenQuerier, NOT a resolver
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "issue_set_resolution_unsupported" {
		t.Errorf("error code = %q, want issue_set_resolution_unsupported", code)
	}
}

// TestCreateCampaign_EpicRefPresent_UsesEpicPathNotResolver is the
// epic_ref-present regression pin: with epic_ref present the handler dispatches
// the EpicChildrenQuerier sweep and NOT the resolver, even on a provider that
// implements both — the epic path stays byte-identical.
func TestCreateCampaign_EpicRefPresent_UsesEpicPathNotResolver(t *testing.T) {
	fp := &fakeDualProvider{name: workmgmt.Default().Provider, epicResult: smallDAG(), resolveResult: noEpicDAG()}
	workmgmt.Register(fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !fp.epicCalled {
		t.Error("EpicChildren was not called on the epic_ref-present path")
	}
	if fp.resolveCalled {
		t.Error("ResolveDependencies was called on the epic_ref-present path (must use the epic sweep)")
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	// smallDAG (epic path) yields {100,101}; noEpicDAG (resolver) would yield
	// {101,102} — asserting the epic set proves the epic branch ran.
	refs := map[string]bool{}
	for _, it := range items {
		refs[it.IssueRef] = true
	}
	if !refs["issue:100"] || !refs["issue:101"] || refs["issue:102"] {
		t.Errorf("item refs = %v, want the epic-path set {issue:100, issue:101}", refs)
	}
}

// TestCreateCampaign_OperatorAgent_CrossBoundary_E2E is the slice-A cross-layer
// done-means for the campaign-level operator_agent override (E25.12): a POST
// carrying an operator_agent block flows payload -> domain -> JSONB persistence
// -> response, and GET /status echoes it back value-for-value (crossing the
// handler, campaign.Persist, the Postgres column, and rowToCampaign).
func TestCreateCampaign_OperatorAgent_CrossBoundary_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)

	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)

	gh := recordingInstallGitHubClient(t, 7799, &installRecorder{})
	s := New(Config{CampaignRepo: repo, GitHub: gh})

	override := `{"may_approve":"solo_low","must_page_human":["reviewer_reject"]}`
	body := `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","operator_agent":` + override + `}`
	w := postCampaign(t, s, body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	if !jsonValueEqual(t, created.OperatorAgent, []byte(override)) {
		t.Errorf("created operator_agent = %s, want value-equal to %s", created.OperatorAgent, override)
	}

	// GET /status re-reads from the column and echoes the override.
	statusReq := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+created.ID.String()+"/status", nil)
	statusReq.SetPathValue("campaign_id", created.ID.String())
	sw := httptest.NewRecorder()
	s.handleGetCampaignStatus(sw, withAuth(statusReq))
	if sw.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200 (body=%s)", sw.Code, sw.Body.String())
	}
	var status struct {
		Campaign campaignResponse `json:"campaign"`
	}
	if err := json.Unmarshal(sw.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v (body=%s)", err, sw.Body.String())
	}
	if !jsonValueEqual(t, status.Campaign.OperatorAgent, []byte(override)) {
		t.Errorf("status campaign operator_agent = %s, want value-equal to %s", status.Campaign.OperatorAgent, override)
	}
}

// TestCreateCampaign_Idempotency_Replay_E2E is the cross-boundary done-means
// for E25.13 (#1455): two POST /v0/campaigns with the SAME Idempotency-Key
// against a real Postgres CampaignRepo return the SAME campaign id, the second
// with HTTP 200 + idempotent:true, and EXACTLY ONE campaign row is persisted —
// duplicate suppression that fails if the dedup is a no-op. The replay also
// short-circuits before the GitHub install resolution.
func TestCreateCampaign_Idempotency_Replay_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)

	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)

	rec := &installRecorder{}
	gh := recordingInstallGitHubClient(t, 7788, rec)
	s := New(Config{CampaignRepo: repo, GitHub: gh})

	body := `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`

	// First POST: fresh create at 201, no idempotent flag.
	w1 := postCampaignWithKey(t, s, body, "campaign-key-1")
	if w1.Code != http.StatusCreated {
		t.Fatalf("first create status = %d, want 201 (body=%s)", w1.Code, w1.Body.String())
	}
	var first campaignResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode first: %v", err)
	}
	if first.Idempotent {
		t.Error("first create carried idempotent:true, want false on a fresh create")
	}

	// Second POST same key: replay at 200 + idempotent:true, same id.
	w2 := postCampaignWithKey(t, s, body, "campaign-key-1")
	if w2.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200 (body=%s)", w2.Code, w2.Body.String())
	}
	var second campaignResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("replay id = %s, want %s (same campaign)", second.ID, first.ID)
	}
	if !second.Idempotent {
		t.Error("replay missing idempotent:true")
	}

	// EXACTLY ONE campaign row for the repo — the duplicate was suppressed.
	rows, err := repo.ListCampaigns(context.Background(), campaign.ListCampaignsFilter{
		Repo:  "kuhlman-labs/fishhawk",
		Limit: 100,
	})
	if err != nil {
		t.Fatalf("list campaigns: %v", err)
	}
	if len(rows) != 1 {
		t.Errorf("persisted campaign count = %d, want 1 (duplicate suppressed)", len(rows))
	}

	// The replay short-circuited before the GitHub install resolution: only the
	// first create hit it.
	rec.mu.Lock()
	hits := rec.hits
	rec.mu.Unlock()
	if hits != 1 {
		t.Errorf("install endpoint hits = %d, want 1 (replay must not do GitHub work)", hits)
	}
}

// TestCreateCampaign_Idempotency_FirstCall_201_NoFlag pins the ErrNotFound
// fall-through branch: the FIRST POST carrying a key (no prior campaign)
// creates at 201 and the response carries NO idempotent key (omitempty over
// false), so a fresh create is byte-identical to a keyless one.
func TestCreateCampaign_Idempotency_FirstCall_201_NoFlag(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaignWithKey(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`, "fresh-key")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, present := raw["idempotent"]; present {
		t.Errorf("idempotent key present on a fresh create, want omitted (body=%s)", w.Body.String())
	}
}

// TestCreateCampaign_Idempotency_LookupError_500 covers the third idempotency
// branch: a non-NotFound error from GetCampaignByIdempotencyKey surfaces 500
// internal_error and never dispatches the provider.
func TestCreateCampaign_Idempotency_LookupError_500(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	repo.getIdempErr = fmt.Errorf("boom")
	s := New(Config{CampaignRepo: repo})

	w := postCampaignWithKey(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`, "key-x")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
	if fp.called {
		t.Error("provider dispatched despite an idempotency lookup error")
	}
}

// TestCreateCampaign_NoOperatorAgent_Omitted is the unchanged-behavior pin: a
// create with no operator_agent yields a response with NO operator_agent key
// (omitempty over nil bytes), so existing campaigns and clients see byte-
// identical output to pre-E25.12.
func TestCreateCampaign_NoOperatorAgent_Omitted(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, present := raw["operator_agent"]; present {
		t.Errorf("operator_agent key present with no override, want omitted (body=%s)", w.Body.String())
	}
}

// TestCreateCampaign_OperatorAgent_Echoed_201 asserts a well-formed override is
// accepted (201) and echoed on the response — the happy path of the new
// validateOperatorAgent branch over the fake repo.
func TestCreateCampaign_OperatorAgent_Echoed_201(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install skipped

	override := `{"may_retry":"infra_flake"}`
	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","operator_agent":`+override+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var c campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !jsonValueEqual(t, c.OperatorAgent, []byte(override)) {
		t.Errorf("operator_agent = %s, want value-equal to %s", c.OperatorAgent, override)
	}
}

// TestCreateCampaign_MalformedOperatorAgent_400 covers the validateOperatorAgent
// reject branch for a syntactically-valid but type-wrong block (a JSON string,
// not an operator-agent object): 400 validation_failed, before any provider
// dispatch.
func TestCreateCampaign_MalformedOperatorAgent_400(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","operator_agent":"not-an-object"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if fp.called {
		t.Error("provider dispatched despite a malformed operator_agent")
	}
}

// TestCreateCampaign_UnknownFieldOperatorAgent_400 covers the
// DisallowUnknownFields reject branch: an operator_agent block carrying an
// unrecognized knob is rejected 400, not stored opaquely.
func TestCreateCampaign_UnknownFieldOperatorAgent_400(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","operator_agent":{"bogus_knob":"x"}}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if fp.called {
		t.Error("provider dispatched despite an unknown operator_agent field")
	}
}

// TestCreateCampaign_NullOperatorAgent_201 pins the "JSON null is not an
// override" branch: an explicit `null` is treated as absent (201, no
// operator_agent echoed), never stored as the literal bytes "null".
func TestCreateCampaign_NullOperatorAgent_201(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","operator_agent":null}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, present := raw["operator_agent"]; present {
		t.Errorf("operator_agent key present for a null override, want omitted (body=%s)", w.Body.String())
	}
}

// jsonValueEqual reports whether two raw JSON blobs are semantically equal,
// tolerating whitespace/key-order normalization (Postgres JSONB storage).
func jsonValueEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("unmarshal %q: %v", a, err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("unmarshal %q: %v", b, err)
	}
	return reflect.DeepEqual(av, bv)
}

// TestCreateCampaign_ResolvesInstallation asserts the create handler CALLS
// GetRepoInstallation with the request's RepoRef — the install-resolution
// wiring required beyond the happy-path e2e fake.
func TestCreateCampaign_ResolvesInstallation(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)

	rec := &installRecorder{}
	gh := recordingInstallGitHubClient(t, 4242, rec)
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.hits == 0 {
		t.Fatal("GetRepoInstallation was not called")
	}
	if rec.owner != "kuhlman-labs" || rec.name != "fishhawk" {
		t.Errorf("GetRepoInstallation RepoRef = %s/%s, want kuhlman-labs/fishhawk", rec.owner, rec.name)
	}
	// The resolved id reaches the provider's EpicChildren target.
	if fp.captured.Target.Scope != forge.FromGitHubInstallationID(4242) {
		t.Errorf("provider Target.Scope = %q, want scope for installation 4242", fp.captured.Target.Scope.Ref())
	}
	if fp.captured.Epic != "issue:99" {
		t.Errorf("provider Epic = %q, want issue:99", fp.captured.Epic)
	}
}

// TestCreateCampaign_NotInstalled_422 asserts the App-not-installed branch
// (404 -> ErrNotInstalled) surfaces a typed 422, not a 500/panic.
func TestCreateCampaign_NotInstalled_422(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)

	gh := newInstallationGitHubClient(t, 0, true) // 404 -> ErrNotInstalled
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "repo_not_installed" {
		t.Errorf("code = %q, want repo_not_installed", code)
	}
	if fp.called {
		t.Error("provider EpicChildren dispatched despite unresolved installation")
	}
}

// TestCreateCampaign_InstallationError_502 asserts a transient
// (non-ErrNotInstalled) installation-resolution failure is surfaced as 502
// by the handler before any provider dispatch.
func TestCreateCampaign_InstallationError_502(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"server error"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	gh := &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  &fakeTokenProvider{tok: "ghs_t"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "ghs_jwt", nil },
	}
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "installation_resolution_failed" {
		t.Errorf("code = %q, want installation_resolution_failed", code)
	}
	if fp.called {
		t.Error("provider dispatched despite a resolution error")
	}
}

// TestCreateCampaign_Idempotency_Dedup_SameID is the enforced-dedup pin over
// the fake repo (E25.13 / #1455, superseding the prior "header ignored, not
// honoured" pin): two POSTs of the same {repo, epic_ref} WITH the same
// Idempotency-Key return the SAME campaign id — the first at 201, the replay at
// 200. A different key mints a distinct campaign. The Postgres-backed
// duplicate-suppression done-means lives in
// TestCreateCampaign_Idempotency_Replay_E2E.
func TestCreateCampaign_Idempotency_Dedup_SameID(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()}) // GitHub nil: install resolution skipped

	body := `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`
	post := func(key string, wantCode int) campaignResponse {
		w := postCampaignWithKey(t, s, body, key)
		if w.Code != wantCode {
			t.Fatalf("key %q status = %d, want %d (body=%s)", key, w.Code, wantCode, w.Body.String())
		}
		var c campaignResponse
		if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return c
	}

	first := post("the-same-key", http.StatusCreated)
	replay := post("the-same-key", http.StatusOK)
	if first.ID != replay.ID {
		t.Errorf("replay id %s != first id %s; same Idempotency-Key must dedup", replay.ID, first.ID)
	}
	other := post("a-different-key", http.StatusCreated)
	if other.ID == first.ID {
		t.Errorf("different key returned the same id %s; a distinct key must mint a distinct campaign", other.ID)
	}
}

// TestCreateCampaign_RequireWriteScope_403 asserts a bearer token missing
// write:campaigns is rejected 403 insufficient_scope.
func TestCreateCampaign_RequireWriteScope_403(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	id := Identity{Subject: "github:op", TokenID: "tok_no_campaigns", Scopes: []string{"write:runs"}}
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns",
		strings.NewReader(`{"repo":"x/y","epic_ref":"issue:1"}`))
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleCreateCampaign(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "insufficient_scope" {
		t.Errorf("code = %q, want insufficient_scope", code)
	}
}

// TestCreateCampaign_NilRepo_503 asserts the nil-CampaignRepo guard.
func TestCreateCampaign_NilRepo_503(t *testing.T) {
	s := New(Config{}) // no CampaignRepo
	w := postCampaign(t, s, `{"repo":"x/y","epic_ref":"issue:1"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_repo_unconfigured" {
		t.Errorf("code = %q, want campaign_repo_unconfigured", code)
	}
}

func TestCreateCampaign_BadJSON_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	w := postCampaign(t, s, `{not json`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

func TestCreateCampaign_UnknownField_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	w := postCampaign(t, s, `{"repo":"x/y","epic_ref":"issue:1","extra":"x"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 on unknown field", w.Code)
	}
}

func TestCreateCampaign_BadRepo_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	w := postCampaign(t, s, `{"repo":"not-a-repo","epic_ref":"issue:1"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

func TestCreateCampaign_EmptyEpicRef_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	w := postCampaign(t, s, `{"repo":"x/y","epic_ref":"  "}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// TestCreateCampaign_DanglingDependency_422 asserts a non-empty DroppedEdges
// from the provider fails closed at the Assemble boundary with a typed 422.
func TestCreateCampaign_DanglingDependency_422(t *testing.T) {
	fp := &fakeEpicProvider{result: &workmgmt.EpicChildrenResult{
		Children:     []workmgmt.EpicChild{{Number: 100}},
		DroppedEdges: []workmgmt.DependsEdge{{From: 100, To: 999}},
	}}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_dangling_dependency" {
		t.Errorf("code = %q, want campaign_dangling_dependency", code)
	}
	// A genuine out-of-epic edge (100 -> 999) is categorized under
	// dangling_not_child, keeping the "not a fellow child" cause; the
	// excluded-incomplete key is absent (#2120).
	if refs, ok := details["dangling_not_child"].([]any); !ok || len(refs) != 1 || refs[0] != "issue:100->issue:999" {
		t.Errorf("dangling_not_child = %v, want [issue:100->issue:999]", details["dangling_not_child"])
	}
	if _, ok := details["dangling_excluded_incomplete"]; ok {
		t.Errorf("details = %+v, want NO dangling_excluded_incomplete key (out-of-epic cause)", details)
	}
}

// TestCreateCampaign_Cycle_400 asserts a dependency cycle surfaced by
// plan.Waves fails closed with a 400.
func TestCreateCampaign_Cycle_400(t *testing.T) {
	// 100 -> 101 -> 100 is a cycle over the sibling set.
	fp := &fakeEpicProvider{result: &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 100}, {Number: 101}},
		Edges:    []workmgmt.DependsEdge{{From: 100, To: 101}, {From: 101, To: 100}},
	}}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// TestCreateCampaign_EpicChildrenQueryError_502 asserts a provider query
// failure surfaces a 502.
func TestCreateCampaign_EpicChildrenQueryError_502(t *testing.T) {
	fp := &fakeEpicProvider{queryErr: fmt.Errorf("github boom")}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "epic_children_query_failed" {
		t.Errorf("code = %q, want epic_children_query_failed", code)
	}
}

// TestCreateCampaign_ProviderNotQuerier_501 asserts a provider that does NOT
// implement EpicChildrenQuerier fails closed with a typed 501.
func TestCreateCampaign_ProviderNotQuerier_501(t *testing.T) {
	// Register a plain Provider (the work-item fake) that lacks EpicChildren.
	workmgmt.Register(&fakeWorkProvider{name: workmgmt.Default().Provider})
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "epic_children_unsupported" {
		t.Errorf("code = %q, want epic_children_unsupported", code)
	}
}

// TestCreateCampaign_UnknownProvider_501 asserts an unregistered conventions
// provider id fails closed with provider_unimplemented.
func TestCreateCampaign_UnknownProvider_501(t *testing.T) {
	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) {
		return workmgmt.Conventions{Provider: "never_registered_provider"}, nil
	}
	t.Cleanup(func() { conventionsLoader = prev })
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "provider_unimplemented" {
		t.Errorf("code = %q, want provider_unimplemented", code)
	}
}

// TestCreateCampaign_UnknownProvider_RedactsCauseJoinsInLog is the CALL-SITE
// behavioural proof for campaigns.go demanded by operator condition 3 of E67.29
// / #2631. The AST guard (raw_cause_guard_test.go) can prove this site no longer
// passes a raw cause as the MESSAGE, but a syntactic package scan cannot prove
// the cause is actually routed through internalCauseKey, nor that the operator
// log retains it. So this drives the REAL handleCreateCampaign and asserts both
// halves of the join at once:
//
//   - the client 501 body carries the static message, the product-owned
//     provider/registered detail keys, error_ref, and NEITHER the cause text nor
//     the literal "__cause" channel key;
//   - ONE operator log record carries that SAME error_ref together with the full
//     cause.
//
// Counterfactual: drop internalCauseKey from the campaigns.go call site and the
// log-cause assertion goes RED while the body assertions stay green — which is
// precisely the hole the AST guard alone leaves open.
func TestCreateCampaign_UnknownProvider_RedactsCauseJoinsInLog(t *testing.T) {
	// A distinctive unregistered provider id: it is what UnknownProviderError
	// renders into its message, so finding it in the log proves the CAUSE (not
	// merely the allow-listed `provider` detail) survived into the record.
	const providerID = "never_registered_campaign_cause_sentinel"
	const reqID = "campaign-cond3-ref"

	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) {
		return workmgmt.Conventions{Provider: providerID}, nil
	}
	t.Cleanup(func() { conventionsLoader = prev })

	var logBuf bytes.Buffer
	s := New(Config{
		CampaignRepo: newFakeCampaignRepo(),
		Logger:       slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})

	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns",
		strings.NewReader(`{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyRequestID, reqID))
	w := httptest.NewRecorder()
	s.handleCreateCampaign(w, withAuth(req))

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}

	// (a) The client body: no cause, no internal channel key.
	body := w.Body.String()
	if strings.Contains(body, internalCauseKey) {
		t.Errorf("internal cause key leaked into the campaign 501 body: %s", body)
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "provider_unimplemented" {
		t.Errorf("code = %q, want provider_unimplemented", code)
	}
	if _, present := details[internalCauseKey]; present {
		t.Errorf("details still carry %q: %v", internalCauseKey, details)
	}
	// The product-owned keys DO survive the default-deny allow-list (condition 2).
	if details["provider"] != providerID {
		t.Errorf("details[provider] = %v, want %q (an admitted, product-owned key)", details["provider"], providerID)
	}
	if _, present := details["registered"]; !present {
		t.Errorf("details[registered] was dropped; it is an admitted, product-owned key: %v", details)
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode body: %v (%s)", err, body)
	}
	if env.Error.ErrorRef != reqID {
		t.Fatalf("body error_ref = %q, want %q", env.Error.ErrorRef, reqID)
	}
	if env.Error.Message != "the resolved work-item provider is not implemented" {
		t.Errorf("message = %q, want the static literal", env.Error.Message)
	}

	// (b) ONE operator log record joins the SAME ref with the full cause.
	rec := soleLogRecord(t, &logBuf, "http error response")
	if rec["error_ref"] != reqID {
		t.Errorf("log error_ref = %v, want %q (must equal the body ref)", rec["error_ref"], reqID)
	}
	cause, _ := rec["cause"].(string)
	if !strings.Contains(cause, providerID) {
		t.Errorf("log cause = %v, want it to carry the provider cause %q joined to the ref", rec["cause"], providerID)
	}
}

// TestCreateCampaign_ConventionsError_500 asserts a conventions-load failure
// surfaces a 500.
func TestCreateCampaign_ConventionsError_500(t *testing.T) {
	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) {
		return workmgmt.Conventions{}, fmt.Errorf("conventions boom")
	}
	t.Cleanup(func() { conventionsLoader = prev })
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
}

// TestCreateCampaign_PostExtraction_RefusalCodes is the EXTRACTION REGRESSION
// PIN for #3647. handleCreateCampaign's source-resolution span — installation
// lookup, provider resolution, the epic-sweep / issue-set branch and the
// ratified-rank permutation — moved VERBATIM into the shared
// resolveCampaignSource so POST /v0/campaigns/preview resolves the identical
// set. That move carries twelve distinct refusal branches, and a silent change
// to any of them would degrade a SHIPPED surface to serve an unshipped one.
//
// The pre-existing per-refusal tests above remain the primary oracle (they pass
// UNCHANGED, which is the real proof the extraction is behaviour-preserving).
// This table is the SECOND, compact statement of the same claim: one case per
// moved refusal code, so deleting a moved branch reddens the case naming it
// rather than only an unrelated-looking test elsewhere in the file.
func TestCreateCampaign_PostExtraction_RefusalCodes(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T) *Server
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "validation_failed (repo not owner/name)",
			setup:      func(*testing.T) *Server { return New(Config{CampaignRepo: newFakeCampaignRepo()}) },
			body:       `{"repo":"nope","epic_ref":"issue:99"}`,
			wantStatus: http.StatusBadRequest, wantCode: "validation_failed",
		},
		{
			name:       "validation_failed (no source)",
			setup:      func(*testing.T) *Server { return New(Config{CampaignRepo: newFakeCampaignRepo()}) },
			body:       `{"repo":"kuhlman-labs/fishhawk"}`,
			wantStatus: http.StatusBadRequest, wantCode: "validation_failed",
		},
		{
			name: "repo_not_installed",
			setup: func(t *testing.T) *Server {
				registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
				return New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: newInstallationGitHubClient(t, 0, true)})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "repo_not_installed",
		},
		{
			name: "internal_error (conventions load)",
			setup: func(t *testing.T) *Server {
				prev := conventionsLoader
				conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) {
					return workmgmt.Conventions{}, fmt.Errorf("conventions boom")
				}
				t.Cleanup(func() { conventionsLoader = prev })
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`,
			wantStatus: http.StatusInternalServerError, wantCode: "internal_error",
		},
		{
			name: "provider_unimplemented",
			setup: func(t *testing.T) *Server {
				prev := conventionsLoader
				conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) {
					return workmgmt.Conventions{Provider: "never_registered_provider"}, nil
				}
				t.Cleanup(func() { conventionsLoader = prev })
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`,
			wantStatus: http.StatusNotImplemented, wantCode: "provider_unimplemented",
		},
		{
			name: "epic_children_unsupported",
			setup: func(t *testing.T) *Server {
				registerIssueSetProvider(t, &fakeIssueSetProvider{result: noEpicDAG()})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`,
			wantStatus: http.StatusNotImplemented, wantCode: "epic_children_unsupported",
		},
		{
			name: "epic_children_query_failed",
			setup: func(t *testing.T) *Server {
				registerEpicProvider(t, &fakeEpicProvider{queryErr: errors.New("boom")})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`,
			wantStatus: http.StatusBadGateway, wantCode: "epic_children_query_failed",
		},
		{
			name: "campaign_item_ref_invalid (epic subset path)",
			setup: func(t *testing.T) *Server {
				registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["not-a-ref"]}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "campaign_item_ref_invalid",
		},
		{
			name: "campaign_item_not_child",
			setup: func(t *testing.T) *Server {
				registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:999"]}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "campaign_item_not_child",
		},
		{
			name: "issue_set_resolution_unsupported",
			setup: func(t *testing.T) *Server {
				registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`,
			wantStatus: http.StatusNotImplemented, wantCode: "issue_set_resolution_unsupported",
		},
		{
			name: "issue_set_resolution_failed",
			setup: func(t *testing.T) *Server {
				registerIssueSetProvider(t, &fakeIssueSetProvider{resolveErr: errors.New("github rejected the request")})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`,
			wantStatus: http.StatusBadGateway, wantCode: "issue_set_resolution_failed",
		},
		{
			name: "campaign_item_ref_invalid (no-epic path)",
			setup: func(t *testing.T) *Server {
				registerIssueSetProvider(t, &fakeIssueSetProvider{
					resolveErr: fmt.Errorf("%w: %q", workmgmt.ErrInvalidItemRef, "not-a-ref"),
				})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","items":["not-a-ref"]}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "campaign_item_ref_invalid",
		},
		{
			name: "issue_set_resolution_timeout",
			setup: func(t *testing.T) *Server {
				registerIssueSetProvider(t, &fakeIssueSetProvider{
					resolveErr: &workmgmt.IssueSetResolutionTimeout{Resolved: 3, Total: 41, SuggestedLimit: 3},
				})
				return New(Config{CampaignRepo: newFakeCampaignRepo()})
			},
			body:       `{"repo":"kuhlman-labs/fishhawk","items":["issue:101"]}`,
			wantStatus: http.StatusGatewayTimeout, wantCode: "issue_set_resolution_timeout",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.setup(t)
			w := postCampaign(t, s, tc.body)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if code := decodeCampaignError(t, w); code != tc.wantCode {
				t.Errorf("code = %q, want %q", code, tc.wantCode)
			}
		})
	}
}

// --- next_action precedence (pure function) ---

func TestComputeCampaignNextAction_Precedence(t *testing.T) {
	cases := []struct {
		name               string
		elig               campaign.Eligibility
		want               string
		wantRef            string
		wantDetailContains string
	}{
		{
			// THE #1838 fix: a stuck FAILED item no longer suppresses an ELIGIBLE
			// sibling — the eligible item is dispatched first (start_run) so the
			// campaign keeps making progress while the failed item is quarantined.
			name:    "failed and eligible both present -> start_run (eligible wins)",
			elig:    campaign.Eligibility{Failed: []string{"issue:5"}, Eligible: []string{"issue:6"}},
			want:    "start_run",
			wantRef: "issue:6",
		},
		{
			// PAUSED now outranks a stuck FAILED item (#1838 reorder: a gate
			// hand-off is surfaced before the stuck-failure attention).
			name:    "failed and paused both present -> resume (paused wins)",
			elig:    campaign.Eligibility{Failed: []string{"issue:5"}, Paused: []string{"issue:6"}},
			want:    "resume",
			wantRef: "issue:6",
		},
		{
			// PAUSED outranks ELIGIBLE: a gate hand-off is surfaced before dispatch.
			name:    "paused and eligible both present -> resume",
			elig:    campaign.Eligibility{Paused: []string{"issue:7"}, Eligible: []string{"issue:8"}},
			want:    "resume",
			wantRef: "issue:7",
		},
		{
			name:    "paused only -> resume",
			elig:    campaign.Eligibility{Paused: []string{"issue:9"}},
			want:    "resume",
			wantRef: "issue:9",
		},
		{
			name:    "eligible only -> start_run",
			elig:    campaign.Eligibility{Eligible: []string{"issue:6"}},
			want:    "start_run",
			wantRef: "issue:6",
		},
		{
			// start_run WINS over attend_human_led: an autonomous item is eligible
			// even though a human-led item is ALSO deps-satisfied, so autonomous
			// dispatch is surfaced first and human-led work never stalls it.
			name:    "eligible and human-led both present -> start_run (autonomous wins)",
			elig:    campaign.Eligibility{Eligible: []string{"issue:6"}, HumanLed: []string{"issue:12"}},
			want:    "start_run",
			wantRef: "issue:6",
		},
		{
			// Restartable (#1729): a deps-satisfied cancelled item surfaces as
			// start_run so its dependents unblock — the campaign-wedge fix.
			name:    "restartable only -> start_run",
			elig:    campaign.Eligibility{Restartable: []string{"issue:20"}},
			want:    "start_run",
			wantRef: "issue:20",
		},
		{
			// Eligible OUTRANKS Restartable: a fresh unstarted item is preferred
			// over restarting a cancelled one.
			name:    "eligible and restartable both present -> start_run (eligible wins)",
			elig:    campaign.Eligibility{Eligible: []string{"issue:6"}, Restartable: []string{"issue:20"}},
			want:    "start_run",
			wantRef: "issue:6",
		},
		{
			// Restartable OUTRANKS HumanLed: an autonomous restart is surfaced
			// before human-led work.
			name:    "restartable and human-led both present -> start_run (restartable wins)",
			elig:    campaign.Eligibility{Restartable: []string{"issue:20"}, HumanLed: []string{"issue:12"}},
			want:    "start_run",
			wantRef: "issue:20",
		},
		{
			// A RESTARTABLE item outranks a stuck FAILED item (#1838): the
			// restartable dispatch is surfaced first so a genuinely-stuck failure
			// never suppresses still-actionable work.
			name:    "failed and restartable both present -> start_run (restartable wins)",
			elig:    campaign.Eligibility{Failed: []string{"issue:5"}, Restartable: []string{"issue:20"}},
			want:    "start_run",
			wantRef: "issue:20",
		},
		{
			// attend_human_led fires ONLY when no autonomous item is eligible.
			name:    "human-led only -> attend_human_led",
			elig:    campaign.Eligibility{HumanLed: []string{"issue:12"}},
			want:    "attend_human_led",
			wantRef: "issue:12",
		},
		{
			name: "running only -> wait",
			elig: campaign.Eligibility{Running: []string{"issue:7"}},
			want: "wait",
		},
		{
			name: "blocked only -> wait",
			elig: campaign.Eligibility{Blocked: []string{"issue:8"}},
			want: "wait",
		},
		{
			name: "all done -> complete",
			elig: campaign.Eligibility{Done: []string{"issue:9"}},
			want: "complete",
		},
		{
			// A genuinely-stuck failed item (deps-unsatisfied or human-led, so it
			// stayed in Failed rather than diverting to Restartable) is the ONLY
			// case that still surfaces attention — with the honest #1838 detail
			// that names no verb that refuses (no more "retry or abandon").
			name:               "failed only -> attention (stuck, honest detail)",
			elig:               campaign.Eligibility{Failed: []string{"issue:10"}},
			want:               "attention",
			wantRef:            "issue:10",
			wantDetailContains: "cannot be auto-restarted",
		},
		{
			name: "cancelled only -> complete",
			elig: campaign.Eligibility{Cancelled: []string{"issue:11"}},
			want: "complete",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The seven-arm precedence is the NON-terminal computation; the
			// terminal post-filter (#2681) has its own table below.
			got := computeCampaignNextAction(campaign.StateRunning, tc.elig)
			if got.Action != tc.want {
				t.Errorf("action = %q, want %q", got.Action, tc.want)
			}
			if tc.wantRef != "" && got.IssueRef != tc.wantRef {
				t.Errorf("issue_ref = %q, want %q", got.IssueRef, tc.wantRef)
			}
			if tc.wantDetailContains != "" && !strings.Contains(got.Detail, tc.wantDetailContains) {
				t.Errorf("detail = %q, want to contain %q", got.Detail, tc.wantDetailContains)
			}
		})
	}
}

// TestToCampaignRollupPayload_HumanLedNonNil asserts the new human_led slice is
// normalized to a non-nil array (never JSON null) when empty, and passes a
// populated HumanLed partition through.
func TestToCampaignRollupPayload_HumanLedNonNil(t *testing.T) {
	// Empty HumanLed → non-nil array on the wire.
	empty := toCampaignRollupPayload(campaign.Eligibility{})
	if empty.HumanLed == nil {
		t.Errorf("HumanLed = nil, want non-nil empty slice")
	}
	b, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"human_led":[]`) {
		t.Errorf("json = %s, want human_led as []", b)
	}
	// Populated HumanLed flows through unchanged.
	got := toCampaignRollupPayload(campaign.Eligibility{HumanLed: []string{"issue:12"}})
	if !reflect.DeepEqual(got.HumanLed, []string{"issue:12"}) {
		t.Errorf("HumanLed = %v, want [issue:12]", got.HumanLed)
	}
}

// TestToCampaignRollupPayload_RestartableBucketedByOwnState is the #5267 unit
// pin for the wire rollup: each Restartable ref rides the slice of its own
// state. RestartableFailed names the failed ones, so they go in failed (after
// the stuck Failed refs) and every other Restartable ref goes in cancelled
// (after the stuck Cancelled refs), each in Restartable order. A failed item is
// never folded into cancelled.
func TestToCampaignRollupPayload_RestartableBucketedByOwnState(t *testing.T) {
	got := toCampaignRollupPayload(campaign.Eligibility{
		Failed:            []string{"issue:1"},
		Cancelled:         []string{"issue:2"},
		Restartable:       []string{"issue:a", "issue:b", "issue:c"},
		RestartableFailed: []string{"issue:b"},
	})
	if !reflect.DeepEqual(got.Failed, []string{"issue:1", "issue:b"}) {
		t.Errorf("Failed = %v, want [issue:1 issue:b] (a restartable failed item rides failed)", got.Failed)
	}
	if !reflect.DeepEqual(got.Cancelled, []string{"issue:2", "issue:a", "issue:c"}) {
		t.Errorf("Cancelled = %v, want [issue:2 issue:a issue:c] (only restartable cancelled items ride cancelled)", got.Cancelled)
	}
	// The minimal shape the plan names: Restartable [a,b], RestartableFailed [b].
	got = toCampaignRollupPayload(campaign.Eligibility{
		Restartable:       []string{"issue:a", "issue:b"},
		RestartableFailed: []string{"issue:b"},
	})
	if !reflect.DeepEqual(got.Failed, []string{"issue:b"}) || !reflect.DeepEqual(got.Cancelled, []string{"issue:a"}) {
		t.Errorf("failed/cancelled = %v/%v, want [issue:b]/[issue:a]", got.Failed, got.Cancelled)
	}
	// Empty partitions stay non-nil arrays on the wire.
	empty := toCampaignRollupPayload(campaign.Eligibility{})
	if empty.Failed == nil || empty.Cancelled == nil {
		t.Errorf("failed/cancelled = %#v/%#v, want non-nil empty slices", empty.Failed, empty.Cancelled)
	}
}

// TestGetCampaignStatus_RestartableFailedItemRidesFailed_E2E is the #5267
// HTTP done-means: GET /v0/campaigns/{id}/status over a deps-satisfied failed
// item linked to a run (real NextEligible + toCampaignRollupPayload) reports the
// item failed in items[], in rollup.failed, NOT in rollup.cancelled, with
// next_action start_run on it. Before the fix the rollup folded it into
// cancelled while items[] said failed.
func TestGetCampaignStatus_RestartableFailedItemRidesFailed_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	staleRun := uuid.New()
	c, _ := seedTerminalFailedCampaign(crepo, &staleRun)

	st := getCampaignStatusBody(t, s, c.ID)
	var itemState string
	for _, it := range st.Items {
		if it.IssueRef == "issue:111" {
			itemState = it.State
		}
	}
	if itemState != string(campaign.ItemStateFailed) {
		t.Errorf("items[issue:111].state = %q, want failed", itemState)
	}
	if !containsRef(st.Rollup.Failed, "issue:111") {
		t.Errorf("rollup.failed = %v, want issue:111 (a restartable failed item rides failed, #5267)", st.Rollup.Failed)
	}
	if len(st.Rollup.Cancelled) != 0 {
		t.Errorf("rollup.cancelled = %v, want [] (a failed item is never shown as cancelled, #5267)", st.Rollup.Cancelled)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:111" {
		t.Errorf("next_action = %+v, want start_run issue:111", st.NextAction)
	}
}

// TestComputeCampaignNextAction_ClosedCountsBucketRestartableByOwnState pins
// the terminal `closed` detail counts against the wire rollup (#5267): on a
// terminal CANCELLED campaign a restartable FAILED item counts as failed, and
// a restartable CANCELLED item counts as cancelled.
func TestComputeCampaignNextAction_ClosedCountsBucketRestartableByOwnState(t *testing.T) {
	got := computeCampaignNextAction(campaign.StateCancelled, campaign.Eligibility{
		Restartable: []string{"issue:111"}, RestartableFailed: []string{"issue:111"},
	})
	if got.Action != "closed" {
		t.Fatalf("action = %q, want closed", got.Action)
	}
	if !strings.Contains(got.Detail, "0 succeeded, 1 failed, 0 cancelled") {
		t.Errorf("detail = %q, want it to read 0 succeeded, 1 failed, 0 cancelled (a restartable failed item counts as failed)", got.Detail)
	}
	got = computeCampaignNextAction(campaign.StateCancelled, campaign.Eligibility{
		Done: []string{"issue:1"}, Restartable: []string{"issue:111", "issue:112"}, RestartableFailed: []string{"issue:112"},
	})
	if !strings.Contains(got.Detail, "1 succeeded, 1 failed, 1 cancelled") {
		t.Errorf("detail = %q, want it to read 1 succeeded, 1 failed, 1 cancelled (each restartable item counts in its own state)", got.Detail)
	}
}

// --- read handler tests ---

func TestGetCampaign_BadUUID_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/not-a-uuid", nil)
	req.SetPathValue("campaign_id", "not-a-uuid")
	w := httptest.NewRecorder()
	s.handleGetCampaign(w, withAuth(req))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

func TestGetCampaign_NotFound_404(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	id := uuid.New()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+id.String(), nil)
	req.SetPathValue("campaign_id", id.String())
	w := httptest.NewRecorder()
	s.handleGetCampaign(w, withAuth(req))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_found" {
		t.Errorf("code = %q, want campaign_not_found", code)
	}
}

func TestGetCampaign_NilRepo_503(t *testing.T) {
	s := New(Config{})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+uuid.New().String(), nil)
	req.SetPathValue("campaign_id", uuid.New().String())
	w := httptest.NewRecorder()
	s.handleGetCampaign(w, withAuth(req))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

func TestGetCampaign_HappyPath(t *testing.T) {
	repo := newFakeCampaignRepo()
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", nil)
	s := New(Config{CampaignRepo: repo})

	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String(), nil)
	req.SetPathValue("campaign_id", c.ID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaign(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var got campaignResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.ID != c.ID || got.EpicRef != "issue:99" {
		t.Errorf("got = %+v, want id/epic_ref echoed", got)
	}
}

func TestListCampaignItems_HappyPath(t *testing.T) {
	repo := newFakeCampaignRepo()
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:100", State: campaign.ItemStatePending},
		{IssueRef: "issue:101", DependsOn: []string{"issue:100"}, State: campaign.ItemStateBlocked},
	})
	s := New(Config{CampaignRepo: repo})

	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String()+"/items", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	w := httptest.NewRecorder()
	s.handleListCampaignItems(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var body struct {
		Items []campaignItemResponse `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(body.Items))
	}
	// depends_on is always a (possibly empty) array, never null.
	if body.Items[0].DependsOn == nil {
		t.Error("item[0].depends_on is nil, want []")
	}
}

func TestListCampaignItems_NotFound_404(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	id := uuid.New()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+id.String()+"/items", nil)
	req.SetPathValue("campaign_id", id.String())
	w := httptest.NewRecorder()
	s.handleListCampaignItems(w, withAuth(req))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_found" {
		t.Errorf("code = %q, want campaign_not_found", code)
	}
}

func TestListCampaignItems_BadUUID_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/bad/items", nil)
	req.SetPathValue("campaign_id", "bad")
	w := httptest.NewRecorder()
	s.handleListCampaignItems(w, withAuth(req))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

// TestGetCampaign_AccountOwnership pins the GET /v0/campaigns/{id}
// ownership check (ADR-057 / #1830), mirroring enforceAccount for runs:
// a cross-account campaign is 403 account_forbidden, a same-account one is
// allowed, and an untenanted campaign is allowed under any caller (the
// NULL-allow window).
func TestGetCampaign_AccountOwnership(t *testing.T) {
	repo := newFakeCampaignRepo()
	tenanted := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", nil)
	untenanted := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:100", nil)
	acctA, acctB := uuid.NewString(), uuid.NewString()
	repo.accounts[tenanted.ID] = acctA
	s := New(Config{CampaignRepo: repo})

	get := func(campaignID uuid.UUID, callerAcct string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+campaignID.String(), nil)
		req.SetPathValue("campaign_id", campaignID.String())
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity,
			Identity{Subject: "github:op", TokenID: "tok-1", AccountID: callerAcct}))
		w := httptest.NewRecorder()
		s.handleGetCampaign(w, req)
		return w
	}

	// Cross-account: refused 403 account_forbidden.
	if w := get(tenanted.ID, acctB); w.Code != http.StatusForbidden {
		t.Errorf("cross-account status = %d, want 403 (body=%s)", w.Code, w.Body.String())
	} else if code := decodeCampaignError(t, w); code != "account_forbidden" {
		t.Errorf("cross-account code = %q, want account_forbidden", code)
	}

	// Same account: allowed.
	if w := get(tenanted.ID, acctA); w.Code != http.StatusOK {
		t.Errorf("same-account status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}

	// Untenanted campaign: allowed under any (even cross-tenant) caller.
	if w := get(untenanted.ID, acctB); w.Code != http.StatusOK {
		t.Errorf("untenanted status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
}

// erroringAccountCampaignRepo fails the AccountGetter lookup so the
// degrade-to-untenanted-allow posture is testable.
type erroringAccountCampaignRepo struct{ *fakeCampaignRepo }

func (e erroringAccountCampaignRepo) GetCampaignAccountID(context.Context, uuid.UUID) (string, error) {
	return "", errInjected
}

// interfaceEmbeddedCampaignRepo wraps a fake behind the campaign.Repository
// INTERFACE rather than its concrete type. Before E44.11 / #2074 this
// narrowed the method set (interface embedding dropped the then-optional
// GetCampaignAccountID) and was the vehicle for the capability-absent
// degrade-to-allow branch. Now that Repository EMBEDS AccountGetter the
// wrapper narrows nothing: the method is part of the interface, so the call
// forwards to the wrapped fake and the ownership gate runs for real.
type interfaceEmbeddedCampaignRepo struct{ campaign.Repository }

// TestGetCampaign_AccountOwnership_LookupError_FailsClosed pins the
// security-critical fail-CLOSED posture (ADR-057 / #1830): an AccountGetter
// lookup ERROR must NOT disclose the already-resolved tenanted campaign to a
// cross-account caller. A transient DB failure on the account probe surfaces
// 503 service_unavailable (mirroring bearerAuth's mcp:run account resolution,
// "any lookup ERROR fails CLOSED with 503"), never a fall-open 200.
func TestGetCampaign_AccountOwnership_LookupError_FailsClosed(t *testing.T) {
	inner := newFakeCampaignRepo()
	c := inner.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", nil)
	inner.accounts[c.ID] = uuid.NewString() // tenanted, but the lookup errors before it's read

	s := New(Config{CampaignRepo: erroringAccountCampaignRepo{inner}})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String(), nil)
	req.SetPathValue("campaign_id", c.ID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity,
		Identity{Subject: "github:op", TokenID: "tok-1", AccountID: uuid.NewString()}))
	w := httptest.NewRecorder()
	s.handleGetCampaign(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("lookup_error: status = %d, want 503 (fail closed; body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "service_unavailable" {
		t.Errorf("lookup_error: code = %q, want service_unavailable", code)
	}
}

// TestGetCampaign_AccountOwnership_InterfaceEmbeddedRepo_FailsClosed is the
// INVERTED former TestGetCampaign_AccountOwnership_CapabilityAbsent, and is
// the regression pin for #2074 / #2082. It used to assert 200: an
// interface-embedded repo dropped the then-optional AccountGetter, so
// enforceCampaignAccount's `!ok` prelude skipped the gate entirely and handed
// a tenanted campaign to a caller from another account. That 200 WAS the
// exposure.
//
// With AccountGetter promoted to a REQUIRED campaign.Repository method the
// wrapper can no longer strip it — the call forwards to the wrapped
// *fakeCampaignRepo's override, which returns the seeded tenant account — so
// the request lands on the real cross-account ownership check and is refused
// 403 account_forbidden. (The ErrNotFound/lookup-error → 503 fail-closed path
// is pinned separately by
// TestGetCampaign_AccountOwnership_LookupError_FailsClosed.)
func TestGetCampaign_AccountOwnership_InterfaceEmbeddedRepo_FailsClosed(t *testing.T) {
	inner := newFakeCampaignRepo()
	c := inner.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", nil)
	inner.accounts[c.ID] = uuid.NewString() // tenanted — and now VISIBLE through the wrapper

	s := New(Config{CampaignRepo: interfaceEmbeddedCampaignRepo{inner}})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String(), nil)
	req.SetPathValue("campaign_id", c.ID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity,
		Identity{Subject: "github:op", TokenID: "tok-1", AccountID: uuid.NewString()}))
	w := httptest.NewRecorder()
	s.handleGetCampaign(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("interface_embedded: status = %d, want 403 (the old 200 was the #2074/#2082 exposure; body=%s)",
			w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "account_forbidden" {
		t.Errorf("interface_embedded: code = %q, want account_forbidden", code)
	}
}

// TestEnforceCampaignAccount_NilRepo_FailsClosed pins the guard that replaced
// the deleted `!ok` type-assertion prelude for an UNCONFIGURED repo: an
// unresolvable account must deny (503), never allow. handleGetCampaign rejects
// a nil repo earlier with campaign_repo_unconfigured, so this drives the helper
// directly — the point is that the branch is not an allow, since an allow is
// exactly the bypass shape #2074/#2082 closed.
func TestEnforceCampaignAccount_NilRepo_FailsClosed(t *testing.T) {
	s := New(Config{})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+uuid.NewString(), nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity,
		Identity{Subject: "github:op", TokenID: "tok-1", AccountID: uuid.NewString()}))
	w := httptest.NewRecorder()
	if ok := s.enforceCampaignAccount(w, req, uuid.New()); ok {
		t.Fatal("nil repo must NOT be allowed through the ownership gate")
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "service_unavailable" {
		t.Errorf("code = %q, want service_unavailable", code)
	}
}

// Compile-time assertion that campaign.Repository's method set includes
// GetCampaignAccountID (E44.11 / #2074). This is the done-means of the
// promotion: a future refactor pulling the method back off Repository into an
// optional capability must break the BUILD here rather than silently restore
// the skip-the-ownership-gate path.
var _ campaign.AccountGetter = campaign.Repository(nil)

func TestGetCampaignStatus_RollupAndNextAction(t *testing.T) {
	repo := newFakeCampaignRepo()
	// A GENUINELY-STUCK failed item (its dependency is unsatisfied, so it stays in
	// the Failed slice rather than diverting to Restartable) alongside an eligible
	// sibling: after #1838 the eligible sibling is dispatched FIRST (start_run) —
	// the stuck failure no longer suppresses actionable work — while the failed
	// item still surfaces in the rollup's Failed partition.
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:100", State: campaign.ItemStateFailed, DependsOn: []string{"issue:999"}},
		{IssueRef: "issue:101", State: campaign.ItemStatePending},
	})
	s := New(Config{CampaignRepo: repo})

	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String()+"/status", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var status struct {
		Rollup     campaignRollupPayload     `json:"rollup"`
		NextAction campaignNextActionPayload `json:"next_action"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &status)
	if len(status.Rollup.Failed) != 1 || status.Rollup.Failed[0] != "issue:100" {
		t.Errorf("rollup.Failed = %v, want [issue:100]", status.Rollup.Failed)
	}
	// The eligible sibling is dispatched first; the stuck failure is quarantined.
	if status.NextAction.Action != "start_run" || status.NextAction.IssueRef != "issue:101" {
		t.Errorf("next_action = %+v, want start_run issue:101", status.NextAction)
	}
}

func TestGetCampaignStatus_NotFound_404(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	id := uuid.New()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+id.String()+"/status", nil)
	req.SetPathValue("campaign_id", id.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_found" {
		t.Errorf("code = %q, want campaign_not_found", code)
	}
}

func TestGetCampaignStatus_NilRepo_503(t *testing.T) {
	s := New(Config{})
	id := uuid.New()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+id.String()+"/status", nil)
	req.SetPathValue("campaign_id", id.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

// --- list handler tests ---

func TestListCampaigns_PaginationAndEmpty(t *testing.T) {
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo})

	// Empty list first.
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns", nil)
	w := httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var empty struct {
		Items      []campaignResponse `json:"items"`
		NextCursor string             `json:"next_cursor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &empty)
	if len(empty.Items) != 0 || empty.NextCursor != "" {
		t.Errorf("empty list = %+v, want no items and no cursor", empty)
	}

	// Seed 3 campaigns; page size 2 -> a next_cursor, then the tail.
	for i := 0; i < 3; i++ {
		repo.seedCampaignWithItems("kuhlman-labs/fishhawk", fmt.Sprintf("issue:%d", i), nil)
	}
	req = httptest.NewRequest(http.MethodGet, "/v0/campaigns?limit=2", nil)
	w = httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	var page1 struct {
		Items      []campaignResponse `json:"items"`
		NextCursor string             `json:"next_cursor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page1)
	if len(page1.Items) != 2 {
		t.Fatalf("page1 items = %d, want 2", len(page1.Items))
	}
	if page1.NextCursor == "" {
		t.Fatal("page1 next_cursor empty, want a cursor")
	}

	req = httptest.NewRequest(http.MethodGet, "/v0/campaigns?limit=2&cursor="+page1.NextCursor, nil)
	w = httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	var page2 struct {
		Items      []campaignResponse `json:"items"`
		NextCursor string             `json:"next_cursor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page2)
	if len(page2.Items) != 1 {
		t.Fatalf("page2 items = %d, want 1 (the tail)", len(page2.Items))
	}
	if page2.NextCursor != "" {
		t.Errorf("page2 next_cursor = %q, want empty (end of list)", page2.NextCursor)
	}
}

// TestListCampaigns_AccountScope_PassesThrough pins the account-scope
// wire-up (ADR-057 / #1830): the handler hands the caller's
// Identity.AccountID to the repo via ListCampaignsFilter, and an
// untenanted caller passes "" (no constraint — the unchanged view).
func TestListCampaigns_AccountScope_PassesThrough(t *testing.T) {
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo})

	acct := uuid.NewString()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity,
		Identity{Subject: "github:op", TokenID: "tok-1", AccountID: acct}))
	w := httptest.NewRecorder()
	s.handleListCampaigns(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if repo.lastListFilter.AccountID != acct {
		t.Errorf("filter AccountID = %q, want %q", repo.lastListFilter.AccountID, acct)
	}

	// Untenanted caller (no AccountID on the identity): empty filter —
	// unnarrowed, per ListCampaignsFilter.AccountID's contract.
	req = httptest.NewRequest(http.MethodGet, "/v0/campaigns", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity,
		Identity{Subject: "github:op", TokenID: "tok-1"}))
	w = httptest.NewRecorder()
	s.handleListCampaigns(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if repo.lastListFilter.AccountID != "" {
		t.Errorf("untenanted filter AccountID = %q, want empty", repo.lastListFilter.AccountID)
	}
}

func TestListCampaigns_BadState_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns?state=bogus", nil)
	w := httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

func TestListCampaigns_BadCursor_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns?cursor=!!!notbase64", nil)
	w := httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if code := decodeCampaignError(t, w); code != "cursor_invalid" {
		t.Errorf("code = %q, want cursor_invalid", code)
	}
}

func TestListCampaigns_NilRepo_503(t *testing.T) {
	s := New(Config{})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns", nil)
	w := httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

// --- resume handler tests ---

// postResume POSTs to handleResumeCampaign with an operator identity (scope
// bypass via withAuth) for the given campaign id.
func postResume(t *testing.T, s *Server, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+id+"/resume", nil)
	req.SetPathValue("campaign_id", id)
	w := httptest.NewRecorder()
	s.handleResumeCampaign(w, withAuth(req))
	return w
}

// seedPausedCampaign seeds a campaign in StatePaused with one paused item
// carrying a PauseReason (the pause_campaign policy shape), plus a succeeded
// sibling so a later resume has work to continue.
func seedPausedCampaign(f *fakeCampaignRepo) (*campaign.Campaign, *campaign.Item) {
	paused := &campaign.Item{
		IssueRef:    "issue:200",
		State:       campaign.ItemStatePaused,
		PauseReason: &campaign.PauseReason{PageEvent: "campaign_gate_paged"},
	}
	c := f.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:201", State: campaign.ItemStateSucceeded},
		paused,
	})
	c.State = campaign.StatePaused
	c.PausePolicy = campaign.PausePolicyPauseCampaign
	return c, paused
}

// TestResumeCampaign_HappyPath asserts a paused campaign + paused item flip
// back to running on resume (the pause_campaign policy shape).
func TestResumeCampaign_HappyPath(t *testing.T) {
	repo := newFakeCampaignRepo()
	c, paused := seedPausedCampaign(repo)
	s := New(Config{CampaignRepo: repo})

	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var got campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.State != string(campaign.StateRunning) {
		t.Errorf("campaign state = %q, want running", got.State)
	}
	// The paused item is now running again.
	resumed := getItemByID(t, repo, c.ID, paused.ID)
	if resumed.State != campaign.ItemStateRunning {
		t.Errorf("item state = %q, want running", resumed.State)
	}
}

// TestResumeCampaign_PauseItemPolicy_ResumesItemOnly asserts the pause_item
// shape: the campaign was never paused (only the item), so resume leaves the
// campaign running and flips just the paused item — and is NOT a 409.
func TestResumeCampaign_PauseItemPolicy_ResumesItemOnly(t *testing.T) {
	repo := newFakeCampaignRepo()
	paused := &campaign.Item{IssueRef: "issue:300", State: campaign.ItemStatePaused}
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:301", State: campaign.ItemStateRunning},
		paused,
	})
	// pause_item leaves the campaign running (seedCampaignWithItems default).
	c.PausePolicy = campaign.PausePolicyPauseItem
	s := New(Config{CampaignRepo: repo})

	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var got campaignResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.State != string(campaign.StateRunning) {
		t.Errorf("campaign state = %q, want running (was never paused)", got.State)
	}
	if resumed := getItemByID(t, repo, c.ID, paused.ID); resumed.State != campaign.ItemStateRunning {
		t.Errorf("item state = %q, want running", resumed.State)
	}
}

// TestResumeCampaign_NotPaused_409 asserts a running campaign with no paused
// item has nothing to resume -> 409 campaign_not_paused.
func TestResumeCampaign_NotPaused_409(t *testing.T) {
	repo := newFakeCampaignRepo()
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:400", State: campaign.ItemStateRunning},
	})
	s := New(Config{CampaignRepo: repo})

	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_paused" {
		t.Errorf("code = %q, want campaign_not_paused", code)
	}
}

// TestResumeCampaign_NotFound_404 asserts an unknown campaign id -> 404.
func TestResumeCampaign_NotFound_404(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	w := postResume(t, s, uuid.New().String())
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_found" {
		t.Errorf("code = %q, want campaign_not_found", code)
	}
}

// TestResumeCampaign_BadUUID_400 asserts a malformed campaign id -> 400.
func TestResumeCampaign_BadUUID_400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})
	w := postResume(t, s, "not-a-uuid")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// TestResumeCampaign_RequireWriteScope_403 asserts a bearer token missing
// write:campaigns is rejected 403.
func TestResumeCampaign_RequireWriteScope_403(t *testing.T) {
	repo := newFakeCampaignRepo()
	c, _ := seedPausedCampaign(repo)
	s := New(Config{CampaignRepo: repo})
	id := Identity{Subject: "github:op", TokenID: "tok_no_campaigns", Scopes: []string{"write:runs"}}
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+c.ID.String()+"/resume", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleResumeCampaign(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "insufficient_scope" {
		t.Errorf("code = %q, want insufficient_scope", code)
	}
}

// TestResumeCampaign_NilRepo_503 asserts the nil-CampaignRepo guard fires
// BEFORE the write-scope check (so an unconfigured deploy answers 503).
func TestResumeCampaign_NilRepo_503(t *testing.T) {
	s := New(Config{})
	w := postResume(t, s, uuid.New().String())
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_repo_unconfigured" {
		t.Errorf("code = %q, want campaign_repo_unconfigured", code)
	}
}

// TestResumeCampaign_ItemTransitionError_500 asserts an item-transition
// failure surfaces a 500 (the defensive item-resume branch).
func TestResumeCampaign_ItemTransitionError_500(t *testing.T) {
	repo := newFakeCampaignRepo()
	c, _ := seedPausedCampaign(repo)
	repo.transItemErr = fmt.Errorf("boom")
	s := New(Config{CampaignRepo: repo})

	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
}

func getItemByID(t *testing.T, repo *fakeCampaignRepo, campaignID, itemID uuid.UUID) *campaign.Item {
	t.Helper()
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	for _, it := range items {
		if it.ID == itemID {
			return it
		}
	}
	t.Fatalf("item %s not found", itemID)
	return nil
}

// TestGetCampaignStatus_PausedRollupAndNextAction asserts a paused item lands
// in rollup.paused and drives the resume next_action (E25.7).
func TestGetCampaignStatus_PausedRollupAndNextAction(t *testing.T) {
	repo := newFakeCampaignRepo()
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:500", State: campaign.ItemStatePaused},
		{IssueRef: "issue:501", State: campaign.ItemStateSucceeded},
	})
	s := New(Config{CampaignRepo: repo})

	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String()+"/status", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var status struct {
		Rollup     campaignRollupPayload     `json:"rollup"`
		NextAction campaignNextActionPayload `json:"next_action"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &status)
	if len(status.Rollup.Paused) != 1 || status.Rollup.Paused[0] != "issue:500" {
		t.Errorf("rollup.Paused = %v, want [issue:500]", status.Rollup.Paused)
	}
	if status.NextAction.Action != "resume" || status.NextAction.IssueRef != "issue:500" {
		t.Errorf("next_action = %+v, want resume issue:500", status.NextAction)
	}
}

// TestCreateCampaign_PausePolicyRoundTrip is the binding-condition-2 guard:
// pause_policy survives request -> assembly -> persist -> response across the
// real Postgres boundary. POST with pause_policy=pause_item, then GET and
// assert it round-trips as pause_item (not silently defaulted to
// pause_campaign).
func TestCreateCampaign_PausePolicyRoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)

	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	gh := recordingInstallGitHubClient(t, 9911, &installRecorder{})
	s := New(Config{CampaignRepo: repo, GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","pause_policy":"pause_item"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	// The create response already carries the persisted policy.
	if created.PausePolicy != string(campaign.PausePolicyPauseItem) {
		t.Errorf("create response pause_policy = %q, want pause_item", created.PausePolicy)
	}

	// And it round-trips through a fresh GET (read from Postgres, not the
	// in-memory create result).
	getReq := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+created.ID.String(), nil)
	getReq.SetPathValue("campaign_id", created.ID.String())
	gw := httptest.NewRecorder()
	s.handleGetCampaign(gw, withAuth(getReq))
	if gw.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200 (body=%s)", gw.Code, gw.Body.String())
	}
	var got campaignResponse
	_ = json.Unmarshal(gw.Body.Bytes(), &got)
	if got.PausePolicy != string(campaign.PausePolicyPauseItem) {
		t.Errorf("GET pause_policy = %q, want pause_item (round-trip), got silently defaulted", got.PausePolicy)
	}
}

// TestCreateCampaign_BadPausePolicy_400 asserts an unrecognized pause_policy
// fails closed at the handler with a 400 rather than reaching the column CHECK.
func TestCreateCampaign_BadPausePolicy_400(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","pause_policy":"pause_everything"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// pagingGateActor is a campaigndriver.GateActor that forces the Paged outcome
// on the first running run it sees (a deterministic stand-in for a
// must_page_human reviewer_reject gate; the real autodrive reviewer_reject ->
// Paged path is covered by autodrive_test.go and driver_test.go). It pages
// exactly once so a re-tick after resume re-engages mechanically.
type pagingGateActor struct{ paged bool }

func (a *pagingGateActor) DriveRunGate(_ context.Context, _ *run.Run) (campaigndriver.GateActionOutcome, error) {
	if a.paged {
		return campaigndriver.GateActionOutcome{Note: "already paged"}, nil
	}
	a.paged = true
	return campaigndriver.GateActionOutcome{Paged: true, PageEvent: "campaign_gate_paged", Note: "must page human"}, nil
}

// recordingPageNotifier is a campaigndriver.Notifier that records the run ids
// it was asked to page, so the e2e can assert the page fired.
type recordingPageNotifier struct{ runs []uuid.UUID }

func (n *recordingPageNotifier) NotifyStatusUpdateForRun(_ context.Context, runID uuid.UUID) error {
	n.runs = append(n.runs, runID)
	return nil
}

// e2eRunStarter mints real run rows so the driver's terminal detection reads
// genuine persisted state, recording the run id per issue ref.
type e2eRunStarter struct {
	runs  run.Repository
	byRef map[string]uuid.UUID
}

func (s *e2eRunStarter) StartCampaignRun(ctx context.Context, item *campaign.Item, c *campaign.Campaign) (*run.Run, error) {
	ref := item.IssueRef
	r, err := s.runs.CreateRun(ctx, run.CreateRunParams{
		Repo:          c.Repo,
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerGitHubIssue,
		TriggerRef:    &ref,
	})
	if err != nil {
		return nil, err
	}
	s.byRef[ref] = r.ID
	return r, nil
}

// TestResumeCampaign_CrossBoundary_E2E is the done-means of #1446: over a real
// Postgres, the auto-driver pages a human at a run gate (pause_campaign
// policy), pausing the affected item AND the campaign and firing the page;
// the operator then POSTs /resume; and the next driver tick re-engages the
// campaign and the continuation proceeds. This crosses driver -> persistence
// -> notifier -> REST resume -> driver, where a per-layer unit would pass while
// the seam breaks (#618).
func TestResumeCampaign_CrossBoundary_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()

	campaigns := campaign.NewPostgresRepository(pool)
	runs := run.NewPostgresRepository(pool)
	auditRepo := audit.NewPostgresRepository(pool)

	// A single-issue campaign in state running with the item already running on
	// a non-terminal run — the gate the auto-driver will page.
	c, err := campaigns.CreateCampaign(ctx, campaign.CreateCampaignParams{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:1000",
		PausePolicy: campaign.PausePolicyPauseCampaign,
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	item, err := campaigns.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{
		CampaignID: c.ID, IssueRef: "issue:1",
	})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	if _, err := campaigns.TransitionCampaign(ctx, c.ID, campaign.StateRunning); err != nil {
		t.Fatalf("transition campaign to running: %v", err)
	}
	// Mint the item's run and link it; drive it to running (non-terminal) so the
	// driver hands it to the GateActor rather than settling it.
	starter := &e2eRunStarter{runs: runs, byRef: map[string]uuid.UUID{}}
	runRow, err := starter.StartCampaignRun(ctx, item, c)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	if _, err := campaigns.SetCampaignItemRun(ctx, item.ID, &runRow.ID); err != nil {
		t.Fatalf("link item run: %v", err)
	}
	if _, err := campaigns.TransitionCampaignItem(ctx, item.ID, campaign.ItemStateRunning); err != nil {
		t.Fatalf("transition item to running: %v", err)
	}
	if _, err := runs.TransitionRun(ctx, runRow.ID, run.StateRunning); err != nil {
		t.Fatalf("transition run to running: %v", err)
	}

	notifier := &recordingPageNotifier{}
	tk := &campaigndriver.Ticker{
		Campaigns:   campaigns,
		Runs:        runs,
		Starter:     starter,
		Audit:       auditRepo,
		GateActor:   &pagingGateActor{},
		Notifier:    notifier,
		MaxParallel: 4,
	}

	// --- tick 1: the gate is paged -> item paused, campaign paused, page fired ---
	tk.Tick(ctx)

	pausedItem := e2eGetItem(t, campaigns, c.ID, item.ID)
	if pausedItem.State != campaign.ItemStatePaused {
		t.Fatalf("after page: item = %s, want paused", pausedItem.State)
	}
	if pausedItem.PauseReason == nil || pausedItem.PauseReason.PageEvent != "campaign_gate_paged" {
		t.Errorf("after page: pause_reason = %+v, want campaign_gate_paged", pausedItem.PauseReason)
	}
	gotC, err := campaigns.GetCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("get campaign: %v", err)
	}
	if gotC.State != campaign.StatePaused {
		t.Fatalf("after page: campaign = %s, want paused (pause_campaign policy)", gotC.State)
	}
	if len(notifier.runs) != 1 || notifier.runs[0] != runRow.ID {
		t.Errorf("page notifier runs = %v, want [%s]", notifier.runs, runRow.ID)
	}
	assertCampaignPausedAudit(t, auditRepo, c.ID)

	// --- operator resumes via the REST handler ---
	s := New(Config{CampaignRepo: campaigns})
	rw := postResume(t, s, c.ID.String())
	if rw.Code != http.StatusOK {
		t.Fatalf("resume status = %d, want 200 (body=%s)", rw.Code, rw.Body.String())
	}
	resumedC, err := campaigns.GetCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("get campaign after resume: %v", err)
	}
	if resumedC.State != campaign.StateRunning {
		t.Fatalf("after resume: campaign = %s, want running", resumedC.State)
	}
	if it := e2eGetItem(t, campaigns, c.ID, item.ID); it.State != campaign.ItemStateRunning {
		t.Fatalf("after resume: item = %s, want running", it.State)
	}

	// --- tick 2: the run reaches terminal-succeeded; the driver re-engages and
	// the campaign continues to succeeded (the resumed item settles) ---
	if _, err := runs.TransitionRun(ctx, runRow.ID, run.StateSucceeded); err != nil {
		t.Fatalf("transition run to succeeded: %v", err)
	}
	tk.Tick(ctx)

	finalC, err := campaigns.GetCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("get campaign final: %v", err)
	}
	if finalC.State != campaign.StateSucceeded {
		t.Fatalf("after resume+tick: campaign = %s, want succeeded (continued)", finalC.State)
	}
}

func e2eGetItem(t *testing.T, repo campaign.Repository, campaignID, itemID uuid.UUID) *campaign.Item {
	t.Helper()
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	for _, it := range items {
		if it.ID == itemID {
			return it
		}
	}
	t.Fatalf("item %s not found", itemID)
	return nil
}

func assertCampaignPausedAudit(t *testing.T, au audit.Repository, campaignID uuid.UUID) {
	t.Helper()
	entries, err := au.ListGlobal(context.Background())
	if err != nil {
		t.Fatalf("list global audit: %v", err)
	}
	for _, e := range entries {
		if e.Category == "campaign_paused" && strings.Contains(string(e.Payload), campaignID.String()) {
			return
		}
	}
	t.Fatalf("no campaign_paused audit entry found for campaign %s", campaignID)
}

// TestResumeCampaign_GetError_500 asserts a GetCampaign error (not
// ErrNotFound) surfaces a 500 — the campaign-load defensive branch.
func TestResumeCampaign_GetError_500(t *testing.T) {
	repo := newFakeCampaignRepo()
	repo.getErr = fmt.Errorf("db down")
	s := New(Config{CampaignRepo: repo})
	w := postResume(t, s, uuid.New().String())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
}

// TestResumeCampaign_ListItemsError_500 asserts a ListCampaignItemsForCampaign
// error surfaces a 500 — the items-load defensive branch.
func TestResumeCampaign_ListItemsError_500(t *testing.T) {
	repo := newFakeCampaignRepo()
	c, _ := seedPausedCampaign(repo)
	repo.itemsErr = fmt.Errorf("db down")
	s := New(Config{CampaignRepo: repo})
	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
}

// TestResumeCampaign_CampaignTransitionInvalid_409 asserts an
// InvalidTransitionError from the campaign transition surfaces 409
// invalid_transition (the concurrent-change defensive branch).
func TestResumeCampaign_CampaignTransitionInvalid_409(t *testing.T) {
	repo := newFakeCampaignRepo()
	c, _ := seedPausedCampaign(repo)
	repo.transCmpErr = campaign.InvalidTransitionError{Kind: "campaign", From: "paused", To: "running"}
	s := New(Config{CampaignRepo: repo})
	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "invalid_transition" {
		t.Errorf("code = %q, want invalid_transition", code)
	}
}

// TestResumeCampaign_CampaignTransitionError_500 asserts a non-transition
// error from the campaign transition surfaces a 500.
func TestResumeCampaign_CampaignTransitionError_500(t *testing.T) {
	repo := newFakeCampaignRepo()
	c, _ := seedPausedCampaign(repo)
	repo.transCmpErr = fmt.Errorf("db down")
	s := New(Config{CampaignRepo: repo})
	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
}

// TestResumeCampaign_ItemTransitionInvalid_409 asserts an
// InvalidTransitionError from the item transition surfaces 409
// invalid_transition.
func TestResumeCampaign_ItemTransitionInvalid_409(t *testing.T) {
	repo := newFakeCampaignRepo()
	c, _ := seedPausedCampaign(repo)
	repo.transItemErr = campaign.InvalidTransitionError{Kind: "campaign_item", From: "paused", To: "running"}
	s := New(Config{CampaignRepo: repo})
	w := postResume(t, s, c.ID.String())
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "invalid_transition" {
		t.Errorf("code = %q, want invalid_transition", code)
	}
}

// --- start campaign item run (E26.2 / #1481) ---

// campaignAuditRecorder records AppendGlobalChained calls so the start +
// reconcile tests can assert the campaign_issue_started / _settled / _advanced
// markers land (and, for idempotency, that a re-poll emits none).
type campaignAuditRecorder struct {
	audit.BaseFake
	mu      sync.Mutex
	entries []audit.GlobalChainAppendParams
}

func (a *campaignAuditRecorder) AppendGlobalChained(_ context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, p)
	return &audit.Entry{ID: uuid.New(), Category: p.Category, Payload: p.Payload}, nil
}

func (a *campaignAuditRecorder) count(category string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, e := range a.entries {
		if e.Category == category {
			n++
		}
	}
	return n
}

// cItem builds a campaign item fixture in the given state with the given deps.
func cItem(ref string, deps []string, state campaign.ItemState) *campaign.Item {
	return &campaign.Item{IssueRef: ref, DependsOn: deps, State: state}
}

// newCampaignStartServer wires a Server with the fake campaign repo plus a run
// repo, a recording audit repo, and a GitHub stub serving the installation +
// gatedSpecYAML so StartRunForCampaignIssue → CreateRunForTrigger actually mints
// a run end-to-end.
func newCampaignStartServer(t *testing.T, crepo *fakeCampaignRepo) (*Server, *fakeRepo, *campaignAuditRecorder) {
	t.Helper()
	rrepo := newFakeRepo()
	aud := &campaignAuditRecorder{}
	fake := newFakeGitHubForRuns(gatedSpecYAML)
	ghSrv := fake.server(t)
	gh := &githubclient.Client{
		BaseURL: ghSrv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: gh})
	return s, rrepo, aud
}

// postStartItemRun POSTs a start body to handleStartCampaignItemRun with an
// operator identity (scope bypass), then joins the detached campaign_started
// board sweep (#5266) so no sweep goroutine outlives the call and races a
// later test's seam swap.
func postStartItemRun(t *testing.T, s *Server, campaignID uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := postStartItemRunUnjoined(t, s, campaignID, body)
	s.waitCampaignBoardSweeps()
	return w
}

// postStartItemRunUnjoined is postStartItemRun WITHOUT the board-sweep join,
// for the test that proves the start returns while the sweep is still
// blocked. That test must join the sweep itself before it ends.
func postStartItemRunUnjoined(t *testing.T, s *Server, campaignID uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+campaignID.String()+"/runs", strings.NewReader(body))
	req.SetPathValue("campaign_id", campaignID.String())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.handleStartCampaignItemRun(w, withAuth(req))
	return w
}

type startItemRunBody struct {
	Run                  runResponse                   `json:"run"`
	Item                 campaignItemResponse          `json:"item"`
	RunnerKindResolution *campaignRunnerKindResolution `json:"runner_kind_resolution"`
}

type campaignStatusBody struct {
	Campaign   campaignResponse          `json:"campaign"`
	Items      []campaignItemResponse    `json:"items"`
	Rollup     campaignRollupPayload     `json:"rollup"`
	NextAction campaignNextActionPayload `json:"next_action"`
}

// getCampaignStatusBody GETs /status with an operator identity and decodes the
// rollup body.
func getCampaignStatusBody(t *testing.T, s *Server, campaignID uuid.UUID) campaignStatusBody {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+campaignID.String()+"/status", nil)
	req.SetPathValue("campaign_id", campaignID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var st campaignStatusBody
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v (body=%s)", err, w.Body.String())
	}
	return st
}

// TestStartCampaignItemRun_Eligible_CrossBoundary_E2E is the headline
// cross-layer done-means: a request for an eligible item crosses HTTP → DAG gate
// → StartRunForCampaignIssue → CreateRunForTrigger → run, links the item, moves
// it to running, and advances a pending campaign to running — asserting the run
// carries runner_kind=local so the local loop drives it.
func TestStartCampaignItemRun_Eligible_CrossBoundary_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Run.RunnerKind != "local" {
		t.Errorf("run runner_kind = %q, want local", body.Run.RunnerKind)
	}
	if body.Run.TriggerSource != "github_issue" || body.Run.TriggerRef == nil || *body.Run.TriggerRef != "issue:100" {
		t.Errorf("run trigger = %s/%v, want github_issue/issue:100", body.Run.TriggerSource, body.Run.TriggerRef)
	}
	if body.Item.State != string(campaign.ItemStateRunning) {
		t.Errorf("item state = %q, want running", body.Item.State)
	}
	if body.Item.RunID == nil || *body.Item.RunID != body.Run.ID {
		t.Errorf("item run_id = %v, want linked to %s", body.Item.RunID, body.Run.ID)
	}
	// The pending campaign advanced to running on its first dispatch.
	if got := crepo.campaigns[c.ID].State; got != campaign.StateRunning {
		t.Errorf("campaign state = %q, want running after first dispatch", got)
	}
	if n := aud.count("campaign_issue_started"); n != 1 {
		t.Errorf("campaign_issue_started count = %d, want 1", n)
	}
	if n := aud.count("campaign_advanced"); n != 1 {
		t.Errorf("campaign_advanced count = %d, want 1 (pending→running)", n)
	}
}

// TestStartCampaignItemRun_BindsWorkingDirOnMintedRun is the E1 cross-boundary
// done-means for E48.69 / #2498: a POST carrying an absolute working_dir crosses
// HTTP → StartRunForCampaignIssue → CreateRunForTrigger to a genuinely minted
// run, and BOTH the 201 body's run.working_dir AND the re-read persisted run row
// carry the value. Reading the persisted row (not just the response) is the
// automated form of the issue's control-pair check and the #1169 done-means
// no-op-touch guard: a comment-only touch of campaigns.go/runs.go fails here.
//
// Counterfactual: drop `WorkingDir: req.WorkingDir` from the params struct in
// handleStartCampaignItemRun (or `WorkingDir: p.WorkingDir` in
// StartRunForCampaignIssue) → the minted run carries "" → RED on both the body
// and the persisted-row assertions.
func TestStartCampaignItemRun_BindsWorkingDirOnMintedRun(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	wd := t.TempDir() // absolute
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local","working_dir":`+strconv.Quote(wd)+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Run.WorkingDir != wd {
		t.Errorf("201 body run.working_dir = %q, want the bound %q", body.Run.WorkingDir, wd)
	}
	// Re-read the persisted run row so the assertion is on committed state.
	persisted, ok := rrepo.runs[body.Run.ID]
	if !ok {
		t.Fatalf("run %s was not persisted", body.Run.ID)
	}
	if persisted.WorkingDir != wd {
		t.Errorf("persisted run working_dir = %q, want the bound %q", persisted.WorkingDir, wd)
	}
}

// twoIndependentDAG is a two-item fixture whose items BOTH sit in wave 0 (no
// edges), so a single campaign can mint TWO item runs without waiting on a
// dependency — the shape the #2527 done-means needs.
func twoIndependentDAG() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 100, Title: "first"}, {Number: 101, Title: "second"}},
	}
}

// TestStartCampaignItemRun_InheritsCampaignWorkingDir_E2E is the #2527
// done-means, verbatim: "minting two item runs from one campaign and asserting
// both rows carry the value with no per-item parameter passed."
//
// NOTHING is seeded. The value starts as a REQUEST FIELD on POST /v0/campaigns,
// crosses the create handler → campaign.Assemble → assembly.WorkingDir →
// campaign.Persist → CreateCampaignParams → the REAL Postgres adapter and its
// hand-edited sqlc column list, is read back by the item-run handler through
// GetCampaign, resolved by the inheritance ladder, and must land on BOTH minted
// run rows — re-read from the run repository, not merely echoed in the 201
// bodies. Splitting this at the persistence boundary (create-but-mint-nothing +
// seed-an-already-bound-row) would assert the ladder while assuming away the
// half most likely to break, so this one test spans the whole path.
//
// Counterfactual: drop `assembly.WorkingDir = req.WorkingDir` in
// handleCreateCampaign, or `WorkingDir: a.WorkingDir` in campaign.Persist, or
// `WorkingDir: p.WorkingDir` in the Postgres adapter, or the `case
// c.WorkingDir != "":` inherit rung, or `WorkingDir` from the createCampaign
// INSERT column list → the binding is lost somewhere on that path and both
// persisted-row assertions go RED.
func TestStartCampaignItemRun_InheritsCampaignWorkingDir_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	crepo := campaign.NewPostgresRepository(pool)
	registerEpicProvider(t, &fakeEpicProvider{result: twoIndependentDAG()})

	// A REAL Postgres run repository too, so the minted run rows are read back
	// from the database the campaign item links to (and the campaign_items.run_id
	// FK is satisfied) — the persistence half this test exists to cover.
	rrepo := run.NewPostgresRepository(pool)
	fake := newFakeGitHubForRuns(gatedSpecYAML)
	ghSrv := fake.server(t)
	gh := &githubclient.Client{
		BaseURL: ghSrv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: &campaignAuditRecorder{}, GitHub: gh})

	// 1. Bind the checkout ONCE, at campaign create.
	wd := t.TempDir() // absolute
	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","working_dir":`+strconv.Quote(wd)+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create campaign status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	// The 201 body echoes the binding...
	if created.WorkingDir != wd {
		t.Errorf("201 body campaign.working_dir = %q, want %q", created.WorkingDir, wd)
	}
	// ...and it genuinely PERSISTED (read back through the real repository, so a
	// handler that only echoed the request field fails here).
	persistedCampaign, err := crepo.GetCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("re-read campaign: %v", err)
	}
	if persistedCampaign.WorkingDir != wd {
		t.Fatalf("persisted campaign working_dir = %q, want %q", persistedCampaign.WorkingDir, wd)
	}

	// 2. Mint TWO item runs passing NO per-item working_dir.
	runIDs := make([]uuid.UUID, 0, 2)
	for _, ref := range []string{"issue:100", "issue:101"} {
		rw := postStartItemRun(t, s, created.ID,
			`{"issue_ref":`+strconv.Quote(ref)+`,"workflow_id":"feature_change","runner_kind":"local"}`)
		if rw.Code != http.StatusCreated {
			t.Fatalf("start item run %s status = %d, want 201 (body=%s)", ref, rw.Code, rw.Body.String())
		}
		var body startItemRunBody
		if err := json.Unmarshal(rw.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode item-run body for %s: %v", ref, err)
		}
		runIDs = append(runIDs, body.Run.ID)
	}
	if len(runIDs) != 2 {
		t.Fatalf("minted %d runs, want 2", len(runIDs))
	}

	// 3. BOTH persisted run rows carry the campaign's binding.
	for i, rid := range runIDs {
		persisted, err := rrepo.GetRun(context.Background(), rid)
		if err != nil {
			t.Fatalf("re-read run %d (%s): %v", i, rid, err)
		}
		if persisted.WorkingDir != wd {
			t.Errorf("persisted run %d working_dir = %q, want the campaign binding %q (no per-item value was passed)",
				i, persisted.WorkingDir, wd)
		}
	}
}

// TestCreateCampaign_PersistsAndEchoesWorkingDir pins the create half on its own
// (branch coverage beside the E2E above): a POST with an absolute working_dir
// persists it on the campaign row and echoes it in the 201 body, and a campaign
// created WITHOUT one carries no working_dir key at all (the omitempty
// unbound-default convention).
func TestCreateCampaign_PersistsAndEchoesWorkingDir(t *testing.T) {
	crepo := newFakeCampaignRepo()
	registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
	gh := recordingInstallGitHubClient(t, 7788, &installRecorder{})
	s := New(Config{CampaignRepo: crepo, GitHub: gh})

	wd := t.TempDir()
	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","working_dir":`+strconv.Quote(wd)+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	if created.WorkingDir != wd {
		t.Errorf("201 body working_dir = %q, want %q", created.WorkingDir, wd)
	}
	if got := crepo.campaigns[created.ID].WorkingDir; got != wd {
		t.Errorf("persisted campaign working_dir = %q, want %q", got, wd)
	}

	// An unbound campaign carries NO working_dir key (not an empty string).
	w2 := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w2.Code != http.StatusCreated {
		t.Fatalf("unbound create status = %d, want 201 (body=%s)", w2.Code, w2.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode unbound campaign: %v", err)
	}
	if _, present := raw["working_dir"]; present {
		t.Errorf("unbound campaign body carries a working_dir key: %s", w2.Body.String())
	}
}

// TestCreateCampaign_RelativeWorkingDir_Rejected is counterfactual C1: the
// create-handler absolute-path guard. A relative binding would be inherited by
// every item run and resolve against the daemon host's cwd, so it is refused 400
// validation_failed naming the field — and, because the control's real effect is
// COMMITTED STATE, the test also asserts NO campaign row was created and the
// forge was never queried (the guard fires before the epic-children round-trip).
//
// Counterfactual: delete the `!filepath.IsAbs(req.WorkingDir)` guard in
// handleCreateCampaign → the request proceeds to assemble and persist → RED on
// the status, the code, and the no-campaign-created assertion.
func TestCreateCampaign_RelativeWorkingDir_Rejected(t *testing.T) {
	crepo := newFakeCampaignRepo()
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	gh := recordingInstallGitHubClient(t, 7788, &installRecorder{})
	s := New(Config{CampaignRepo: crepo, GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","working_dir":"./sub"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if details["field"] != "working_dir" {
		t.Errorf("details.field = %v, want working_dir", details["field"])
	}
	// State after the call: nothing was created and no forge work was done.
	if n := len(crepo.campaigns); n != 0 {
		t.Errorf("campaigns created = %d, want 0 (the guard must refuse before persisting)", n)
	}
	if fp.called {
		t.Error("the epic-children query ran; the guard must refuse before any forge round-trip")
	}
}

// TestStartCampaignItemRun_RelativeCampaignBinding_Refused is counterfactual C2:
// INHERITED-binding re-validation. The campaign row is seeded with a RELATIVE
// working_dir DIRECTLY through the fake repo — BY CONSTRUCTION, bypassing the
// create-time guard — so the fixture cannot fail as "setup rejected" from the
// control under test. This is the different-door case the re-validation exists
// for: a value that never passed the create guard (a direct DB write, a row
// predating it) must still be refused at mint time rather than trusted.
//
// Counterfactual: delete the `!filepath.IsAbs(c.WorkingDir)` check in the
// inherit rung → the relative path flows to StartRunForCampaignIssue, a run is
// minted carrying it, and the item leaves pending → RED on the status, the code,
// and both committed-state assertions.
func TestStartCampaignItemRun_RelativeCampaignBinding_Refused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	// Seed the bad binding by construction — never through the create handler.
	c.WorkingDir = "./relative-checkout"

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if details["field"] != "working_dir" {
		t.Errorf("details.field = %v, want working_dir", details["field"])
	}
	// Committed state after the refusal: no run minted, item untouched.
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0", n)
	}
	items := crepo.itemsByCmp[c.ID]
	if len(items) != 1 || items[0].State != campaign.ItemStatePending || items[0].RunID != nil {
		t.Errorf("item = %+v, want still pending with a nil run_id", items[0])
	}
}

// TestStartCampaignItemRun_LocalUnboundCampaign_Refused is counterfactual C3:
// rung 3, #2498's "a local item needs a resolvable checkout" refusal relocated
// server-side. A campaign with NO binding plus an item run with no working_dir
// leaves the local run with no checkout to execute in, so it is refused 400
// working_dir_required — a DISTINCT code the MCP tool maps to the two remedies.
// Because a control that fires must leave no committed state, the test reads
// state after the call.
//
// Counterfactual: delete the `case req.RunnerKind == string(run.RunnerKindLocal):`
// rung → an unbound local run is minted and the item goes running → RED on the
// status, the code, and both state assertions.
func TestStartCampaignItemRun_LocalUnboundCampaign_Refused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	// No campaign binding, and the POST below passes no per-item value. Cleared
	// explicitly: the seeder binds one by default (#2527's normal shape).
	c.WorkingDir = ""

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "working_dir_required" {
		t.Errorf("code = %q, want working_dir_required", code)
	}
	if details["field"] != "working_dir" {
		t.Errorf("details.field = %v, want working_dir", details["field"])
	}
	// Committed state after the refusal: nothing minted, item untouched.
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0", n)
	}
	items := crepo.itemsByCmp[c.ID]
	if len(items) != 1 || items[0].State != campaign.ItemStatePending || items[0].RunID != nil {
		t.Errorf("item = %+v, want still pending with a nil run_id", items[0])
	}
}

// TestStartCampaignItemRun_UnboundCampaign_NonLocal_Allowed pins the rung-3
// guard's NARROWNESS: the refusal is keyed to runner_kind local. A
// github_actions item has no local checkout at all, so an unbound campaign must
// still mint it — the run is simply unbound, exactly as before #2527.
func TestStartCampaignItemRun_UnboundCampaign_NonLocal_Allowed(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.WorkingDir = "" // unbound, so the run has nothing to inherit

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	persisted, ok := rrepo.runs[body.Run.ID]
	if !ok {
		t.Fatalf("run %s was not persisted", body.Run.ID)
	}
	if persisted.WorkingDir != "" {
		t.Errorf("persisted run working_dir = %q, want \"\" (unbound campaign, non-local item)", persisted.WorkingDir)
	}
}

// TestStartCampaignItemRun_ExplicitWorkingDirOverridesCampaignBinding pins the
// operator-ratified conflict policy: an explicit per-item working_dir that
// DIFFERS from the campaign binding is ACCEPTED as a deliberate override, not
// refused the way resolveWorkingDirForRun refuses a conflict against a RUN
// binding. The resolution that actually applied is asserted on the PERSISTED run
// row — so it is observable from the minted row rather than inferred, and a
// later silent flip to refusal (or to letting the campaign binding win) turns
// this RED.
func TestStartCampaignItemRun_ExplicitWorkingDirOverridesCampaignBinding(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	bound := t.TempDir()
	c.WorkingDir = bound

	override := t.TempDir() // a DIFFERENT absolute checkout
	if override == bound {
		t.Fatal("fixture: the override and the binding must differ")
	}
	w := postStartItemRun(t, s, c.ID,
		`{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local","working_dir":`+strconv.Quote(override)+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — a conflicting per-item value is a deliberate override, not a refusal (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	persisted, ok := rrepo.runs[body.Run.ID]
	if !ok {
		t.Fatalf("run %s was not persisted", body.Run.ID)
	}
	if persisted.WorkingDir != override {
		t.Errorf("persisted run working_dir = %q, want the override %q (not the campaign binding %q)",
			persisted.WorkingDir, override, bound)
	}
}

// TestStartCampaignItemRun_RelativeWorkingDir_Rejected is the M4 REST refusal
// (E48.69 / #2498): a POST with a relative working_dir returns 400
// validation_failed naming the field. Because this control's real effect is
// COMMITTED STATE (a fired-then-rolled-back guard would return a byte-identical
// error), the test reads state AFTER the call: no run row was minted and the
// campaign item is still pending with a nil run_id.
//
// Counterfactual: delete the `!filepath.IsAbs` guard in handleStartCampaignItemRun
// → the relative value flows to StartRunForCampaignIssue, a run is minted and the
// item is linked → RED on the state assertions (a run row appears, the item
// leaves pending).
func TestStartCampaignItemRun_RelativeWorkingDir_Rejected(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local","working_dir":"./sub"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error body: %v (body=%s)", err, w.Body.String())
	}
	if env.Error.Code != "validation_failed" {
		t.Errorf("error code = %q, want validation_failed", env.Error.Code)
	}
	if env.Error.Details["field"] != "working_dir" {
		t.Errorf("error details.field = %v, want working_dir", env.Error.Details["field"])
	}
	// Committed-state reads: no run minted, item still pending, nil run_id.
	if len(rrepo.runs) != 0 {
		t.Errorf("a run was minted despite the 400: %d run rows", len(rrepo.runs))
	}
	items, err := crepo.ListCampaignItemsForCampaign(context.Background(), c.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	for _, it := range items {
		if it.IssueRef != "issue:100" {
			continue
		}
		if it.State != campaign.ItemStatePending {
			t.Errorf("item state = %q, want still pending after the refusal", it.State)
		}
		if it.RunID != nil {
			t.Errorf("item run_id = %v, want nil (no run linked) after the refusal", it.RunID)
		}
	}
}

// --- campaign runner_kind ladder (#4485) ---

// startedAuditPayload returns the decoded payload of the single
// campaign_issue_started entry the recorder holds.
func startedAuditPayload(t *testing.T, aud *campaignAuditRecorder) map[string]any {
	t.Helper()
	aud.mu.Lock()
	defer aud.mu.Unlock()
	var found []map[string]any
	for _, e := range aud.entries {
		if e.Category != categoryCampaignIssueStarted {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			t.Fatalf("decode campaign_issue_started payload: %v", err)
		}
		found = append(found, m)
	}
	if len(found) != 1 {
		t.Fatalf("campaign_issue_started entries = %d, want 1", len(found))
	}
	return found[0]
}

// decodeStartItemRun asserts a 201 and decodes the item-run body.
func decodeStartItemRun(t *testing.T, w *httptest.ResponseRecorder) startItemRunBody {
	t.Helper()
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v (body=%s)", err, w.Body.String())
	}
	return body
}

// assertRunnerKindResolution checks the 201 body's runner_kind_resolution.
func assertRunnerKindResolution(t *testing.T, body startItemRunBody, wantKind, wantSource string) {
	t.Helper()
	if body.RunnerKindResolution == nil {
		t.Fatalf("201 body carries no runner_kind_resolution, want {%s, %s}", wantKind, wantSource)
	}
	if got := *body.RunnerKindResolution; got.RunnerKind != wantKind || got.Source != wantSource {
		t.Errorf("runner_kind_resolution = %+v, want {runner_kind:%s source:%s}", got, wantKind, wantSource)
	}
}

// TestCreateCampaign_PersistsAndEchoesRunnerKind pins the create half: a POST
// with runner_kind local persists it on the campaign row and echoes it in the
// 201 body, and a campaign created WITHOUT one carries no runner_kind key.
func TestCreateCampaign_PersistsAndEchoesRunnerKind(t *testing.T) {
	crepo := newFakeCampaignRepo()
	registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
	gh := recordingInstallGitHubClient(t, 7788, &installRecorder{})
	s := New(Config{CampaignRepo: crepo, GitHub: gh})

	w := postCampaign(t, s, `{"repo":"acme/widgets","epic_ref":"issue:99","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	if created.RunnerKind != "local" {
		t.Errorf("201 body runner_kind = %q, want local", created.RunnerKind)
	}
	if got := crepo.campaigns[created.ID].RunnerKind; got != "local" {
		t.Errorf("persisted campaign runner_kind = %q, want local", got)
	}

	w2 := postCampaign(t, s, `{"repo":"acme/widgets","epic_ref":"issue:99"}`)
	if w2.Code != http.StatusCreated {
		t.Fatalf("unrecorded create status = %d, want 201 (body=%s)", w2.Code, w2.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode unrecorded campaign: %v", err)
	}
	if _, present := raw["runner_kind"]; present {
		t.Errorf("unrecorded campaign body carries a runner_kind key: %s", w2.Body.String())
	}
}

// TestCreateCampaign_InvalidRunnerKind_Rejected: the create-time runner_kind
// guard refuses an unknown kind 400 validation_failed naming the field, before
// any forge round-trip, and persists no campaign (committed state is read).
//
// Counterfactual: delete the guard → the otherwise-valid create persists the
// bogus kind and answers 201 → RED on the status and the zero-campaigns read.
func TestCreateCampaign_InvalidRunnerKind_Rejected(t *testing.T) {
	crepo := newFakeCampaignRepo()
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	gh := recordingInstallGitHubClient(t, 7788, &installRecorder{})
	s := New(Config{CampaignRepo: crepo, GitHub: gh})

	w := postCampaign(t, s, `{"repo":"acme/widgets","epic_ref":"issue:99","runner_kind":"kubernetes"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if details["field"] != "runner_kind" || details["got"] != "kubernetes" {
		t.Errorf("details = %v, want field runner_kind, got kubernetes", details)
	}
	if !strings.Contains(w.Body.String(), validRunnerKindsMessage) {
		t.Errorf("message does not render validRunnerKindsMessage %q: %s", validRunnerKindsMessage, w.Body.String())
	}
	if n := len(crepo.campaigns); n != 0 {
		t.Errorf("campaigns created = %d, want 0 (the guard must refuse before persisting)", n)
	}
	if fp.called {
		t.Error("the epic-children query ran; the guard must refuse before any forge round-trip")
	}
}

// TestStartCampaignItemRun_LocalBoundCampaign_OmittedRunnerKind_MintsLocal is
// the #4485 done-means: a campaign bound to a working_dir but with NO recorded
// runner_kind (every pre-#4485 campaign), item started with runner_kind
// omitted, mints a LOCAL run — asserted on the PERSISTED run row — and states
// why in the 201 body and the campaign_issue_started audit payload.
//
// Counterfactual: make the working_dir fallback rung return github_actions →
// the persisted run is github_actions → RED.
func TestStartCampaignItemRun_LocalBoundCampaign_OmittedRunnerKind_MintsLocal(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("acme/widgets", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.RunnerKind = ""
	c.WorkingDir = t.TempDir()

	body := decodeStartItemRun(t, postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`))
	persisted, ok := rrepo.runs[body.Run.ID]
	if !ok {
		t.Fatalf("run %s was not persisted", body.Run.ID)
	}
	if persisted.RunnerKind != run.RunnerKindLocal {
		t.Errorf("persisted run runner_kind = %q, want local (the campaign binds a working_dir)", persisted.RunnerKind)
	}
	if persisted.WorkingDir != c.WorkingDir {
		t.Errorf("persisted run working_dir = %q, want the campaign binding %q", persisted.WorkingDir, c.WorkingDir)
	}
	assertRunnerKindResolution(t, body, run.RunnerKindLocal, runnerKindSourceCampaignWorkingDir)
	payload := startedAuditPayload(t, aud)
	if payload["runner_kind"] != run.RunnerKindLocal || payload["runner_kind_source"] != runnerKindSourceCampaignWorkingDir {
		t.Errorf("campaign_issue_started payload runner_kind/source = %v/%v, want local/campaign_working_dir",
			payload["runner_kind"], payload["runner_kind_source"])
	}
}

// TestStartCampaignItemRun_InheritsCampaignRunnerKind_NoBinding isolates the
// recorded-kind inherit rung: the campaign records local with NO working_dir
// binding (so the fallback rung cannot mask it) and the item passes a per-item
// working_dir with runner_kind omitted.
//
// Counterfactual: make the inherit rung return github_actions → RED.
func TestStartCampaignItemRun_InheritsCampaignRunnerKind_NoBinding(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("acme/widgets", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.RunnerKind = run.RunnerKindLocal
	c.WorkingDir = ""

	wd := t.TempDir()
	body := decodeStartItemRun(t, postStartItemRun(t, s, c.ID,
		`{"issue_ref":"issue:100","workflow_id":"feature_change","working_dir":`+strconv.Quote(wd)+`}`))
	persisted, ok := rrepo.runs[body.Run.ID]
	if !ok {
		t.Fatalf("run %s was not persisted", body.Run.ID)
	}
	if persisted.RunnerKind != run.RunnerKindLocal {
		t.Errorf("persisted run runner_kind = %q, want local (inherited from the campaign)", persisted.RunnerKind)
	}
	assertRunnerKindResolution(t, body, run.RunnerKindLocal, runnerKindSourceCampaign)
}

// TestStartCampaignItemRun_CampaignRecordedGitHubActions_BeatsWorkingDirFallback
// pins rung ORDER: a recorded github_actions beats the working_dir fallback.
func TestStartCampaignItemRun_CampaignRecordedGitHubActions_BeatsWorkingDirFallback(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("acme/widgets", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.RunnerKind = run.RunnerKindGitHubActions
	c.WorkingDir = t.TempDir()

	body := decodeStartItemRun(t, postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`))
	if got := rrepo.runs[body.Run.ID].RunnerKind; got != run.RunnerKindGitHubActions {
		t.Errorf("persisted run runner_kind = %q, want github_actions (recorded on the campaign)", got)
	}
	assertRunnerKindResolution(t, body, run.RunnerKindGitHubActions, runnerKindSourceCampaign)
}

// TestStartCampaignItemRun_ExplicitRunnerKindOverridesCampaign: an explicit
// per-item value wins over the campaign's recorded kind and is what the run row
// records.
func TestStartCampaignItemRun_ExplicitRunnerKindOverridesCampaign(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("acme/widgets", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.RunnerKind = run.RunnerKindLocal
	c.WorkingDir = t.TempDir()

	body := decodeStartItemRun(t, postStartItemRun(t, s, c.ID,
		`{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"github_actions"}`))
	if got := rrepo.runs[body.Run.ID].RunnerKind; got != run.RunnerKindGitHubActions {
		t.Errorf("persisted run runner_kind = %q, want github_actions (the per-item override)", got)
	}
	assertRunnerKindResolution(t, body, run.RunnerKindGitHubActions, runnerKindSourceExplicit)
}

// TestStartCampaignItemRun_UnboundLegacyCampaign_DefaultsGitHubActions: with
// neither a recorded kind nor a binding, the unchanged github_actions default
// applies and is named as such.
func TestStartCampaignItemRun_UnboundLegacyCampaign_DefaultsGitHubActions(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("acme/widgets", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.RunnerKind = ""
	c.WorkingDir = ""

	body := decodeStartItemRun(t, postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`))
	if got := rrepo.runs[body.Run.ID].RunnerKind; got != run.RunnerKindGitHubActions {
		t.Errorf("persisted run runner_kind = %q, want github_actions (the default)", got)
	}
	assertRunnerKindResolution(t, body, run.RunnerKindGitHubActions, runnerKindSourceDefault)
	if p := startedAuditPayload(t, aud); p["runner_kind_source"] != runnerKindSourceDefault {
		t.Errorf("campaign_issue_started runner_kind_source = %v, want default", p["runner_kind_source"])
	}
}

// TestStartCampaignItemRun_InvalidCampaignRunnerKind_Refused: an INHERITED
// runner kind is re-validated. The bogus value is seeded on the campaign row BY
// CONSTRUCTION (bypassing the create-time guard), and the refusal leaves no
// committed state.
//
// Counterfactual: delete the re-validation → the bogus kind reaches the run
// mint (201 or a downstream 502), never the asserted 400 with zero runs → RED.
func TestStartCampaignItemRun_InvalidCampaignRunnerKind_Refused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("acme/widgets", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.RunnerKind = "bogus"

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if details["field"] != "runner_kind" || details["got"] != "bogus" || details["campaign_id"] != c.ID.String() {
		t.Errorf("details = %v, want field runner_kind, got bogus, campaign_id %s", details, c.ID)
	}
	if !strings.Contains(w.Body.String(), validRunnerKindsMessage) {
		t.Errorf("message does not render validRunnerKindsMessage: %s", w.Body.String())
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0", n)
	}
	items := crepo.itemsByCmp[c.ID]
	if len(items) != 1 || items[0].State != campaign.ItemStatePending || items[0].RunID != nil {
		t.Errorf("item = %+v, want still pending with a nil run_id", items[0])
	}
}

// TestStartCampaignItemRun_CampaignRecordedLocal_NoCheckout_Refused: the
// working_dir_required rung keys on the RESOLVED runner kind. The campaign
// records local with no binding, and the item passes neither runner_kind nor
// working_dir.
//
// Counterfactual: key the rung on req.RunnerKind instead → it does not fire,
// a checkout-less local run is minted (201) → RED.
func TestStartCampaignItemRun_CampaignRecordedLocal_NoCheckout_Refused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("acme/widgets", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	c.RunnerKind = run.RunnerKindLocal
	c.WorkingDir = ""

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "working_dir_required" {
		t.Errorf("code = %q, want working_dir_required", code)
	}
	if details["field"] != "working_dir" {
		t.Errorf("details.field = %v, want working_dir", details["field"])
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0", n)
	}
	items := crepo.itemsByCmp[c.ID]
	if len(items) != 1 || items[0].State != campaign.ItemStatePending || items[0].RunID != nil {
		t.Errorf("item = %+v, want still pending with a nil run_id", items[0])
	}
}

// TestStartCampaignItemRun_RunnerKind_CrossBoundary_E2E crosses the REST
// create, campaign persistence in REAL Postgres (the hand-edited sqlc column
// lists), the item-run ladder, the run mint and the run row in REAL Postgres.
// Campaign A records runner_kind local with no binding; campaign B binds only a
// working_dir. Item runs passing no runner_kind are local on both, for the two
// different reasons the 201 bodies name.
func TestStartCampaignItemRun_RunnerKind_CrossBoundary_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	crepo := campaign.NewPostgresRepository(pool)
	registerEpicProvider(t, &fakeEpicProvider{result: twoIndependentDAG()})
	rrepo := run.NewPostgresRepository(pool)
	fake := newFakeGitHubForRuns(gatedSpecYAML)
	ghSrv := fake.server(t)
	gh := &githubclient.Client{
		BaseURL: ghSrv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: &campaignAuditRecorder{}, GitHub: gh})
	ctx := context.Background()

	create := func(body string) campaignResponse {
		t.Helper()
		w := postCampaign(t, s, body)
		if w.Code != http.StatusCreated {
			t.Fatalf("create campaign status = %d, want 201 (body=%s)", w.Code, w.Body.String())
		}
		var created campaignResponse
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode created campaign: %v", err)
		}
		return created
	}

	// Campaign A: runner_kind recorded, no checkout binding.
	a := create(`{"repo":"acme/widgets","epic_ref":"issue:99","runner_kind":"local"}`)
	// Campaign B: checkout binding only.
	bound := t.TempDir()
	b := create(`{"repo":"acme/widgets","epic_ref":"issue:99","working_dir":` + strconv.Quote(bound) + `}`)

	persistedA, err := crepo.GetCampaign(ctx, a.ID)
	if err != nil {
		t.Fatalf("re-read campaign A: %v", err)
	}
	if persistedA.RunnerKind != run.RunnerKindLocal {
		t.Errorf("persisted campaign A runner_kind = %q, want local", persistedA.RunnerKind)
	}
	persistedB, err := crepo.GetCampaign(ctx, b.ID)
	if err != nil {
		t.Fatalf("re-read campaign B: %v", err)
	}
	if persistedB.RunnerKind != "" {
		t.Errorf("persisted campaign B runner_kind = %q, want \"\" (not recorded)", persistedB.RunnerKind)
	}

	wd := t.TempDir()
	bodyA := decodeStartItemRun(t, postStartItemRun(t, s, a.ID,
		`{"issue_ref":"issue:100","workflow_id":"feature_change","working_dir":`+strconv.Quote(wd)+`}`))
	assertRunnerKindResolution(t, bodyA, run.RunnerKindLocal, runnerKindSourceCampaign)
	bodyB := decodeStartItemRun(t, postStartItemRun(t, s, b.ID, `{"issue_ref":"issue:101","workflow_id":"feature_change"}`))
	assertRunnerKindResolution(t, bodyB, run.RunnerKindLocal, runnerKindSourceCampaignWorkingDir)

	for name, rid := range map[string]uuid.UUID{"A": bodyA.Run.ID, "B": bodyB.Run.ID} {
		persisted, err := rrepo.GetRun(ctx, rid)
		if err != nil {
			t.Fatalf("re-read run %s (%s): %v", name, rid, err)
		}
		if persisted.RunnerKind != run.RunnerKindLocal {
			t.Errorf("persisted run %s runner_kind = %q, want local", name, persisted.RunnerKind)
		}
	}
}

// TestStartCampaignItemRun_ReconcileOnRead_SettlesAndAdvances_E2E starts an
// eligible item, flips its linked run to terminal succeeded, and asserts the
// status read settles the item done, advances next_action to the now-eligible
// dependent, and that a second poll performs NO further transition/audit
// (idempotency / no double-transition).
func TestStartCampaignItemRun_ReconcileOnRead_SettlesAndAdvances_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)

	// Flip the linked run to terminal succeeded, then read status: reconcile
	// settles the item and the dependent becomes eligible.
	if _, err := rrepo.TransitionRun(context.Background(), body.Run.ID, run.StateSucceeded); err != nil {
		t.Fatalf("flip run terminal: %v", err)
	}
	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 1 || st.Rollup.Done[0] != "issue:100" {
		t.Errorf("rollup.Done = %v, want [issue:100] after settle", st.Rollup.Done)
	}
	if len(st.Rollup.Eligible) != 1 || st.Rollup.Eligible[0] != "issue:101" {
		t.Errorf("rollup.Eligible = %v, want [issue:101] after predecessor settled", st.Rollup.Eligible)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:101" {
		t.Errorf("next_action = %+v, want start_run issue:101", st.NextAction)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled count = %d, want 1", n)
	}

	// Idempotent re-poll: no further transition or settle audit.
	settledBefore := aud.count("campaign_issue_settled")
	transBefore := crepo.transItemCalls
	_ = getCampaignStatusBody(t, s, c.ID)
	if got := aud.count("campaign_issue_settled"); got != settledBefore {
		t.Errorf("campaign_issue_settled grew on re-poll: %d → %d (double-transition)", settledBefore, got)
	}
	if got := crepo.transItemCalls; got != transBefore {
		t.Errorf("TransitionCampaignItem calls grew on re-poll: %d → %d", transBefore, got)
	}
}

// TestStartCampaignItemRun_ReconcileOnRead_FailedRun_TerminalFailed_E2E asserts
// the #1838 anti-over-fix guard at the reconcile seam: a SINGLE-item campaign
// whose only linked run fails settles the item failed and the campaign derives
// to FAILED (all items terminal, at least one failed — genuinely terminal). The
// dispatched-then-failed item is deps-satisfied and non-human-led, so NextEligible
// diverts it to Restartable (riding the wire failed slice, its own state,
// #5267), and next_action surfaces start_run. NOTE the residual: the campaign is terminal, so
// handleStartCampaignItemRun would refuse the restart (campaign_not_startable) —
// flagged as a known single-item/all-terminal limitation (see PR Notes). The
// multi-item quarantine done-means is covered by the _Quarantine_ e2e below.
func TestStartCampaignItemRun_ReconcileOnRead_FailedRun_TerminalFailed_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, err := rrepo.TransitionRun(context.Background(), body.Run.ID, run.StateFailed); err != nil {
		t.Fatalf("flip run failed: %v", err)
	}
	st := getCampaignStatusBody(t, s, c.ID)
	// The single all-terminal failed item drives the campaign genuinely failed
	// (the anti-over-fix guard — no actionable sibling remains).
	if st.Campaign.State != string(campaign.StateFailed) {
		t.Errorf("campaign state = %q, want failed (single all-terminal failed item)", st.Campaign.State)
	}
	// The failed item is restartable (deps-satisfied, non-human-led); it rides
	// the wire failed slice of its own state, never cancelled (#5267).
	if len(st.Rollup.Failed) != 1 || st.Rollup.Failed[0] != "issue:100" {
		t.Errorf("rollup.Failed = %v, want [issue:100] (a restartable failed item rides failed, #5267)", st.Rollup.Failed)
	}
	if len(st.Rollup.Cancelled) != 0 {
		t.Errorf("rollup.Cancelled = %v, want [] (a failed item is never shown as cancelled, #5267)", st.Rollup.Cancelled)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:100" {
		t.Errorf("next_action = %+v, want start_run issue:100 (restartable)", st.NextAction)
	}
	if n := aud.count("campaign_advanced"); n < 1 {
		t.Errorf("campaign_advanced count = %d, want >=1 (running→failed)", n)
	}
}

// TestStartCampaignItemRun_ReconcileOnRead_FailedRun_Quarantine_E2E is the #1838
// PRIMARY done-means at the engine->reconcile-on-read->status seam: a multi-item
// campaign where one linked run FAILS while an independent sibling is still
// eligible reconciles to a RUNNING campaign (the failed item is quarantined, not
// campaign-terminal) with next_action start_run on the still-actionable sibling —
// so the failed item no longer drives the whole campaign terminal.
func TestStartCampaignItemRun_ReconcileOnRead_FailedRun_Quarantine_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	// issue:100 is dispatched and will fail; issue:101 is an independent pending
	// item (no deps) that stays eligible throughout.
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, err := rrepo.TransitionRun(context.Background(), body.Run.ID, run.StateFailed); err != nil {
		t.Fatalf("flip run failed: %v", err)
	}
	st := getCampaignStatusBody(t, s, c.ID)
	// Quarantine: the failed item alongside an eligible sibling keeps the campaign
	// RUNNING (NOT failed) so the sibling can still be driven.
	if st.Campaign.State != string(campaign.StateRunning) {
		t.Errorf("campaign state = %q, want running (failed item quarantined, sibling still eligible)", st.Campaign.State)
	}
	if len(st.Rollup.Eligible) != 1 || st.Rollup.Eligible[0] != "issue:101" {
		t.Errorf("rollup.Eligible = %v, want [issue:101]", st.Rollup.Eligible)
	}
	// next_action dispatches the still-eligible sibling — a restartable failed item
	// (issue:100) is outranked by the fresh eligible one (issue:101).
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:101" {
		t.Errorf("next_action = %+v, want start_run issue:101 (eligible sibling)", st.NextAction)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled count = %d, want 1", n)
	}
}

// TestDeriveCampaignAfterChange_CampaignStart_SweepsToUpNext_CrossBoundary is
// the #1816 cross-boundary done-means: driving a pending campaign to running
// through deriveCampaignAfterChange sweeps its still-QUEUED items onto the
// board's Up Next column via the campaign_started edge. It crosses the campaign
// driver -> board-sync hook -> registered Transitioner -> global-chain audit
// seam and asserts (1) each still-pending item fired campaign_started -> Up Next
// with a work_item_transitioned audit on the GLOBAL chain, (2) the already-
// running item was NOT campaign_started, and (3) run_started later advances an
// Up Next card to In Progress (up_next is in run_started's expected source).
func TestDeriveCampaignAfterChange_CampaignStart_SweepsToUpNext_CrossBoundary(t *testing.T) {
	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) { return workmgmt.Default(), nil }
	t.Cleanup(func() { conventionsLoader = prev })

	fp := &fakeTransitionProvider{result: &workmgmt.TransitionResult{Moved: true, From: "Backlog", To: "Up Next"}}
	registerTransitionProvider(t, fp)

	crepo := newFakeCampaignRepo()
	au := &campaignAuditRecorder{}
	gh := recordingInstallGitHubClient(t, 12345, &installRecorder{})
	s := New(Config{CampaignRepo: crepo, AuditRepo: au, GitHub: gh})

	// A PENDING campaign: one item already running (the just-dispatched one that
	// drives the pending->running derivation), two still-queued pending items.
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateRunning),
		cItem("issue:101", nil, campaign.ItemStatePending),
		cItem("issue:102", []string{"issue:101"}, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	items, err := crepo.ListCampaignItemsForCampaign(context.Background(), c.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	s.deriveCampaignAfterChange(context.Background(), c, items)
	// The campaign_started sweep is detached since #5266; wait on its group.
	s.waitCampaignBoardSweeps()

	// The campaign advanced pending -> running.
	if got := crepo.campaigns[c.ID].State; got != campaign.StateRunning {
		t.Fatalf("campaign state = %q, want running", got)
	}

	// (1)+(2): both still-pending items (101, 102) fired campaign_started -> Up
	// Next; the already-running item (100) was excluded.
	if len(fp.calls()) != 2 {
		t.Fatalf("Transition calls = %d, want 2 (only the two pending items)", len(fp.calls()))
	}
	fired := map[int]bool{}
	for _, call := range fp.calls() {
		if call.Trigger != lifecycleCampaignStarted {
			t.Errorf("trigger = %q, want campaign_started", call.Trigger)
		}
		if call.CanonicalState != workmgmt.CanonicalStateUpNext {
			t.Errorf("canonical = %q, want up_next", call.CanonicalState)
		}
		if call.Target.Scope != forge.FromGitHubInstallationID(12345) {
			t.Errorf("scope = %q, want scope for installation 12345 (resolved from repo)", call.Target.Scope.Ref())
		}
		fired[call.IssueNumber] = true
	}
	if !fired[101] || !fired[102] {
		t.Errorf("fired issues = %v, want 101 and 102", fired)
	}
	if fired[100] {
		t.Errorf("running item issue:100 fired campaign_started, want excluded")
	}
	if got := au.count(categoryWorkItemTransitioned); got != 2 {
		t.Errorf("work_item_transitioned audits = %d, want 2", got)
	}

	// (3) run_started advances an Up Next card: firing the run_started edge for a
	// now-Up-Next card dispatches In Progress with up_next in the expected source.
	fp.reset()
	inst := int64(99)
	ref := "issue:101"
	rn := &run.Run{ID: uuid.New(), Repo: "kuhlman-labs/fishhawk", State: run.StateRunning, TriggerRef: &ref, InstallationID: &inst}
	s.boardTransitionForRun(context.Background(), rn, lifecycleRunStarted)
	if len(fp.calls()) != 1 {
		t.Fatalf("run_started Transition calls = %d, want 1", len(fp.calls()))
	}
	if fp.calls()[0].CanonicalState != workmgmt.CanonicalStateInProgress {
		t.Errorf("run_started canonical = %q, want in_progress", fp.calls()[0].CanonicalState)
	}
	if !containsState(fp.calls()[0].ExpectedSourceStates, workmgmt.CanonicalStateUpNext) {
		t.Errorf("run_started expected sources = %v, want to contain up_next", fp.calls()[0].ExpectedSourceStates)
	}
}

// newCampaignStartServerPG wires a Server with a REAL Postgres campaign + run
// repo (so the run-link FK is enforced and RestartCampaignItem executes against
// the adapter), a recording audit repo, and the GitHub spec stub — the setup
// the restart cross-boundary E2E needs to cross HTTP → engine → Postgres repo.
func newCampaignStartServerPG(t *testing.T) (*Server, campaign.Repository, run.Repository, *campaignAuditRecorder) {
	t.Helper()
	pool := pgtest.NewPool(t)
	campaigns := campaign.NewPostgresRepository(pool)
	runs := run.NewPostgresRepository(pool)
	aud := &campaignAuditRecorder{}
	fake := newFakeGitHubForRuns(gatedSpecYAML)
	ghSrv := fake.server(t)
	gh := &githubclient.Client{
		BaseURL: ghSrv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: campaigns, RunRepo: runs, AuditRepo: aud, GitHub: gh})
	return s, campaigns, runs, aud
}

// TestStartCampaignItemRun_RestartCancelled_CrossBoundary_E2E is the E32.9
// (#1729) headline done-means over a real Postgres: a terminal-cancelled item
// with satisfied deps and a Blocked dependent — the campaign-wedge shape — is
// restarted via POST /v0/campaigns/{id}/runs. It asserts the full crossing:
//   - status reports next_action=start_run on the cancelled ref (folded into the
//     wire cancelled slice), with the dependent still blocked;
//   - the POST resets the item, mints + re-links a FRESH run (run_id changes),
//     moves the item to running, and emits exactly one campaign_issue_restarted;
//   - a second POST while the item is running is refused 409 item_not_eligible
//     (the running-item refusal is preserved);
//   - settling the fresh run succeeded unblocks the dependent on the next read.
func TestStartCampaignItemRun_RestartCancelled_CrossBoundary_E2E(t *testing.T) {
	ctx := context.Background()
	s, campaigns, runs, aud := newCampaignStartServerPG(t)

	c, err := campaigns.CreateCampaign(ctx, campaign.CreateCampaignParams{
		// The campaign carries a working_dir binding (E48.87 / #2527) so the
		// restart below — a runner_kind:local start with no per-item value —
		// inherits it instead of being refused working_dir_required.
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99", WorkingDir: seededCampaignWorkingDir,
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	// A: no deps — driven to succeeded so B's deps are satisfied.
	itemA, err := campaigns.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:100"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	if _, err := campaigns.TransitionCampaignItem(ctx, itemA.ID, campaign.ItemStateSucceeded); err != nil {
		t.Fatalf("A→succeeded: %v", err)
	}
	// B: depends on A — driven to cancelled with a linked (now stale) run.
	itemB, err := campaigns.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:101", DependsOn: []string{"issue:100"}})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	staleRef := "issue:101"
	staleRun, err := runs.CreateRun(ctx, run.CreateRunParams{Repo: c.Repo, WorkflowID: "feature_change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerGitHubIssue, TriggerRef: &staleRef})
	if err != nil {
		t.Fatalf("create stale run: %v", err)
	}
	if _, err := campaigns.SetCampaignItemRun(ctx, itemB.ID, &staleRun.ID); err != nil {
		t.Fatalf("link B stale run: %v", err)
	}
	if _, err := campaigns.TransitionCampaignItem(ctx, itemB.ID, campaign.ItemStateRunning); err != nil {
		t.Fatalf("B→running: %v", err)
	}
	if _, err := campaigns.TransitionCampaignItem(ctx, itemB.ID, campaign.ItemStateCancelled); err != nil {
		t.Fatalf("B→cancelled: %v", err)
	}
	// C: depends on B — stays pending (blocked on B).
	if _, err := campaigns.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:102", DependsOn: []string{"issue:101"}}); err != nil {
		t.Fatalf("create C: %v", err)
	}
	// Campaign running (DeriveState over succeeded/cancelled/pending), so the
	// dispatch gate passes.
	if _, err := campaigns.TransitionCampaign(ctx, c.ID, campaign.StateRunning); err != nil {
		t.Fatalf("campaign→running: %v", err)
	}

	// Status: the cancelled item is restartable → start_run on issue:101, folded
	// into the wire cancelled slice; C still blocked.
	st := getCampaignStatusBody(t, s, c.ID)
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:101" {
		t.Fatalf("next_action = %+v, want start_run issue:101", st.NextAction)
	}
	if !containsRef(st.Rollup.Cancelled, "issue:101") {
		t.Errorf("rollup.Cancelled = %v, want it to fold in issue:101", st.Rollup.Cancelled)
	}
	if !containsRef(st.Rollup.Blocked, "issue:102") {
		t.Errorf("rollup.Blocked = %v, want [issue:102] still blocked", st.Rollup.Blocked)
	}

	// Restart via POST /runs.
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:101","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("restart status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Item.State != string(campaign.ItemStateRunning) {
		t.Errorf("item state = %q, want running", body.Item.State)
	}
	if body.Item.RunID == nil || *body.Item.RunID != body.Run.ID {
		t.Errorf("item run_id = %v, want linked to fresh run %s", body.Item.RunID, body.Run.ID)
	}
	if body.Run.ID == staleRun.ID {
		t.Errorf("fresh run id = %s, want a NEW run distinct from the stale %s", body.Run.ID, staleRun.ID)
	}
	if n := aud.count("campaign_issue_restarted"); n != 1 {
		t.Errorf("campaign_issue_restarted count = %d, want exactly 1", n)
	}
	if n := aud.count("campaign_issue_started"); n != 1 {
		t.Errorf("campaign_issue_started count = %d, want 1 (fresh run started)", n)
	}

	// Regression: a second POST while the item is running is refused.
	w2 := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:101","workflow_id":"feature_change","runner_kind":"local"}`)
	if w2.Code != http.StatusConflict || decodeCampaignError(t, w2) != "item_not_eligible" {
		t.Fatalf("second start = %d/%s, want 409 item_not_eligible (body=%s)", w2.Code, decodeCampaignError(t, w2), w2.Body.String())
	}

	// Settle the fresh run succeeded → reconcile-on-read settles B and unblocks C.
	// A real run reaches a terminal state through running.
	if _, err := runs.TransitionRun(ctx, body.Run.ID, run.StateRunning); err != nil {
		t.Fatalf("fresh run→running: %v", err)
	}
	if _, err := runs.TransitionRun(ctx, body.Run.ID, run.StateSucceeded); err != nil {
		t.Fatalf("settle fresh run: %v", err)
	}
	st2 := getCampaignStatusBody(t, s, c.ID)
	if !containsRef(st2.Rollup.Done, "issue:101") {
		t.Errorf("rollup.Done = %v, want it to include the settled issue:101", st2.Rollup.Done)
	}
	if !containsRef(st2.Rollup.Eligible, "issue:102") {
		t.Errorf("rollup.Eligible = %v, want [issue:102] (dependent unblocked)", st2.Rollup.Eligible)
	}
	if st2.NextAction.Action != "start_run" || st2.NextAction.IssueRef != "issue:102" {
		t.Errorf("next_action = %+v, want start_run issue:102 after unblock", st2.NextAction)
	}
}

// seedRestartableCampaign seeds a running campaign with a single deps-satisfied,
// non-human-led CANCELLED item — the shape campaign.NextEligible classifies as
// Restartable (engine.go: a cancelled item with satisfied deps and Autonomy!=
// "low" diverts to Restartable). It returns the campaign and the item pointer so
// a test can drive handleStartCampaignItemRun's `if isRestartable` restart branch
// and inspect the item's post-call state. The fake's default campaign state is
// running, so the dispatch gate passes.
func seedRestartableCampaign(crepo *fakeCampaignRepo) (*campaign.Campaign, *campaign.Item) {
	item := cItem("issue:100", nil, campaign.ItemStateCancelled)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	return c, item
}

// TestStartCampaignItemRun_RestartInvalidTransition_409 pins the first restart
// error arm: RestartCampaignItem returning campaign.InvalidTransitionError (a
// concurrent restart/dispatch raced the item off its terminal state) maps to 409
// item_not_eligible via the errors.As(rerr,&inv) case. Injected through the fake's
// restartErr seam on a NextEligible-classified Restartable item so control reaches
// the `if isRestartable` block.
func TestStartCampaignItemRun_RestartInvalidTransition_409(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	c, _ := seedRestartableCampaign(crepo)
	crepo.restartErr = campaign.InvalidTransitionError{Kind: "campaign_item", From: "cancelled", To: "pending"}

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "item_not_eligible" {
		t.Errorf("error code = %q, want item_not_eligible", code)
	}
	if crepo.restartCalls != 1 {
		t.Errorf("restartCalls = %d, want 1 (restart branch reached)", crepo.restartCalls)
	}
}

// TestStartCampaignItemRun_RestartNotFound_404 pins the second restart error arm:
// RestartCampaignItem returning campaign.ErrNotFound maps to 404
// campaign_item_not_found via the errors.Is(rerr, campaign.ErrNotFound) case.
func TestStartCampaignItemRun_RestartNotFound_404(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	c, _ := seedRestartableCampaign(crepo)
	crepo.restartErr = campaign.ErrNotFound

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_item_not_found" {
		t.Errorf("error code = %q, want campaign_item_not_found", code)
	}
	if crepo.restartCalls != 1 {
		t.Errorf("restartCalls = %d, want 1 (restart branch reached)", crepo.restartCalls)
	}
}

// TestStartCampaignItemRun_RestartInternalError_500 pins the default restart error
// arm: a plain (non-InvalidTransition, non-ErrNotFound) error from
// RestartCampaignItem maps to 500 internal_error via the default case.
func TestStartCampaignItemRun_RestartInternalError_500(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	c, _ := seedRestartableCampaign(crepo)
	crepo.restartErr = errInjected

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "internal_error" {
		t.Errorf("error code = %q, want internal_error", code)
	}
	if crepo.restartCalls != 1 {
		t.Errorf("restartCalls = %d, want 1 (restart branch reached)", crepo.restartCalls)
	}
}

// TestStartCampaignItemRun_RestartThenDownstreamFailure_ReAdmittable pins the
// partial-failure edge: RestartCampaignItem succeeds (item reset to pending, run
// link cleared, campaign_issue_restarted emitted exactly once) but the immediate
// downstream SetCampaignItemRun link fails, leaving the item PENDING and UNLINKED
// (RunID nil). A subsequent verb call must re-admit that item via the Eligible
// pending path (NOT a second restart) and drive it to running — demonstrating the
// pending-unlinked item is retryable rather than wedged.
func TestStartCampaignItemRun_RestartThenDownstreamFailure_ReAdmittable(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, aud := newCampaignStartServer(t, crepo)
	c, item := seedRestartableCampaign(crepo)
	// The post-restart claimed link fails, aborting after RestartCampaignItem
	// already reset the item (#5266: the fresh start links through
	// LinkClaimedCampaignItemRun; SetCampaignItemRun stays for the reset).
	crepo.linkErr = errInjected

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("first start = %d, want 500 (link failure; body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "internal_error" {
		t.Errorf("error code = %q, want internal_error", code)
	}
	// #5266: the first start's minted run was abandoned (cancelled) and its
	// claim released, so the re-admit below is not refused start_in_progress.
	assertAbandonedRunCancelled(t, s, details)
	if n := crepo.claimCount(); n != 0 {
		t.Errorf("claims left = %d, want 0 (released after the failed link)", n)
	}
	if crepo.restartCalls != 1 {
		t.Errorf("restartCalls = %d, want 1 (item restarted once)", crepo.restartCalls)
	}
	if n := aud.count("campaign_issue_restarted"); n != 1 {
		t.Errorf("campaign_issue_restarted count = %d, want exactly 1", n)
	}
	// The item is left pending and unlinked — the state the re-admittability path
	// must recover from.
	if item.State != campaign.ItemStatePending {
		t.Errorf("item state = %q, want pending (reset but unlinked)", item.State)
	}
	if item.RunID != nil {
		t.Errorf("item run_id = %v, want nil (link failed)", item.RunID)
	}

	// Recover: clear the injected link failure and re-issue the verb. The now-pending
	// item is Eligible, so it is admitted WITHOUT a second restart.
	crepo.linkErr = nil
	w2 := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w2.Code != http.StatusCreated {
		t.Fatalf("re-admit start = %d, want 201 (body=%s)", w2.Code, w2.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w2.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Item.State != string(campaign.ItemStateRunning) {
		t.Errorf("item state = %q, want running", body.Item.State)
	}
	if body.Item.RunID == nil || *body.Item.RunID != body.Run.ID {
		t.Errorf("item run_id = %v, want linked to %s", body.Item.RunID, body.Run.ID)
	}
	if crepo.restartCalls != 1 {
		t.Errorf("restartCalls = %d, want 1 (re-admitted via Eligible path, NOT a second restart)", crepo.restartCalls)
	}
}

// seedLineageBase is the fixed CreatedAt anchor every seeded lineage child is
// stamped from. fakeRepo.CreateRun stamps CreatedAt from time.Now(), and
// ListRuns orders created_at DESC with an id DESC tie-break — so "this child is
// newest" derived from successive CreateRun calls is a WALL-CLOCK RACE, and on
// a tie the ordering falls through to the id tie-break and a
// newest-descendant test asserts nothing about outcome-vs-ordering. Every seed
// helper below therefore sets CreatedAt EXPLICITLY at a caller-chosen offset
// from this anchor, so strict ordering is established by construction rather
// than by clock resolution or a sleep.
var seedLineageBase = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// stampRunCreatedAt overwrites a seeded run's CreatedAt with an explicit
// instant. fakeRepo stores (and returns) the same *run.Run pointer it keeps in
// its map, so this reaches the row the walk will read; the fake's mutex is held
// for parity with its own accessors.
func stampRunCreatedAt(rrepo *fakeRepo, r *run.Run, createdAt time.Time) {
	rrepo.mu.Lock()
	defer rrepo.mu.Unlock()
	r.CreatedAt = createdAt
}

// seedRecoveryChild mints a run in the fake run repo carrying parent_run_id =
// parentID (a resume/recovery child, the #216 lineage) and drives it to state.
// It models the run fishhawk_resume_run mints when an operator recovers a
// failed run (#1751). DecomposedFrom is left nil — that is what marks this
// lineage a recovery rather than a decomposition slice (#2549).
func seedRecoveryChild(t *testing.T, rrepo *fakeRepo, parentID uuid.UUID, state run.State) *run.Run {
	t.Helper()
	return seedRecoveryChildAt(t, rrepo, parentID, state, seedLineageBase)
}

// seedRecoveryChildAt is seedRecoveryChild with an explicit CreatedAt, for the
// mixed-lineage tests that must order a recovery child against a slice
// deterministically.
func seedRecoveryChildAt(t *testing.T, rrepo *fakeRepo, parentID uuid.UUID, state run.State, createdAt time.Time) *run.Run {
	t.Helper()
	child, err := rrepo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "sha-rec",
		TriggerSource: run.TriggerCLI,
		ParentRunID:   &parentID,
	})
	if err != nil {
		t.Fatalf("seed recovery child: %v", err)
	}
	stampRunCreatedAt(rrepo, child, createdAt)
	if state != run.StatePending {
		if _, err := rrepo.TransitionRun(context.Background(), child.ID, state); err != nil {
			t.Fatalf("transition recovery child to %s: %v", state, err)
		}
	}
	return child
}

// seedDecompositionSlice mints a fan-out child modelling orchestrator
// decomposition exactly: ParentRunID AND DecomposedFrom AND SliceIndex all set
// (run.ChildParamsFrom sets parent_run_id for every child kind and the fan-out
// then adds decomposed_from + slice_index on top). Contrast seedRecoveryChild,
// which sets ParentRunID only — the pair is what discriminates the two lineages
// inside one parent_run_id walk (#2549). CreatedAt is explicit so slice
// ordering is deterministic.
func seedDecompositionSlice(t *testing.T, rrepo *fakeRepo, parentID uuid.UUID, sliceIndex int, state run.State, createdAt time.Time) *run.Run {
	t.Helper()
	idx := sliceIndex
	child, err := rrepo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:           "kuhlman-labs/fishhawk",
		WorkflowID:     "feature_change",
		WorkflowSHA:    "sha-slice",
		TriggerSource:  run.TriggerCLI,
		ParentRunID:    &parentID,
		DecomposedFrom: &parentID,
		SliceIndex:     &idx,
	})
	if err != nil {
		t.Fatalf("seed decomposition slice %d: %v", sliceIndex, err)
	}
	if child.DecomposedFrom == nil || child.SliceIndex == nil {
		t.Fatalf("seeded slice %d lost its decomposition marks (decomposed_from=%v slice_index=%v)",
			sliceIndex, child.DecomposedFrom, child.SliceIndex)
	}
	stampRunCreatedAt(rrepo, child, createdAt)
	if state != run.StatePending {
		if _, err := rrepo.TransitionRun(context.Background(), child.ID, state); err != nil {
			t.Fatalf("transition slice %d to %s: %v", sliceIndex, state, err)
		}
	}
	return child
}

// startFailedItemRun starts an item run, flips the linked run to failed, and
// returns the campaign + the now-failed run id — the shared setup for the
// recovery-lineage reconcile tests (#1751).
func startFailedItemRun(t *testing.T, s *Server, rrepo *fakeRepo, crepo *fakeCampaignRepo) (*campaign.Campaign, uuid.UUID) {
	t.Helper()
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, err := rrepo.TransitionRun(context.Background(), body.Run.ID, run.StateFailed); err != nil {
		t.Fatalf("flip run failed: %v", err)
	}
	return c, body.Run.ID
}

// TestReconcileOnRead_FailedRun_RecoveredChildSucceeded_E2E is the headline
// done-means of #1751: an item whose linked run failed category-B but was
// recovered via resume_run (a succeeded recovery child) settles SUCCEEDED — not
// failed — the campaign derives succeeded, and the item re-links to the
// recovery child for provenance.
func TestReconcileOnRead_FailedRun_RecoveredChildSucceeded_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c, failedRunID := startFailedItemRun(t, s, rrepo, crepo)

	// The operator recovered the failed run via resume_run; the recovery child
	// succeeded and merged.
	child := seedRecoveryChild(t, rrepo, failedRunID, run.StateSucceeded)

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 1 || st.Rollup.Done[0] != "issue:100" {
		t.Errorf("rollup.Done = %v, want [issue:100] (settled off recovery child)", st.Rollup.Done)
	}
	if len(st.Rollup.Failed) != 0 {
		t.Errorf("rollup.Failed = %v, want empty (recovery succeeded)", st.Rollup.Failed)
	}
	if st.Campaign.State != string(campaign.StateSucceeded) {
		t.Errorf("campaign state = %q, want succeeded", st.Campaign.State)
	}
	if st.NextAction.Action != "complete" {
		t.Errorf("next_action = %+v, want complete", st.NextAction)
	}
	// The item is re-linked to the recovery child that produced the outcome.
	if len(st.Items) != 1 || st.Items[0].RunID == nil || *st.Items[0].RunID != child.ID {
		t.Errorf("item run_id = %v, want re-linked to recovery child %s", st.Items[0].RunID, child.ID)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled count = %d, want 1", n)
	}
}

// TestReconcileOnRead_FailedRun_RecoveryInFlight_LeavesRunning covers the
// in-flight-descendant branch: a failed run with a still-running recovery child
// leaves the item RUNNING (not settled), so a later read re-settles it off the
// recovery's terminal outcome. Binding condition: the in-flight branch must not
// settle the item.
func TestReconcileOnRead_FailedRun_RecoveryInFlight_LeavesRunning(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c, failedRunID := startFailedItemRun(t, s, rrepo, crepo)

	seedRecoveryChild(t, rrepo, failedRunID, run.StateRunning) // non-terminal recovery

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Running) != 1 || st.Rollup.Running[0] != "issue:100" {
		t.Errorf("rollup.Running = %v, want [issue:100] (recovery in flight)", st.Rollup.Running)
	}
	if len(st.Rollup.Failed) != 0 {
		t.Errorf("rollup.Failed = %v, want empty (not settled while recovering)", st.Rollup.Failed)
	}
	if st.NextAction.Action != "wait" {
		t.Errorf("next_action = %+v, want wait", st.NextAction)
	}
	if st.Items[0].State != string(campaign.ItemStateRunning) {
		t.Errorf("item state = %q, want running (in-flight recovery)", st.Items[0].State)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled count = %d, want 0 (nothing settled)", n)
	}
}

// TestReconcileOnRead_FailedRun_RecoveryAlsoFailed_StaysFailed is the
// regression guard: a failed run whose newest terminal recovery descendant also
// failed (no in-flight child) settles FAILED, exactly as today, and the
// single-item campaign derives failed (the #1838 anti-over-fix guard — no
// actionable sibling remains). The settled item is deps-satisfied and
// non-human-led, so it is restartable (riding the wire failed slice, #5267) and
// next_action is start_run.
func TestReconcileOnRead_FailedRun_RecoveryAlsoFailed_StaysFailed(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c, failedRunID := startFailedItemRun(t, s, rrepo, crepo)

	child := seedRecoveryChild(t, rrepo, failedRunID, run.StateFailed)

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Failed) != 1 || st.Rollup.Failed[0] != "issue:100" {
		t.Errorf("rollup.Failed = %v, want [issue:100] (a restartable failed item rides failed, #5267)", st.Rollup.Failed)
	}
	if len(st.Rollup.Cancelled) != 0 {
		t.Errorf("rollup.Cancelled = %v, want [] (a failed item is never shown as cancelled, #5267)", st.Rollup.Cancelled)
	}
	if st.Campaign.State != string(campaign.StateFailed) {
		t.Errorf("campaign state = %q, want failed", st.Campaign.State)
	}
	if st.NextAction.Action != "start_run" {
		t.Errorf("next_action = %+v, want start_run (restartable item)", st.NextAction)
	}
	// Settled off — and re-linked to — the newest terminal recovery descendant.
	if st.Items[0].RunID == nil || *st.Items[0].RunID != child.ID {
		t.Errorf("item run_id = %v, want re-linked to newest terminal descendant %s", st.Items[0].RunID, child.ID)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled count = %d, want 1", n)
	}
}

// COUNTERFACTUAL EVIDENCE for the three #2549 tests below (recorded in-tree so a
// diff-only review can confirm the exercise was RUN, not reasoned about). The
// control — the `if child.DecomposedFrom != nil { continue }` skip in
// newestTerminalRecoveryDescendant (campaigns.go) — was DELETED, the three tests
// run, then the file restored byte-identically (sha256 re-verified,
// `git diff` empty). All three went RED, and the run was repeated WITHOUT -race
// to prove the RED is the control firing and not a fake-internal data race: the
// failure set is identical under both, and no race report was emitted under
// -race. Observed output (uuids elided as <...>, identical under both runs):
//
//	--- FAIL: ..._SucceededSliceSettlesFailed (0.00s)
//	    campaigns_test.go: item state = "succeeded", want failed (a decomposition slice is not a recovery)
//	    campaigns_test.go: rollup.Done = [issue:100], want empty (nothing succeeded)
//	    campaigns_test.go: campaign state = "succeeded", want non-succeeded (parent failed)
//	    campaigns_test.go: item run_id = <slice>, want the failed parent <parent> (never relinked to slice <slice>)
//	    campaigns_test.go: audit outcome = succeeded, want failed
//	    campaigns_test.go: audit run_id = <slice>, want the failed parent <parent>
//	--- FAIL: ..._RunningSliceSettlesFailed (0.00s)
//	    campaigns_test.go: item state = "running", want failed (a running slice must not read as an in-flight recovery)
//	    campaigns_test.go: rollup.Running = [issue:100], want empty (item settled, not left running)
//	    campaigns_test.go: campaign_issue_settled count = 0, want 1 (settled on this read)
//	--- FAIL: ..._RecoveryChildWinsOverNewerSlice (0.00s)
//	    campaigns_test.go: item state = "succeeded", want failed (settled off the recovery child, not the newer slice)
//	    campaigns_test.go: rollup.Done = [issue:100], want empty (the succeeded run is a slice, not a recovery)
//	    campaigns_test.go: item run_id = <slice>, want the recovery child <recovery> (not the parent <parent>, not the slice <slice>)
//	    campaigns_test.go: audit run_id = <slice>, want the recovery child <recovery>
//	FAIL	github.com/kuhlman-labs/fishhawk/backend/internal/server
//
// Each RED lands on the behavioral assertion, not on fixture setup, and each
// names the wrong-lineage run the deleted skip let through — so the three are
// discriminating rather than vacuous.
//
// TestReconcileOnRead_FailedDecompositionParent_SucceededSliceSettlesFailed is
// the reproduction of the live incident (#2549, campaign 96997403 / issue:2501):
// a FAILED decomposition parent whose slices include a succeeded one settles the
// campaign item FAILED, not succeeded, and the item is NOT relinked to the slice.
//
// The slices are minted in explicit CreatedAt order so slice 2 (succeeded) is
// STRICTLY the newest by construction — the exact ordering that made the walk
// settle succeeded before the DecomposedFrom skip. Note the counterfactual trap
// the issue names: a test asserting only "a failed run with a succeeded
// descendant settles succeeded" passes both before and after the fix, so the
// descendants here are specifically decomposition slices and the expected
// outcome is specifically the inverse of the pre-fix behavior.
func TestReconcileOnRead_FailedDecompositionParent_SucceededSliceSettlesFailed(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c, failedRunID := startFailedItemRun(t, s, rrepo, crepo)

	// The fan-out shape of the live incident: three slices, the SUCCEEDED one
	// strictly newest so it wins the newest-by-CreatedAt comparison.
	seedDecompositionSlice(t, rrepo, failedRunID, 0, run.StateFailed, seedLineageBase.Add(1*time.Minute))
	seedDecompositionSlice(t, rrepo, failedRunID, 1, run.StateCancelled, seedLineageBase.Add(2*time.Minute))
	newestSlice := seedDecompositionSlice(t, rrepo, failedRunID, 2, run.StateSucceeded, seedLineageBase.Add(3*time.Minute))

	st := getCampaignStatusBody(t, s, c.ID)
	if st.Items[0].State != string(campaign.ItemStateFailed) {
		t.Errorf("item state = %q, want failed (a decomposition slice is not a recovery)", st.Items[0].State)
	}
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (nothing succeeded)", st.Rollup.Done)
	}
	if st.Campaign.State == string(campaign.StateSucceeded) {
		t.Errorf("campaign state = %q, want non-succeeded (parent failed)", st.Campaign.State)
	}
	// Provenance half of the bug: the item still points at the FAILED PARENT.
	// A state-only assertion would pass a fix that settled failed but relinked.
	if st.Items[0].RunID == nil || *st.Items[0].RunID != failedRunID {
		t.Errorf("item run_id = %v, want the failed parent %s (never relinked to slice %s)",
			st.Items[0].RunID, failedRunID, newestSlice.ID)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Fatalf("campaign_issue_settled count = %d, want 1", n)
	}
	p := settledAuditPayload(t, aud)
	if p["outcome"] != string(campaign.ItemStateFailed) {
		t.Errorf("audit outcome = %v, want failed", p["outcome"])
	}
	if p["run_id"] != failedRunID.String() {
		t.Errorf("audit run_id = %v, want the failed parent %s", p["run_id"], failedRunID)
	}
}

// TestReconcileOnRead_FailedDecompositionParent_RunningSliceSettlesFailed is the
// inverse half of #2549: a still-RUNNING slice under a failed decomposition
// parent is not an in-flight recovery, so it must not trip the inFlight early
// return and hang the item running. The item settles failed on this same read.
func TestReconcileOnRead_FailedDecompositionParent_RunningSliceSettlesFailed(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c, failedRunID := startFailedItemRun(t, s, rrepo, crepo)

	seedDecompositionSlice(t, rrepo, failedRunID, 0, run.StateRunning, seedLineageBase.Add(1*time.Minute))
	seedDecompositionSlice(t, rrepo, failedRunID, 1, run.StateSucceeded, seedLineageBase.Add(2*time.Minute))

	st := getCampaignStatusBody(t, s, c.ID)
	if st.Items[0].State != string(campaign.ItemStateFailed) {
		t.Errorf("item state = %q, want failed (a running slice must not read as an in-flight recovery)", st.Items[0].State)
	}
	if len(st.Rollup.Running) != 0 {
		t.Errorf("rollup.Running = %v, want empty (item settled, not left running)", st.Rollup.Running)
	}
	if st.Items[0].RunID == nil || *st.Items[0].RunID != failedRunID {
		t.Errorf("item run_id = %v, want the failed parent %s", st.Items[0].RunID, failedRunID)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled count = %d, want 1 (settled on this read)", n)
	}
}

// TestReconcileOnRead_FailedRun_RecoveryChildWinsOverNewerSlice is the mixed
// lineage that discriminates the two child kinds inside ONE walk, where an
// outcome-only assertion cannot. A FAILED recovery child (DecomposedFrom nil) is
// seeded STRICTLY OLDER than a SUCCEEDED decomposition slice, so:
//   - without the DecomposedFrom skip the newer slice wins and the item settles
//     succeeded off it (the bug), and
//   - if the fix OVER-corrected and dropped recovery children too, the walk
//     would find no descendant and the item would settle failed off the parent
//     WITHOUT the relink — which the run_id assertion below catches.
func TestReconcileOnRead_FailedRun_RecoveryChildWinsOverNewerSlice(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c, failedRunID := startFailedItemRun(t, s, rrepo, crepo)

	recovery := seedRecoveryChildAt(t, rrepo, failedRunID, run.StateFailed, seedLineageBase.Add(1*time.Minute))
	slice := seedDecompositionSlice(t, rrepo, failedRunID, 0, run.StateSucceeded, seedLineageBase.Add(2*time.Minute))
	if !slice.CreatedAt.After(recovery.CreatedAt) {
		t.Fatalf("slice CreatedAt %s must be strictly after recovery %s", slice.CreatedAt, recovery.CreatedAt)
	}

	st := getCampaignStatusBody(t, s, c.ID)
	if st.Items[0].State != string(campaign.ItemStateFailed) {
		t.Errorf("item state = %q, want failed (settled off the recovery child, not the newer slice)", st.Items[0].State)
	}
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (the succeeded run is a slice, not a recovery)", st.Rollup.Done)
	}
	// Relinked to the RECOVERY child — proves recovery children are still walked
	// (the anti-over-correction assertion), and that the slice never won.
	if st.Items[0].RunID == nil || *st.Items[0].RunID != recovery.ID {
		t.Errorf("item run_id = %v, want the recovery child %s (not the parent %s, not the slice %s)",
			st.Items[0].RunID, recovery.ID, failedRunID, slice.ID)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Fatalf("campaign_issue_settled count = %d, want 1", n)
	}
	p := settledAuditPayload(t, aud)
	if p["run_id"] != recovery.ID.String() {
		t.Errorf("audit run_id = %v, want the recovery child %s", p["run_id"], recovery.ID)
	}
}

// TestReconcileOnRead_FailedRun_RecoveryListError_SettlesFailed covers the
// best-effort ListRuns-error branch in newestTerminalRecoveryDescendant: a
// ListRuns failure while walking recovery descendants degrades to (nil,false)
// so the item settles off the failed run (today's behavior) and the read still
// returns 200.
func TestReconcileOnRead_FailedRun_RecoveryListError_SettlesFailed(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c, _ := startFailedItemRun(t, s, rrepo, crepo)

	rrepo.listErr = errInjected // recovery-descendant walk errors

	st := getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	// The item settled off the failed run (fell back to today's failed settle);
	// being deps-satisfied + non-human-led it is restartable, riding the wire
	// failed slice of its own state (#5267), and the single-item campaign
	// derives failed.
	if len(st.Rollup.Failed) != 1 || st.Rollup.Failed[0] != "issue:100" {
		t.Errorf("rollup.Failed = %v, want [issue:100] (a restartable failed item rides failed, #5267)", st.Rollup.Failed)
	}
	if len(st.Rollup.Cancelled) != 0 {
		t.Errorf("rollup.Cancelled = %v, want [] (a failed item is never shown as cancelled, #5267)", st.Rollup.Cancelled)
	}
	if st.Campaign.State != string(campaign.StateFailed) {
		t.Errorf("campaign state = %q, want failed", st.Campaign.State)
	}
}

// TestReconcileOnRead_FailedRun_RelinkError_StillSettles covers the best-effort
// relink branch: a succeeded recovery descendant settles the item succeeded
// even when SetCampaignItemRun (the provenance re-link) fails — the failed link
// write is logged, never unwinds the settle, and the read returns 200.
func TestReconcileOnRead_FailedRun_RelinkError_StillSettles(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c, failedRunID := startFailedItemRun(t, s, rrepo, crepo)

	seedRecoveryChild(t, rrepo, failedRunID, run.StateSucceeded)
	crepo.setRunErr = errInjected // relink write fails

	st := getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	if st.Items[0].State != string(campaign.ItemStateSucceeded) {
		t.Errorf("item state = %q, want succeeded despite relink failure", st.Items[0].State)
	}
	if st.Campaign.State != string(campaign.StateSucceeded) {
		t.Errorf("campaign state = %q, want succeeded", st.Campaign.State)
	}
}

// TestNewestTerminalRecoveryDescendant_NilRunRepo covers the defensive
// nil-RunRepo guard (unreachable from reconcile pass 1, which is itself gated on
// RunRepo != nil, but guarded for direct callers): it returns (nil,false).
func TestNewestTerminalRecoveryDescendant_NilRunRepo(t *testing.T) {
	s := New(Config{})
	desc, inFlight := s.newestTerminalRecoveryDescendant(context.Background(), uuid.New())
	if desc != nil || inFlight {
		t.Errorf("nil RunRepo = (%v,%v), want (nil,false)", desc, inFlight)
	}
}

// TestNewestTerminalRecoveryDescendant_CycleGuard proves the visited-set guard
// terminates on a corrupt parent_run_id cycle (root ↔ child) instead of looping
// forever, returning the terminal child.
func TestNewestTerminalRecoveryDescendant_CycleGuard(t *testing.T) {
	rrepo := newFakeRepo()
	ctx := context.Background()
	root, err := rrepo.CreateRun(ctx, run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	child, err := rrepo.CreateRun(ctx, run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "s", TriggerSource: run.TriggerCLI,
		ParentRunID: &root.ID,
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	// Introduce a cycle: root also points at child as its parent.
	root.ParentRunID = &child.ID
	if _, err := rrepo.TransitionRun(ctx, child.ID, run.StateFailed); err != nil {
		t.Fatalf("transition child: %v", err)
	}
	s := New(Config{RunRepo: rrepo})
	desc, inFlight := s.newestTerminalRecoveryDescendant(ctx, root.ID)
	if inFlight {
		t.Errorf("inFlight = true, want false (child is terminal)")
	}
	if desc == nil || desc.ID != child.ID {
		t.Errorf("desc = %v, want terminal child %s", desc, child.ID)
	}
}

// TestMapRunTerminalToItemState covers all three run-terminal states map to the
// corresponding item-terminal state, and a non-terminal state is unmapped.
func TestMapRunTerminalToItemState(t *testing.T) {
	cases := []struct {
		in   run.State
		want campaign.ItemState
		ok   bool
	}{
		{run.StateSucceeded, campaign.ItemStateSucceeded, true},
		{run.StateFailed, campaign.ItemStateFailed, true},
		{run.StateCancelled, campaign.ItemStateCancelled, true},
		{run.StateRunning, "", false},
		{run.StatePending, "", false},
	}
	for _, tc := range cases {
		got, ok := mapRunTerminalToItemState(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("mapRunTerminalToItemState(%s) = (%q,%v), want (%q,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestStartCampaignItemRun_Blocked_NamesUnmetDependency refuses a blocked item
// 409 item_not_eligible and names the first unmet dependency.
func TestStartCampaignItemRun_Blocked_NamesUnmetDependency(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
	})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:101","workflow_id":"feature_change"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "item_not_eligible" {
		t.Errorf("code = %q, want item_not_eligible", code)
	}
	if !strings.Contains(w.Body.String(), "issue:100") {
		t.Errorf("body should name unmet dependency issue:100: %s", w.Body.String())
	}
}

// TestStartCampaignItemRun_AlreadyRunning refuses an already-running item.
func TestStartCampaignItemRun_AlreadyRunning(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	rid := uuid.New()
	running := cItem("issue:100", nil, campaign.ItemStateRunning)
	running.RunID = &rid
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{running})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "item_not_eligible" {
		t.Fatalf("status/code = %d/%s, want 409 item_not_eligible (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "running") {
		t.Errorf("body should report the running state: %s", w.Body.String())
	}
}

// TestStartCampaignItemRun_AlreadyDone refuses a terminal (succeeded) item.
func TestStartCampaignItemRun_AlreadyDone(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateSucceeded),
	})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "item_not_eligible" {
		t.Fatalf("status/code = %d/%s, want 409 item_not_eligible", w.Code, decodeCampaignError(t, w))
	}
	if !strings.Contains(w.Body.String(), "succeeded") {
		t.Errorf("body should report the succeeded state: %s", w.Body.String())
	}
}

// TestStartCampaignItemRun_HumanLed_NamesHumanLedReason refuses a deps-satisfied
// autonomy:low (human-led) item with the DISTINCT 409 item_human_led code whose
// detail names the human-led reason and does NOT tell the caller to start a ref
// (#1697). This is the done-means: a no-op edit that left the generic
// item_not_eligible code fails here.
func TestStartCampaignItemRun_HumanLed_NamesHumanLedReason(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	humanLed := cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending)
	humanLed.Autonomy = "low"
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateSucceeded),
		humanLed,
	})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:101","workflow_id":"feature_change"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "item_human_led" {
		t.Fatalf("status/code = %d/%s, want 409 item_human_led (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "human-led") {
		t.Errorf("body should name the human-led reason: %s", body)
	}
	if !strings.Contains(body, "attend_human_led") {
		t.Errorf("body should reference attend_human_led: %s", body)
	}
	if strings.Contains(body, "start the ref") || strings.Contains(body, "next_action names") {
		t.Errorf("body must NOT tell the caller to start a ref: %s", body)
	}
}

// TestStartCampaignItemRun_ItemNotFound 404s an unknown issue_ref.
func TestStartCampaignItemRun_ItemNotFound(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:999","workflow_id":"feature_change"}`)
	if w.Code != http.StatusNotFound || decodeCampaignError(t, w) != "campaign_item_not_found" {
		t.Fatalf("status/code = %d/%s, want 404 campaign_item_not_found", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_CampaignNotFound 404s an unknown campaign.
func TestStartCampaignItemRun_CampaignNotFound(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	w := postStartItemRun(t, s, uuid.New(), `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusNotFound || decodeCampaignError(t, w) != "campaign_not_found" {
		t.Fatalf("status/code = %d/%s, want 404 campaign_not_found", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_PausedCampaign_NotStartable 409s when the campaign is paused.
func TestStartCampaignItemRun_PausedCampaign_NotStartable(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePaused
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "campaign_not_startable" {
		t.Fatalf("status/code = %d/%s, want 409 campaign_not_startable", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_TerminalCampaign_NotStartable 409s when the campaign
// is terminal (succeeded).
func TestStartCampaignItemRun_TerminalCampaign_NotStartable(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateSucceeded),
	})
	c.State = campaign.StateSucceeded
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "campaign_not_startable" {
		t.Fatalf("status/code = %d/%s, want 409 campaign_not_startable", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_BadRunnerKind 400s an unrecognized runner_kind.
func TestStartCampaignItemRun_BadRunnerKind(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"bogus"}`)
	if w.Code != http.StatusBadRequest || decodeCampaignError(t, w) != "validation_failed" {
		t.Fatalf("status/code = %d/%s, want 400 validation_failed", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_MissingFields 400s an empty issue_ref or workflow_id.
func TestStartCampaignItemRun_MissingFields(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	for _, body := range []string{
		`{"workflow_id":"feature_change"}`,
		`{"issue_ref":"issue:100"}`,
	} {
		w := postStartItemRun(t, s, c.ID, body)
		if w.Code != http.StatusBadRequest || decodeCampaignError(t, w) != "validation_failed" {
			t.Errorf("body %s: status/code = %d/%s, want 400 validation_failed", body, w.Code, decodeCampaignError(t, w))
		}
	}
}

// TestStartCampaignItemRun_MissingScope 403s a token lacking write:campaigns.
func TestStartCampaignItemRun_MissingScope(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+c.ID.String()+"/runs",
		strings.NewReader(`{"issue_ref":"issue:100","workflow_id":"feature_change"}`))
	req.SetPathValue("campaign_id", c.ID.String())
	id := Identity{Subject: "token:x", TokenID: "tok-1", Scopes: []string{"write:runs"}}
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleStartCampaignItemRun(w, req)
	if w.Code != http.StatusForbidden || decodeCampaignError(t, w) != "insufficient_scope" {
		t.Fatalf("status/code = %d/%s, want 403 insufficient_scope (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
}

// TestStartCampaignItemRun_NilCampaignRepo 503s when no campaign repo is wired,
// before the write-scope check (the 503-vs-401 idiom).
func TestStartCampaignItemRun_NilCampaignRepo(t *testing.T) {
	s := New(Config{})
	w := postStartItemRun(t, s, uuid.New(), `{"issue_ref":"issue:100","workflow_id":"feature_change"}`)
	if w.Code != http.StatusServiceUnavailable || decodeCampaignError(t, w) != "campaign_repo_unconfigured" {
		t.Fatalf("status/code = %d/%s, want 503 campaign_repo_unconfigured", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_TransitionFailure_RollsBackLink asserts a failed
// running transition after the link committed rolls the link back (so the item
// re-partitions as Eligible) and surfaces 500.
func TestStartCampaignItemRun_TransitionFailure_RollsBackLink(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning
	crepo.transItemErr = errInjected
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	// The item was unlinked on rollback so a retry re-partitions it Eligible.
	it := crepo.itemsByCmp[c.ID][0]
	if it.RunID != nil {
		t.Errorf("item run_id = %v, want nil after rollback", it.RunID)
	}
	// #5266: the unlinked minted run is abandoned (cancelled), never left live.
	_, details := decodeCampaignErrorDetails(t, w)
	assertAbandonedRunCancelled(t, s, details)
}

// assertAbandonedRunCancelled asserts an item-start failure response names its
// abandoned run under cancelled_run_id (never cancel_failed_run_id) and that
// the run reads back cancelled from the server's run repository (#5266).
func assertAbandonedRunCancelled(t *testing.T, s *Server, details map[string]any) {
	t.Helper()
	if _, bad := details["cancel_failed_run_id"]; bad {
		t.Errorf("details carry cancel_failed_run_id = %v, want only cancelled_run_id", details["cancel_failed_run_id"])
	}
	raw, ok := details["cancelled_run_id"].(string)
	if !ok || raw == "" {
		t.Fatalf("details.cancelled_run_id = %v, want the abandoned run id (details=%v)", details["cancelled_run_id"], details)
	}
	runID, err := uuid.Parse(raw)
	if err != nil {
		t.Fatalf("cancelled_run_id %q: %v", raw, err)
	}
	got, err := s.cfg.RunRepo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("get abandoned run %s: %v", runID, err)
	}
	if got.State != run.StateCancelled {
		t.Errorf("abandoned run %s state = %q, want cancelled", runID, got.State)
	}
}

// errInjected is a sentinel for the repo error-injection tests.
var errInjected = fmt.Errorf("injected repo failure")

// TestStartCampaignItemRun_BadCampaignID 400s a non-UUID path value.
func TestStartCampaignItemRun_BadCampaignID(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/not-a-uuid/runs",
		strings.NewReader(`{"issue_ref":"issue:1","workflow_id":"feature_change"}`))
	req.SetPathValue("campaign_id", "not-a-uuid")
	w := httptest.NewRecorder()
	s.handleStartCampaignItemRun(w, withAuth(req))
	if w.Code != http.StatusBadRequest || decodeCampaignError(t, w) != "validation_failed" {
		t.Fatalf("status/code = %d/%s, want 400 validation_failed", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_BadBody 400s an unknown field (DisallowUnknownFields).
func TestStartCampaignItemRun_BadBody(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo})
	c := crepo.seedCampaignWithItems("x/y", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","bogus":true}`)
	if w.Code != http.StatusBadRequest || decodeCampaignError(t, w) != "validation_failed" {
		t.Fatalf("status/code = %d/%s, want 400 validation_failed", w.Code, decodeCampaignError(t, w))
	}
}

// TestStartCampaignItemRun_RunStartFails_BadGateway 502s when
// StartRunForCampaignIssue cannot resolve the installation/spec.
func TestStartCampaignItemRun_RunStartFails_BadGateway(t *testing.T) {
	crepo := newFakeCampaignRepo()
	// GitHub stub whose installation endpoint 404s → resolve installation fails.
	fake := newFakeGitHubForRuns(gatedSpecYAML)
	fake.installationStatus = http.StatusNotFound
	fake.installationBody = `{"message":"Not Found"}`
	ghSrv := fake.server(t)
	gh := &githubclient.Client{
		BaseURL: ghSrv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), GitHub: gh})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusBadGateway || decodeCampaignError(t, w) != "campaign_run_start_failed" {
		t.Fatalf("status/code = %d/%s, want 502 campaign_run_start_failed (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
	// The item must be left un-started (no run linked) for a retry.
	if it := crepo.itemsByCmp[c.ID][0]; it.RunID != nil || it.State != campaign.ItemStatePending {
		t.Errorf("item = {run_id:%v state:%s}, want unlinked + pending after failed start", it.RunID, it.State)
	}
}

// TestStartCampaignItemRun_LinkFails_500 covers a claimed-link failure after
// the run minted → 500 (the link step's error branch). Since #5266 the minted
// run is abandoned: the body names it under run_id and cancelled_run_id, the
// run reads back cancelled, and no claim is left holding the item.
func TestStartCampaignItemRun_LinkFails_500(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	crepo.linkErr = errInjected
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", w.Code, w.Body.String())
	}
	_, details := decodeCampaignErrorDetails(t, w)
	if details["run_id"] == nil || details["run_id"] != details["cancelled_run_id"] {
		t.Errorf("details.run_id = %v, cancelled_run_id = %v, want the same minted run", details["run_id"], details["cancelled_run_id"])
	}
	assertAbandonedRunCancelled(t, s, details)
	if n := crepo.claimCount(); n != 0 {
		t.Errorf("claims left = %d, want 0", n)
	}
}

// TestStartCampaignItemRun_ClaimError_500_MintsNothing covers the claim's
// default arm in startClaimedCampaignItemRun (#5266): a claim error that is
// neither a conflict nor ErrNotFound is a 500 internal_error, and the start
// stops before the mint and the link.
func TestStartCampaignItemRun_ClaimError_500_MintsNothing(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	crepo.claimErr = errInjected
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusInternalServerError || decodeCampaignError(t, w) != "internal_error" {
		t.Fatalf("status/code = %d/%s, want 500 internal_error (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
	if msg := decodeCampaignErrorMessage(t, w); msg != "claim campaign item start failed" {
		t.Errorf("message = %q, want the claim-failure message", msg)
	}
	if crepo.claimCalls != 1 {
		t.Errorf("claimCalls = %d, want 1 (the claim arm, not a pre-claim refusal)", crepo.claimCalls)
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0 on a claim error", n)
	}
	if crepo.linkCalls != 0 {
		t.Errorf("linkCalls = %d, want 0 on a claim error", crepo.linkCalls)
	}
	if it := crepo.itemsByCmp[c.ID][0]; it.RunID != nil || it.State != campaign.ItemStatePending {
		t.Errorf("item = {run_id:%v state:%s}, want unlinked + pending", it.RunID, it.State)
	}
}

// TestStartCampaignItemRun_ClaimItemNotFound_404_MintsNothing covers the
// claim's campaign.ErrNotFound arm (#5266): the item the gate found is gone
// when the claim locks it, so the start is a 404 campaign_item_not_found that
// mints nothing. claimCalls proves the claim arm answered, not the gate.
func TestStartCampaignItemRun_ClaimItemNotFound_404_MintsNothing(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	crepo.claimErr = campaign.ErrNotFound
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusNotFound || decodeCampaignError(t, w) != "campaign_item_not_found" {
		t.Fatalf("status/code = %d/%s, want 404 campaign_item_not_found (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
	if crepo.claimCalls != 1 {
		t.Errorf("claimCalls = %d, want 1 (the claim arm, not the gate's 404)", crepo.claimCalls)
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0 on a missing claimed item", n)
	}
	if crepo.linkCalls != 0 {
		t.Errorf("linkCalls = %d, want 0 on a missing claimed item", crepo.linkCalls)
	}
}

// TestStartCampaignItemRun_TransitionInvalid_409 covers the start handler's
// errors.As(err, &inv) arm: an InvalidTransitionError from the running
// transition maps to 409 invalid_transition (not the generic 500) and STILL
// rolls the item-run link back so the item re-partitions Eligible on retry.
// TestStartCampaignItemRun_TransitionFailure_RollsBackLink injects a plain
// error (the 500 arm); this pins the typed-conflict arm.
func TestStartCampaignItemRun_TransitionInvalid_409(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning
	crepo.transItemErr = campaign.InvalidTransitionError{Kind: "campaign_item", From: "pending", To: "running"}

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "invalid_transition" {
		t.Errorf("code = %q, want invalid_transition", code)
	}
	// The link was rolled back so the item re-partitions Eligible on retry.
	if it := crepo.itemsByCmp[c.ID][0]; it.RunID != nil {
		t.Errorf("item run_id = %v, want nil after rollback", it.RunID)
	}
	// #5266: the unlinked minted run is abandoned (cancelled).
	_, details := decodeCampaignErrorDetails(t, w)
	assertAbandonedRunCancelled(t, s, details)
}

// TestStartCampaignItemRun_ReconcileOnRead_GetRunError_StillReturns200 covers
// the reconcile GetRun-failure swallow path: a linked run whose GetRun errors is
// logged-and-swallowed, the item is left running, NO settle audit is emitted,
// and the status read still returns 200 (best-effort — never fails the read).
func TestStartCampaignItemRun_ReconcileOnRead_GetRunError_StillReturns200(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}

	// GetRun now errors: reconcile logs-and-swallows, leaving the item running.
	rrepo.getErr = errInjected
	st := getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	if len(st.Rollup.Running) != 1 || st.Rollup.Running[0] != "issue:100" {
		t.Errorf("rollup.Running = %v, want [issue:100] (item left running on GetRun error)", st.Rollup.Running)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (nothing settled on GetRun error)", n)
	}
}

// TestStartCampaignItemRun_ReconcileOnRead_SettleTransitionError_StillReturns200
// covers the reconcile settle-transition-failure swallow path: when the item's
// terminal-run settle TransitionCampaignItem fails, the error is
// logged-and-swallowed, the item is left running, no settle audit is emitted,
// and the read still returns 200.
func TestStartCampaignItemRun_ReconcileOnRead_SettleTransitionError_StillReturns200(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, err := rrepo.TransitionRun(context.Background(), body.Run.ID, run.StateSucceeded); err != nil {
		t.Fatalf("flip run terminal: %v", err)
	}

	// The settle transition now fails: reconcile logs-and-swallows, item stays running.
	crepo.transItemErr = errInjected
	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Running) != 1 || st.Rollup.Running[0] != "issue:100" {
		t.Errorf("rollup.Running = %v, want [issue:100] (settle failed, item left running)", st.Rollup.Running)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (settle transition failed)", n)
	}
}

// TestStartCampaignItemRun_ReconcileOnRead_DeriveTransitionError_StillReturns200
// covers the reconcile derive-failure swallow path: the item settles (done) but
// the campaign derivation transition fails — logged-and-swallowed — leaving the
// campaign un-advanced (still running) while the read still returns 200 and the
// settle is not unwound.
func TestStartCampaignItemRun_ReconcileOnRead_DeriveTransitionError_StillReturns200(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, err := rrepo.TransitionRun(context.Background(), body.Run.ID, run.StateSucceeded); err != nil {
		t.Fatalf("flip run terminal: %v", err)
	}

	// The item settle succeeds but the campaign derivation transition fails.
	crepo.transCmpErr = errInjected
	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 1 || st.Rollup.Done[0] != "issue:100" {
		t.Errorf("rollup.Done = %v, want [issue:100] (item settled despite derive failure)", st.Rollup.Done)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled = %d, want 1 (item settled)", n)
	}
	if n := aud.count("campaign_advanced"); n != 0 {
		t.Errorf("campaign_advanced = %d, want 0 (derive transition failed)", n)
	}
	// The campaign was left un-advanced; the failed transition did not unwind the
	// settle and the read still returned 200 — the next read re-derives.
	if got := crepo.campaigns[c.ID].State; got != campaign.StateRunning {
		t.Errorf("campaign state = %q, want running (derive transition failed, left for next read)", got)
	}
}

// TestStartCampaignItemRun_ReconcileOnRead_RelistError_StillReturns200 covers
// the reconcile re-list-after-settle swallow path: the item settles but the
// re-list that feeds campaign derivation fails — logged-and-swallowed — so the
// campaign is not re-derived (no advance) yet the read still returns 200. The
// read's initial list and the post-reconcile refresh still succeed (only the
// reconcile re-list, the 2nd list of the read, is failed).
func TestStartCampaignItemRun_ReconcileOnRead_RelistError_StillReturns200(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, err := rrepo.TransitionRun(context.Background(), body.Run.ID, run.StateSucceeded); err != nil {
		t.Fatalf("flip run terminal: %v", err)
	}

	// Reset the counter so it gates only the read's list calls, and fail the 2nd
	// one (reconcile's re-list-after-settle). The initial list (1) and the
	// handler's post-reconcile refresh (3) still succeed.
	crepo.itemsCalls = 0
	crepo.itemsErrOnCall = 2
	_ = getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled = %d, want 1 (item settled before the re-list failed)", n)
	}
	// Derivation was skipped because its re-list failed → no advance emitted.
	if n := aud.count("campaign_advanced"); n != 0 {
		t.Errorf("campaign_advanced = %d, want 0 (re-list failed, derivation skipped)", n)
	}
}

// --- run-less issue-closed settle pass (#1558) ---

// runlessIssue is a configurable GitHub issue response for the run-less settle
// pass tests: State/StateReason are echoed by the issues endpoint.
type runlessIssue struct {
	state       string
	stateReason string
	// labels is the issue's label name set, emitted as GitHub's label-object
	// array so the autonomy refresh (#2355) reads the live autonomy:* tier off
	// the SAME GetIssue the settle pass already performs. Empty/nil emits an
	// empty array (a labelless issue), leaving every pre-#2355 test unchanged.
	labels []string
}

// runlessGitHub configures a GitHub stub serving GET .../installation and
// GET .../issues/{number} for the run-less issue-closed settle pass. issues maps
// issue number → response; issuesStatus, when non-zero, drives the issues
// endpoint to that HTTP status (the GetIssue-error branch). installCalls /
// issueCalls let a test assert the pass short-circuited (e.g. a non issue:N ref
// makes no GitHub call at all).
type runlessGitHub struct {
	mu            sync.Mutex
	installID     int64
	installStatus int // when non-zero, the installation endpoint returns this status
	issues        map[int]runlessIssue
	issuesStatus  int
	installCalls  int
	issueCalls    int
}

func newRunlessGitHubClient(t *testing.T, gh *runlessGitHub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{name}/installation", func(w http.ResponseWriter, _ *http.Request) {
		gh.mu.Lock()
		gh.installCalls++
		id := gh.installID
		status := gh.installStatus
		gh.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"boom"}`)
			return
		}
		fmt.Fprintf(w, `{"id":%d}`, id)
	})
	mux.HandleFunc("GET /repos/{owner}/{name}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		gh.mu.Lock()
		gh.issueCalls++
		status := gh.issuesStatus
		num, _ := strconv.Atoi(r.PathValue("number"))
		iss, known := gh.issues[num]
		gh.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"boom"}`)
			return
		}
		if !known {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		labelsJSON := make([]string, 0, len(iss.labels))
		for _, l := range iss.labels {
			b, _ := json.Marshal(l)
			labelsJSON = append(labelsJSON, `{"name":`+string(b)+`}`)
		}
		fmt.Fprintf(w, `{"number":%d,"state":%q,"state_reason":%q,"labels":[%s]}`,
			num, iss.state, iss.stateReason, strings.Join(labelsJSON, ","))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  &fakeTokenProvider{tok: "ghs_t"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "ghs_jwt", nil },
	}
}

// settledAuditPayload decodes the first campaign_issue_settled audit payload the
// recorder captured, so a test can assert the run-less variant's shape
// (settled_via=issue_closed, no run_id).
func settledAuditPayload(t *testing.T, aud *campaignAuditRecorder) map[string]any {
	t.Helper()
	aud.mu.Lock()
	defer aud.mu.Unlock()
	for _, e := range aud.entries {
		if e.Category == categoryCampaignIssueSettled {
			var p map[string]any
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("decode settled payload: %v", err)
			}
			return p
		}
	}
	t.Fatal("no campaign_issue_settled audit entry captured")
	return nil
}

// settledAuditPayloadsByRef returns every campaign_issue_settled payload keyed by
// its issue_ref, so a multi-item chain test can assert each item's audit carries
// the load-bearing settled_via / state_reason / outcome fields (not just that N
// entries exist). A missing or non-string issue_ref fails the test.
func settledAuditPayloadsByRef(t *testing.T, aud *campaignAuditRecorder) map[string]map[string]any {
	t.Helper()
	aud.mu.Lock()
	defer aud.mu.Unlock()
	byRef := map[string]map[string]any{}
	for _, e := range aud.entries {
		if e.Category != categoryCampaignIssueSettled {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode settled payload: %v", err)
		}
		ref, ok := p["issue_ref"].(string)
		if !ok {
			t.Fatalf("settled payload missing string issue_ref: %v", p)
		}
		byRef[ref] = p
	}
	return byRef
}

// TestReconcileOnRead_RunlessIssueClosed_SettlesAndUnblocks_E2E is the headline
// cross-boundary path for the run-less settle (#1558): a run-less, deps-satisfied
// item whose GitHub issue is closed-as-completed settles succeeded on a status
// read, emits a campaign_issue_settled(settled_via=issue_closed, no run_id)
// audit, and its dependent becomes eligible in the SAME response rollup +
// next_action — GitHub issue state → item transition → engine rollup → next_action.
func TestReconcileOnRead_RunlessIssueClosed_SettlesAndUnblocks_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: gh})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 1 || st.Rollup.Done[0] != "issue:100" {
		t.Errorf("rollup.Done = %v, want [issue:100] after run-less settle", st.Rollup.Done)
	}
	if len(st.Rollup.Eligible) != 1 || st.Rollup.Eligible[0] != "issue:101" {
		t.Errorf("rollup.Eligible = %v, want [issue:101] (dependent unblocked)", st.Rollup.Eligible)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:101" {
		t.Errorf("next_action = %+v, want start_run issue:101", st.NextAction)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Fatalf("campaign_issue_settled = %d, want 1", n)
	}
	// The run-less variant's payload: settled_via=issue_closed, state_reason,
	// outcome succeeded, and NO run_id.
	p := settledAuditPayload(t, aud)
	if p["settled_via"] != "issue_closed" {
		t.Errorf("settled_via = %v, want issue_closed", p["settled_via"])
	}
	if p["state_reason"] != "completed" {
		t.Errorf("state_reason = %v, want completed", p["state_reason"])
	}
	if p["outcome"] != "succeeded" {
		t.Errorf("outcome = %v, want succeeded", p["outcome"])
	}
	if _, ok := p["run_id"]; ok {
		t.Errorf("payload carries run_id = %v, want absent for a run-less settle", p["run_id"])
	}
	// Phase 1 resolves closed-status for EVERY run-less pending/blocked item
	// exactly once, independent of dep order (the dep gate moved to the in-memory
	// Phase-2 fixpoint), so both issue:100 (settled) and the dependent issue:101
	// (unknown → 404, skipped) are read once each — two calls, no re-read.
	if ghState.issueCalls != 2 {
		t.Errorf("issueCalls = %d, want 2 (both items read once in Phase 1)", ghState.issueCalls)
	}
	if ghState.installCalls != 1 {
		t.Errorf("installCalls = %d, want 1 (installation resolved once and cached)", ghState.installCalls)
	}
}

// TestReconcileOnRead_RunlessAllHumanLed_CampaignSucceeds_E2E is the BINDING
// condition (opus low): a fully run-less, ALL-human-led campaign whose every
// item's issue is closed-as-completed rolls up to StateSucceeded through the GET
// /status read path in ONE read — proving the new campaign pending→succeeded
// edge terminates the campaign end-to-end with zero dispatched runs.
func TestReconcileOnRead_RunlessAllHumanLed_CampaignSucceeds_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
		101: {state: "closed", stateReason: "completed"},
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: gh})
	// Two INDEPENDENT run-less items (no depends_on): both deps-satisfied against
	// the initial done-set, so both settle in a single read.
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 2 {
		t.Errorf("rollup.Done = %v, want both items done", st.Rollup.Done)
	}
	if st.Campaign.State != string(campaign.StateSucceeded) {
		t.Errorf("campaign state = %q, want succeeded (pending→succeeded, run-less)", st.Campaign.State)
	}
	if st.NextAction.Action != "complete" {
		t.Errorf("next_action = %+v, want complete", st.NextAction)
	}
	if n := aud.count("campaign_issue_settled"); n != 2 {
		t.Errorf("campaign_issue_settled = %d, want 2", n)
	}
	if n := aud.count("campaign_advanced"); n != 1 {
		t.Errorf("campaign_advanced = %d, want 1 (pending→succeeded)", n)
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateSucceeded {
		t.Errorf("persisted campaign state = %q, want succeeded", got)
	}
}

// TestReconcileOnRead_RunlessClosedChain_ConvergesInSingleRead_E2E is the #1758
// regression: a run-less child C (issue:101) depends_on a run-less child D
// (issue:100), BOTH closed-as-completed. The pass must settle the WHOLE chain in
// ONE status read regardless of iteration order. C is seeded FIRST so that the
// old single-hop pass (done-set computed once, deps gated in the same loop)
// would skip C — its dep D not yet in the done-set when C is visited — and leave
// C phantom-pending until a later read/restart; the in-memory Phase-2 fixpoint
// instead settles D, adds its ref, then settles C in the same read. Asserts both
// reach succeeded with nil run_id, each emits a settled_via=issue_closed audit,
// the eligible slice holds no CLOSED issue, next_action never targets a closed
// item, and the campaign advances to succeeded.
func TestReconcileOnRead_RunlessClosedChain_ConvergesInSingleRead_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
		101: {state: "closed", stateReason: "completed"},
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: gh})
	// C (issue:101, depends_on D=issue:100) is seeded BEFORE D so it is iterated
	// first — proving the fixpoint converges independent of candidate order.
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	st := getCampaignStatusBody(t, s, c.ID)

	// Both C and D settled to succeeded with NO run_id in this single read.
	byRef := map[string]campaignItemResponse{}
	for _, it := range st.Items {
		byRef[it.IssueRef] = it
	}
	for _, ref := range []string{"issue:100", "issue:101"} {
		it, ok := byRef[ref]
		if !ok {
			t.Fatalf("item %s missing from status", ref)
		}
		if it.State != string(campaign.ItemStateSucceeded) {
			t.Errorf("item %s state = %q, want succeeded (chain converged in one read)", ref, it.State)
		}
		if it.RunID != nil {
			t.Errorf("item %s run_id = %v, want nil (run-less settle)", ref, it.RunID)
		}
	}

	// One settled audit per chain item, both the run-less variant — and the
	// PAYLOAD must be load-bearing: each item's audit is keyed to ITS issue_ref
	// and carries settled_via=issue_closed, state_reason=completed, and
	// outcome=succeeded, with NO run_id. Asserting only the count=2 would pass
	// even if the impl emitted audits without settled_via or for the wrong refs.
	if n := aud.count("campaign_issue_settled"); n != 2 {
		t.Fatalf("campaign_issue_settled = %d, want 2 (both chain items)", n)
	}
	byRefAudit := settledAuditPayloadsByRef(t, aud)
	for _, ref := range []string{"issue:100", "issue:101"} {
		p, ok := byRefAudit[ref]
		if !ok {
			t.Fatalf("no campaign_issue_settled audit for %s (want one per chain item)", ref)
		}
		if got := p["settled_via"]; got != "issue_closed" {
			t.Errorf("%s settled_via = %v, want issue_closed", ref, got)
		}
		if got := p["state_reason"]; got != "completed" {
			t.Errorf("%s state_reason = %v, want completed", ref, got)
		}
		if got := p["outcome"]; got != string(campaign.ItemStateSucceeded) {
			t.Errorf("%s outcome = %v, want succeeded", ref, got)
		}
		if _, hasRun := p["run_id"]; hasRun {
			t.Errorf("%s audit carries run_id = %v, want absent for a run-less settle", ref, p["run_id"])
		}
	}

	// Eligible-slice-never-CLOSED invariant: neither closed item is eligible, and
	// next_action never suggests starting a run on a closed item.
	for _, ref := range []string{"issue:100", "issue:101"} {
		if containsRef(st.Rollup.Eligible, ref) {
			t.Errorf("rollup.Eligible = %v, contains CLOSED item %s", st.Rollup.Eligible, ref)
		}
	}
	if st.NextAction.Action == "start_run" &&
		(st.NextAction.IssueRef == "issue:100" || st.NextAction.IssueRef == "issue:101") {
		t.Errorf("next_action = %+v, must not start_run a CLOSED item", st.NextAction)
	}

	// Whole chain settled → campaign advances to succeeded.
	if st.Campaign.State != string(campaign.StateSucceeded) {
		t.Errorf("campaign state = %q, want succeeded once all items settle", st.Campaign.State)
	}

	// The two-phase design resolves each item's closed-status exactly once — the
	// fixpoint is in-memory, so no O(n^2) GitHub calls.
	if ghState.issueCalls != 2 {
		t.Errorf("issueCalls = %d, want 2 (each item read once; fixpoint is in-memory)", ghState.issueCalls)
	}
	if ghState.installCalls != 1 {
		t.Errorf("installCalls = %d, want 1 (installation resolved once and cached)", ghState.installCalls)
	}
}

// TestGetCampaignStatus_ClosedItemSettlesWithUnsatisfiedDependency is the E72.24
// (#3563) behavioral proof that the #1558 depends_on gate is GONE: a run-less
// child C (issue:101) closed-as-completed whose dependency D (issue:100) is
// still OPEN settles on the FIRST poll.
//
// This test FAILS on the pre-change code, which held C non-terminal until D
// succeeded — the park the issue reports, unbounded when D is human-led-and-open
// or itself abandoned. The justification for settling anyway: the campaign DAG
// orders DISPATCH (which item may mint a RUN next) and a settle mints no run, so
// there is nothing to order against; C's delivery is a fact the forge already
// recorded.
//
// It also pins that dropping the gate does NOT make C dispatchable: C lands in
// rollup.done, and D — still open and unsettled — is what next_action names.
func TestGetCampaignStatus_ClosedItemSettlesWithUnsatisfiedDependency(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "open", stateReason: ""},            // D still OPEN — the unsatisfied dependency
		101: {state: "closed", stateReason: "completed"}, // C closed out of dep order
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: gh})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)

	// C settled on the FIRST poll despite its open dependency.
	if !containsRef(st.Rollup.Done, "issue:101") {
		t.Errorf("rollup.Done = %v, want to contain issue:101 (settled despite an open dependency)", st.Rollup.Done)
	}
	if containsRef(st.Rollup.Blocked, "issue:101") {
		t.Errorf("rollup.Blocked = %v, must NOT contain issue:101 (the #1558 depends_on gate is dropped)", st.Rollup.Blocked)
	}
	var cItemState, cResolvedBy string
	for _, it := range st.Items {
		if it.IssueRef == "issue:101" {
			cItemState, cResolvedBy = it.State, it.ResolvedBy
		}
	}
	if cItemState != string(campaign.ItemStateSucceeded) {
		t.Errorf("item issue:101 state = %q, want succeeded", cItemState)
	}
	if cResolvedBy != campaign.ResolvedByIssueClosed {
		t.Errorf("item issue:101 resolved_by = %q, want %q", cResolvedBy, campaign.ResolvedByIssueClosed)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Errorf("campaign_issue_settled = %d, want 1 (C settled)", n)
	}
	// D is untouched — an open issue is never a candidate — and it is what the
	// operator is pointed at, so the relaxation adds no spurious dispatch target.
	if !containsRef(st.Rollup.Eligible, "issue:100") {
		t.Errorf("rollup.Eligible = %v, want to contain issue:100 (D is open and dispatchable)", st.Rollup.Eligible)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:100" {
		t.Errorf("next_action = %+v, want start_run issue:100", st.NextAction)
	}
}

// TestGetCampaignStatus_SettledCancelledDoesNotUnblockDependents is the
// invariant the #3563 relaxation must NOT break: dropping the depends_on gate
// lets an ABANDONED item settle, and a dependent of a settled-CANCELLED item
// must still be BLOCKED. A cancelled ref never enters NextEligible's done-set,
// so nothing was delivered and nothing unblocks.
//
// Without this pin, a future "simplification" that folded a not_planned closure
// into succeeded would look correct to every other test here while silently
// dispatching work against a dependency nobody did.
func TestGetCampaignStatus_SettledCancelledDoesNotUnblockDependents(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "not_planned"}, // D abandoned
		101: {state: "open", stateReason: ""},              // C depends on D, still open
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: gh})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)

	// D settled CANCELLED.
	if !containsRef(st.Rollup.Cancelled, "issue:100") {
		t.Errorf("rollup.Cancelled = %v, want to contain issue:100 (not_planned settles cancelled)", st.Rollup.Cancelled)
	}
	if containsRef(st.Rollup.Done, "issue:100") {
		t.Errorf("rollup.Done = %v, must NOT contain issue:100 (an abandonment is not a delivery)", st.Rollup.Done)
	}
	// C stays BLOCKED — the invariant.
	if !containsRef(st.Rollup.Blocked, "issue:101") {
		t.Errorf("rollup.Blocked = %v, want to contain issue:101 (a cancelled dep unblocks nothing)", st.Rollup.Blocked)
	}
	if containsRef(st.Rollup.Eligible, "issue:101") {
		t.Errorf("rollup.Eligible = %v, must NOT contain issue:101 (its dependency was abandoned)", st.Rollup.Eligible)
	}
}

// TestReconcileOnRead_RunlessIssueOpen_NotSettled: an OPEN issue is not a
// completion — the item is left unsettled and no settle audit is emitted.
func TestReconcileOnRead_RunlessIssueOpen_NotSettled(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "open", stateReason: ""},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (open issue not settled)", st.Rollup.Done)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (open issue)", n)
	}
	if ghState.issueCalls != 1 {
		t.Errorf("issueCalls = %d, want 1 (issue was read then rejected)", ghState.issueCalls)
	}
}

// TestReconcileOnRead_RunlessIssueNotPlanned_SettlesCancelled is the E72.24
// (#3563) not_planned arm, REPLACING the pre-change assertion that a
// not_planned closure settled NOTHING (which is what parked such an item
// non-terminal forever). An abandonment IS a resolution — just not a delivery —
// so the item settles CANCELLED, carries resolved_by=issue_closed, lands in
// rollup.cancelled and NOT rollup.done, and is NOT offered for restart.
func TestReconcileOnRead_RunlessIssueNotPlanned_SettlesCancelled(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "not_planned"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (an abandonment is NOT a delivery)", st.Rollup.Done)
	}
	if !containsRef(st.Rollup.Cancelled, "issue:100") {
		t.Errorf("rollup.Cancelled = %v, want to contain issue:100", st.Rollup.Cancelled)
	}
	// The abandoned issue has no forward path: never surfaced as restartable.
	if st.NextAction.Action == "start_run" && st.NextAction.IssueRef == "issue:100" {
		t.Errorf("next_action = %+v, must not offer start_run for an abandoned issue", st.NextAction)
	}
	if len(st.Items) != 1 || st.Items[0].State != string(campaign.ItemStateCancelled) {
		t.Fatalf("items = %+v, want one cancelled item", st.Items)
	}
	if st.Items[0].ResolvedBy != campaign.ResolvedByIssueClosed {
		t.Errorf("resolved_by = %q, want %q", st.Items[0].ResolvedBy, campaign.ResolvedByIssueClosed)
	}
	if crepo.settleClosedIssueCalls != 1 {
		t.Errorf("settleClosedIssueCalls = %d, want 1 (the atomic class-A settle)", crepo.settleClosedIssueCalls)
	}
	// The audit reports the REAL state_reason and the durable marker.
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Fatalf("campaign_issue_settled = %d, want 1", n)
	}
	p := settledAuditPayload(t, aud)
	if p["state_reason"] != "not_planned" {
		t.Errorf("state_reason = %v, want not_planned (no longer hard-coded completed)", p["state_reason"])
	}
	if p["outcome"] != string(campaign.ItemStateCancelled) {
		t.Errorf("outcome = %v, want cancelled", p["outcome"])
	}
	if p["resolved_by"] != campaign.ResolvedByIssueClosed {
		t.Errorf("resolved_by = %v, want %q", p["resolved_by"], campaign.ResolvedByIssueClosed)
	}
	if _, ok := p["run_id"]; ok {
		t.Errorf("payload carries run_id = %v, want absent for a run-less settle", p["run_id"])
	}
}

// TestReconcileOnRead_RunlessNilGitHub_PassSkipped: with no GitHub client the
// run-less pass short-circuits — the item stays pending and the read still 200s.
func TestReconcileOnRead_RunlessNilGitHub_PassSkipped(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, AuditRepo: aud}) // GitHub + RunRepo nil
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (pass skipped, no GitHub)", st.Rollup.Done)
	}
	if it := crepo.itemsByCmp[c.ID][0]; it.State != campaign.ItemStatePending {
		t.Errorf("item state = %q, want pending (pass skipped)", it.State)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (GitHub unwired)", n)
	}
}

// TestReconcileOnRead_RunlessGetIssueError_StillReturns200: a GetIssue HTTP 500
// is logged-and-swallowed — the item is left pending and the read still 200s
// (best-effort, never fails the read).
func TestReconcileOnRead_RunlessGetIssueError_StillReturns200(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issuesStatus: http.StatusInternalServerError}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (GetIssue error swallowed)", st.Rollup.Done)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (GetIssue error)", n)
	}
	if ghState.issueCalls != 1 {
		t.Errorf("issueCalls = %d, want 1 (issue read attempted)", ghState.issueCalls)
	}
}

// TestReconcileOnRead_RunlessBadRepo_PassSkipped: a campaign whose repo is not
// in owner/name form is skipped before any GitHub call — the item is left
// unsettled and the read still 200s.
func TestReconcileOnRead_RunlessBadRepo_PassSkipped(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	// A repo string with no "/" fails splitRepoFullName.
	c := crepo.seedCampaignWithItems("not-a-valid-repo", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (bad repo, pass skipped)", st.Rollup.Done)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (bad repo)", n)
	}
	if ghState.issueCalls != 0 || ghState.installCalls != 0 {
		t.Errorf("GitHub calls = issue:%d install:%d, want 0/0 (skipped before any call)", ghState.issueCalls, ghState.installCalls)
	}
}

// TestReconcileOnRead_RunlessInstallResolveError_StillReturns200: an
// installation-resolution failure is logged-and-swallowed — the item is left
// pending and the read still 200s (no GetIssue is attempted).
func TestReconcileOnRead_RunlessInstallResolveError_StillReturns200(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installStatus: http.StatusInternalServerError, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID) // asserts 200 internally
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (install-resolve error swallowed)", st.Rollup.Done)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (install-resolve error)", n)
	}
	if ghState.installCalls != 1 || ghState.issueCalls != 0 {
		t.Errorf("GitHub calls = install:%d issue:%d, want install:1 issue:0 (no GetIssue after resolve failure)", ghState.installCalls, ghState.issueCalls)
	}
}

// TestReconcileOnRead_RunlessNonIssueRef_Skipped: an item whose ref is not
// issue:N (e.g. a Jira key) has no GitHub issue to read — it is skipped BEFORE
// any GitHub call (no installation resolve, no GetIssue).
func TestReconcileOnRead_RunlessNonIssueRef_Skipped(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("jira:ABC-1", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (non issue:N ref skipped)", st.Rollup.Done)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (non-issue ref)", n)
	}
	if ghState.issueCalls != 0 || ghState.installCalls != 0 {
		t.Errorf("GitHub calls = issue:%d install:%d, want 0/0 (skipped before any call)", ghState.issueCalls, ghState.installCalls)
	}
}

// seedTerminalRun inserts a run in the given terminal state into rrepo and
// returns its id, so a class-B (out-of-band terminal) item can carry a faithful
// run link. The settle path never reads the run (the item's terminal state
// already reflects it), but the link is real so the retained-provenance
// assertion is meaningful.
func seedTerminalRun(t *testing.T, rrepo *fakeRepo, state run.State) uuid.UUID {
	t.Helper()
	id := uuid.New()
	now := time.Now().UTC()
	rrepo.mu.Lock()
	rrepo.runs[id] = &run.Run{
		ID:            id,
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		TriggerSource: run.TriggerCLI,
		State:         state,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	rrepo.mu.Unlock()
	return id
}

// cItemWithRun builds a campaign item fixture linked to runID (a class-B
// out-of-band-terminal item carries a run link even in its terminal state).
func cItemWithRun(ref string, deps []string, state campaign.ItemState, runID uuid.UUID) *campaign.Item {
	it := cItem(ref, deps, state)
	it.RunID = &runID
	return it
}

// TestReconcileOnRead_OutOfBandTerminal_CancelledDelivered_SettlesAndUnblocks_E2E
// is the #2029 headline cross-boundary path (class B): a CANCELLED item whose
// linked run went terminal-non-succeeded but whose GitHub issue is now
// closed-as-completed (delivered out-of-band) settles succeeded on a status read
// via SettleCampaignItemOutOfBand, its dependent unblocks in the SAME response,
// and the campaign_issue_settled audit carries settled_via=issue_closed AND the
// retained run_id (the field that distinguishes this arm from the run-less arm).
// Directly pins the binding condition's user-visible regression: after the
// settle, next_action targets the DEPENDENT, never a start_run/restart of the
// closed, delivered item.
func TestReconcileOnRead_OutOfBandTerminal_CancelledDelivered_SettlesAndUnblocks_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	rrepo := newFakeRepo()
	runID := seedTerminalRun(t, rrepo, run.StateCancelled)
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"}, // delivered out-of-band
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: gh})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateCancelled, runID),
		cItem("issue:101", []string{"issue:100"}, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)

	// issue:100 settled succeeded (Done), run link RETAINED (provenance).
	byRef := map[string]campaignItemResponse{}
	for _, it := range st.Items {
		byRef[it.IssueRef] = it
	}
	if got := byRef["issue:100"]; got.State != string(campaign.ItemStateSucceeded) {
		t.Errorf("item issue:100 state = %q, want succeeded (out-of-band settle)", got.State)
	}
	if got := byRef["issue:100"]; got.RunID == nil || *got.RunID != runID {
		t.Errorf("item issue:100 run_id = %v, want %s retained (provenance)", got.RunID, runID)
	}
	if len(st.Rollup.Done) != 1 || st.Rollup.Done[0] != "issue:100" {
		t.Errorf("rollup.Done = %v, want [issue:100] after out-of-band settle", st.Rollup.Done)
	}
	// The wedge cleared: the settled item is no longer offered for restart, and
	// its dependent unblocked.
	if containsRef(st.Rollup.Cancelled, "issue:100") {
		t.Errorf("rollup.Cancelled = %v, must NOT contain the settled issue:100", st.Rollup.Cancelled)
	}
	if len(st.Rollup.Eligible) != 1 || st.Rollup.Eligible[0] != "issue:101" {
		t.Errorf("rollup.Eligible = %v, want [issue:101] (dependent unblocked)", st.Rollup.Eligible)
	}
	// Binding condition: next_action targets the DEPENDENT, never a
	// start_run/restart of the closed, delivered issue:100.
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:101" {
		t.Errorf("next_action = %+v, want start_run issue:101 (dependent)", st.NextAction)
	}
	if st.NextAction.IssueRef == "issue:100" {
		t.Errorf("next_action targets the settled issue:100 = %+v, want it NEVER offered for start_run/restart", st.NextAction)
	}

	// Exactly one settle audit, class B: settled_via=issue_closed AND run_id present.
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Fatalf("campaign_issue_settled = %d, want 1", n)
	}
	p := settledAuditPayload(t, aud)
	if p["settled_via"] != "issue_closed" {
		t.Errorf("settled_via = %v, want issue_closed", p["settled_via"])
	}
	if p["state_reason"] != "completed" {
		t.Errorf("state_reason = %v, want completed", p["state_reason"])
	}
	if p["outcome"] != "succeeded" {
		t.Errorf("outcome = %v, want succeeded", p["outcome"])
	}
	if got, ok := p["run_id"].(string); !ok || got != runID.String() {
		t.Errorf("payload run_id = %v (ok=%v), want %s present (out-of-band-terminal marker)", p["run_id"], ok, runID)
	}
	// The class-B settle went through the guard-bypassing repo method exactly once.
	if crepo.settleOOBCalls != 1 {
		t.Errorf("settleOOBCalls = %d, want 1 (class-B bypass method)", crepo.settleOOBCalls)
	}
}

// TestReconcileOnRead_OutOfBandTerminal_SingleItem_NextActionComplete_E2E is the
// purest form of the binding condition (#2029): a SINGLE delivered-out-of-band
// cancelled item, no dependents. BEFORE the fix the campaign wedges — the item
// stays cancelled, its rollup keeps it Restartable, and next_action wrongly
// advises start_run (restart) on the closed issue. AFTER the fix the status read
// settles it succeeded and next_action for the settled item is COMPLETE — the
// item is no longer offered start_run and no restart is advised.
func TestReconcileOnRead_OutOfBandTerminal_SingleItem_NextActionComplete_E2E(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	rrepo := newFakeRepo()
	runID := seedTerminalRun(t, rrepo, run.StateCancelled)
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateCancelled, runID),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)

	// The settled item: succeeded, in Done, NOT offered for restart.
	if len(st.Rollup.Done) != 1 || st.Rollup.Done[0] != "issue:100" {
		t.Errorf("rollup.Done = %v, want [issue:100]", st.Rollup.Done)
	}
	if containsRef(st.Rollup.Cancelled, "issue:100") {
		t.Errorf("rollup.Cancelled = %v, must NOT contain the settled item", st.Rollup.Cancelled)
	}
	// Binding condition, pinned directly: next_action is complete (not
	// start_run/restart of the closed issue).
	if st.NextAction.Action != "complete" {
		t.Errorf("next_action = %+v, want complete (settled item never restarted)", st.NextAction)
	}
	if st.NextAction.Action == "start_run" {
		t.Errorf("next_action = %+v, must NOT advise start_run/restart of the delivered issue", st.NextAction)
	}
	// Whole campaign settled → succeeded.
	if st.Campaign.State != string(campaign.StateSucceeded) {
		t.Errorf("campaign state = %q, want succeeded once the sole item settles", st.Campaign.State)
	}
	if crepo.settleOOBCalls != 1 {
		t.Errorf("settleOOBCalls = %d, want 1", crepo.settleOOBCalls)
	}
}

// TestReconcileOnRead_OutOfBandTerminal_NotPlanned_NotSettled is the class-B
// not_planned guard: a cancelled, run-linked item whose issue is closed as
// NOT_PLANNED is an abandonment, not a delivery — it must stay cancelled, emit no
// settle audit, and never invoke the bypass method (the closed-as-completed-only
// guard is unchanged for class B).
func TestReconcileOnRead_OutOfBandTerminal_NotPlanned_NotSettled(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	rrepo := newFakeRepo()
	runID := seedTerminalRun(t, rrepo, run.StateCancelled)
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "not_planned"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateCancelled, runID),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)

	if len(st.Rollup.Done) != 0 {
		t.Errorf("rollup.Done = %v, want empty (not_planned not settled)", st.Rollup.Done)
	}
	for _, it := range st.Items {
		if it.IssueRef == "issue:100" && it.State != string(campaign.ItemStateCancelled) {
			t.Errorf("item issue:100 state = %q, want cancelled (not_planned left unsettled)", it.State)
		}
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0 (not_planned closure)", n)
	}
	if crepo.settleOOBCalls != 0 {
		t.Errorf("settleOOBCalls = %d, want 0 (bypass method never invoked for not_planned)", crepo.settleOOBCalls)
	}
}

// TestReconcileOnRead_OutOfBandTerminal_FailedDelivered_Settles is the class-B
// failed-run variant: a FAILED (not cancelled) item whose issue is
// closed-as-completed settles succeeded the same way — the bypass admits both
// terminal-non-succeeded from-states, with run_id retained.
func TestReconcileOnRead_OutOfBandTerminal_FailedDelivered_Settles(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	rrepo := newFakeRepo()
	runID := seedTerminalRun(t, rrepo, run.StateFailed)
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateFailed, runID),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)

	byRef := map[string]campaignItemResponse{}
	for _, it := range st.Items {
		byRef[it.IssueRef] = it
	}
	if got := byRef["issue:100"]; got.State != string(campaign.ItemStateSucceeded) {
		t.Errorf("item issue:100 state = %q, want succeeded (failed→succeeded out-of-band)", got.State)
	}
	if got := byRef["issue:100"]; got.RunID == nil || *got.RunID != runID {
		t.Errorf("item issue:100 run_id = %v, want %s retained", got.RunID, runID)
	}
	if n := aud.count("campaign_issue_settled"); n != 1 {
		t.Fatalf("campaign_issue_settled = %d, want 1", n)
	}
	p := settledAuditPayload(t, aud)
	if p["settled_via"] != "issue_closed" {
		t.Errorf("settled_via = %v, want issue_closed", p["settled_via"])
	}
	if got, ok := p["run_id"].(string); !ok || got != runID.String() {
		t.Errorf("payload run_id = %v (ok=%v), want %s present", p["run_id"], ok, runID)
	}
	if crepo.settleOOBCalls != 1 {
		t.Errorf("settleOOBCalls = %d, want 1", crepo.settleOOBCalls)
	}
}

// TestCampaignDecomposedParent_ChildrenBindOwnSlice_E2E is the #1721 cross-
// boundary regression pinning THIS run's shape. It spans two files: run creation
// in runs.go (StartRunForCampaignIssue mints a campaign parent whose IssueContext
// is nil — the GitHub fake serves the install + spec but not the issue, so
// hydration degrades to nil) and the prompt-serving handler in prompt.go (each
// decomposed child's implement prompt narrows to its OWN slice by the persisted
// SliceIndex). Before the fix, a nil-IssueContext parent broke the sub-plan title
// match and every child silently inherited the parent's full scope (reopening
// #1669); the assertion is that no child's served scope_files equal the parent
// union.
//
// The fan-out children are inserted directly (the in-memory promptRunRepo cannot
// run the real orchestrator, which the fanout_test.go SliceIndex pin covers) with
// the exact fields orchestrator.fanoutIfDecomposed persists: DecomposedFrom +
// ParentRunID + a distinct SliceIndex, and a nil IssueContext.
func TestCampaignDecomposedParent_ChildrenBindOwnSlice_E2E(t *testing.T) {
	rr := newPromptRunRepo()
	art := newFakeArtifactRepo()
	sf := newSigningFake()
	// GitHub fake serves installation + workflow spec (so StartRunForCampaignIssue
	// reaches CreateRunForTrigger) but NOT the issue endpoint — so the #1721
	// hydration degrades to a nil IssueContext, the campaign-minted regression
	// shape.
	fake := newFakeGitHubForRuns(gatedSpecYAML)
	ghSrv := fake.server(t)
	gh := &githubclient.Client{
		BaseURL: ghSrv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: rr, ArtifactRepo: art, SigningRepo: sf, GitHub: gh})
	s.promptIssueGetterOverride = &stubIssueGetter{}

	// runs.go boundary: mint the campaign parent run.
	parent, err := s.StartRunForCampaignIssue(context.Background(), StartRunForCampaignIssueParams{
		Repo:       "kuhlman-labs/fishhawk",
		IssueRef:   "issue:100",
		WorkflowID: "feature_change",
		RunnerKind: "local",
	})
	if err != nil {
		t.Fatalf("StartRunForCampaignIssue: %v", err)
	}
	if parent.IssueContext != nil {
		t.Fatalf("parent.IssueContext = %+v, want nil (campaign-minted regression shape)", parent.IssueContext)
	}

	// Locate the parent's plan stage (seeded from gatedSpecYAML's feature_change).
	var planStageID uuid.UUID
	for _, st := range rr.stagesByRunID[parent.ID] {
		if st.Type == run.StageTypePlan {
			planStageID = st.ID
		}
	}
	if planStageID == uuid.Nil {
		t.Fatalf("parent has no plan stage; stages=%+v", rr.stagesByRunID[parent.ID])
	}

	// Seed the approved decomposed plan: full union of three disjoint slices.
	parentPlan := &plan.Plan{
		PlanVersion: "standard_v1",
		Summary:     "parent plan",
		Scope: plan.Scope{Files: []plan.ScopeFile{
			{Path: "pkg/a/a.go", Operation: plan.FileOpModify},
			{Path: "pkg/b/b.go", Operation: plan.FileOpModify},
			{Path: "pkg/c/c.go", Operation: plan.FileOpModify},
		}},
		Verification: plan.Verification{TestStrategy: "ts", RollbackPlan: "rb"},
		Decomposition: &plan.Decomposition{
			Rationale: "scope split",
			SubPlans: []plan.SubPlanSummary{
				{Title: "Part A", ScopeHint: "A", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/a/a.go", Operation: plan.FileOpModify}}}},
				{Title: "Part B", ScopeHint: "B", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/b/b.go", Operation: plan.FileOpModify}}}},
				{Title: "Part C", ScopeHint: "C", Scope: &plan.Scope{Files: []plan.ScopeFile{{Path: "pkg/c/c.go", Operation: plan.FileOpModify}}}},
			},
		},
	}
	planBytes, err := json.Marshal(parentPlan)
	if err != nil {
		t.Fatalf("marshal parent plan: %v", err)
	}
	sv := "standard_v1"
	if _, err := art.Create(context.Background(), artifact.CreateParams{
		StageID:       planStageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &sv,
		Content:       planBytes,
	}); err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}

	parentUnion := map[string]bool{"pkg/a/a.go": true, "pkg/b/b.go": true, "pkg/c/c.go": true}
	wantSlice := []string{"pkg/a/a.go", "pkg/b/b.go", "pkg/c/c.go"}

	// Simulate the fan-out: mint one implement-only child per slice with the exact
	// linkage fields the orchestrator persists — DecomposedFrom + ParentRunID + a
	// distinct SliceIndex, nil IssueContext.
	for i := range parentPlan.Decomposition.SubPlans {
		childID := uuid.New()
		implID := uuid.New()
		idx := i
		parentID := parent.ID
		rr.getRuns[childID] = &run.Run{
			ID:             childID,
			Repo:           parent.Repo,
			WorkflowID:     "feature_change",
			TriggerSource:  run.TriggerGitHubIssue,
			ParentRunID:    &parentID,
			DecomposedFrom: &parentID,
			SliceIndex:     &idx,
			IssueContext:   nil, // inherited from the nil-IssueContext parent
		}
		implStage := &run.Stage{ID: implID, RunID: childID, Type: run.StageTypeImplement, State: run.StageStatePending}
		rr.stagesByRunID[childID] = []*run.Stage{implStage}
		rr.getStages[implID] = implStage

		// prompt.go boundary: fetch the child's implement prompt.
		priv, _ := sf.issue(t, childID)
		w := promptRequest(t, s, childID, implID, priv, "")
		if w.Code != http.StatusOK {
			t.Fatalf("slice %d: prompt status = %d, want 200:\n%s", i, w.Code, w.Body.String())
		}
		var resp promptResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("slice %d: decode: %v", i, err)
		}
		got := make([]string, 0, len(resp.ScopeFiles))
		for _, f := range resp.ScopeFiles {
			got = append(got, f.Path)
		}
		// The child owns exactly its one slice file plus the coupled _test.go.
		want := []string{wantSlice[i], strings.TrimSuffix(wantSlice[i], ".go") + "_test.go"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("slice %d: scope_files = %v, want its own slice %v", i, got, want)
		}
		// And crucially: the served scope is NEVER the parent's full union.
		if len(got) == len(parentUnion) {
			allInUnion := true
			for _, p := range got {
				if !parentUnion[p] {
					allInUnion = false
					break
				}
			}
			if allInUnion {
				t.Errorf("slice %d: child served the parent's full union %v — the #1721 regression", i, got)
			}
		}
	}
}

// --- per-account audit stamping (ADR-057 / #1828) ---

// TestEmitCampaignAudit_StampsIdentityAccount pins the campaign handlers'
// account source: every emitCampaignAudit site is request-triggered, so the
// caller Identity's account selects the run-less chain partition; a caller
// with no account binding lands on the untenanted NULL partition.
func TestEmitCampaignAudit_StampsIdentityAccount(t *testing.T) {
	acct := uuid.New()
	rec := &campaignAuditRecorder{}
	s := New(Config{AuditRepo: rec})

	bound := context.WithValue(context.Background(), ctxKeyIdentity,
		Identity{Subject: "github:alice", AccountID: acct.String()})
	s.emitCampaignAudit(bound, categoryCampaignAdvanced, map[string]any{"campaign_id": "c1"})
	s.emitCampaignAudit(context.Background(), categoryCampaignAdvanced, map[string]any{"campaign_id": "c2"})

	if len(rec.entries) != 2 {
		t.Fatalf("audit entries = %d, want 2", len(rec.entries))
	}
	if rec.entries[0].AccountID == nil || *rec.entries[0].AccountID != acct {
		t.Fatalf("bound-identity entry AccountID = %v, want %s", rec.entries[0].AccountID, acct)
	}
	if rec.entries[1].AccountID != nil {
		t.Fatalf("identityless entry AccountID = %s, want nil (untenanted)", *rec.entries[1].AccountID)
	}
}

// --- Repo-scoped campaign visibility (#2071) ---

// seedCampaignOnRepo inserts a campaign on repoName directly into the fake.
func seedCampaignOnRepo(f *fakeCampaignRepo, repoName string, createdAt time.Time) *campaign.Campaign {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &campaign.Campaign{
		ID: uuid.New(), Repo: repoName, EpicRef: "issue:1",
		State: campaign.StatePending, PausePolicy: campaign.PausePolicyPauseCampaign,
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	f.campaigns[c.ID] = c
	return c
}

func campaignVisibilityServer(f *fakeCampaignRepo, vis RepoVisibility, role string) *Server {
	return New(Config{Addr: "127.0.0.1:0", CampaignRepo: f,
		AccountRoles: fakeAccountRoles{role: role}, RepoVisibility: vis})
}

// TestListCampaigns_RepoVisibilityFiltersPage mirrors handleListRuns: the
// member view is narrowed, the admin bypasses (mode f), an unwired mirror
// changes nothing (mode g), and a store fault 503s (mode h).
func TestListCampaigns_RepoVisibilityFiltersPage(t *testing.T) {
	t0 := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	newRepo := func() *fakeCampaignRepo {
		f := newFakeCampaignRepo()
		seedCampaignOnRepo(f, "acme/app", t0)
		seedCampaignOnRepo(f, "other/secret", t0.Add(time.Second))
		return f
	}
	list := func(t *testing.T, s *Server) ([]string, *httptest.ResponseRecorder) {
		t.Helper()
		req := withIdentity(httptest.NewRequest(http.MethodGet, "/v0/campaigns", nil), memberIdentity())
		rec := httptest.NewRecorder()
		s.handleListCampaigns(rec, req)
		if rec.Code != http.StatusOK {
			return nil, rec
		}
		var got struct {
			Items []campaignResponse `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		var repos []string
		for _, it := range got.Items {
			repos = append(repos, it.Repo)
		}
		return repos, rec
	}

	t.Run("member sees only readable repos", func(t *testing.T) {
		s := campaignVisibilityServer(newRepo(),
			newFakeRepoVisibility(map[string]bool{"acme/app": true}), account.RoleMember)
		repos, rec := list(t, s)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(repos) != 1 || repos[0] != "acme/app" {
			t.Fatalf("repos = %v, want [acme/app]", repos)
		}
	})

	t.Run("mode f: admin sees every repo", func(t *testing.T) {
		s := campaignVisibilityServer(newRepo(),
			newFakeRepoVisibility(map[string]bool{"acme/app": true}), account.RoleAdmin)
		if repos, _ := list(t, s); len(repos) != 2 {
			t.Fatalf("repos = %v, want both", repos)
		}
	})

	t.Run("mode g: no mirror wired lists everything", func(t *testing.T) {
		s := campaignVisibilityServer(newRepo(), nil, account.RoleMember)
		if repos, _ := list(t, s); len(repos) != 2 {
			t.Fatalf("repos = %v, want both", repos)
		}
	})

	t.Run("mode h: store fault 503s the page", func(t *testing.T) {
		vis := &fakeRepoVisibility{visible: map[string]bool{}, err: fmt.Errorf("db down")}
		s := campaignVisibilityServer(newRepo(), vis, account.RoleMember)
		_, rec := list(t, s)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body %s", rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec, "service_unavailable")
	})
}

// TestCampaignPointReads_RepoVisibility covers the three campaign point reads
// the run-scoped middleware does NOT wrap: each 403s repo_forbidden for a
// non-visible repo and clears for an admin (mode f).
func TestCampaignPointReads_RepoVisibility(t *testing.T) {
	routes := []struct {
		name   string
		invoke func(s *Server, w http.ResponseWriter, r *http.Request)
		path   string
	}{
		{name: "GET /v0/campaigns/{id}", path: "/v0/campaigns/",
			invoke: func(s *Server, w http.ResponseWriter, r *http.Request) { s.handleGetCampaign(w, r) }},
		{name: "GET /v0/campaigns/{id}/items", path: "/v0/campaigns/",
			invoke: func(s *Server, w http.ResponseWriter, r *http.Request) { s.handleListCampaignItems(w, r) }},
		{name: "GET /v0/campaigns/{id}/status", path: "/v0/campaigns/",
			invoke: func(s *Server, w http.ResponseWriter, r *http.Request) { s.handleGetCampaignStatus(w, r) }},
	}
	for _, rt := range routes {
		t.Run(rt.name+" denies a non-visible repo", func(t *testing.T) {
			f := newFakeCampaignRepo()
			c := seedCampaignOnRepo(f, "other/secret", time.Now().UTC())
			s := campaignVisibilityServer(f, newFakeRepoVisibility(map[string]bool{}), account.RoleMember)
			req := httptest.NewRequest(http.MethodGet, rt.path+c.ID.String(), nil)
			req.SetPathValue("campaign_id", c.ID.String())
			rec := httptest.NewRecorder()
			rt.invoke(s, rec, withIdentity(req, memberIdentity()))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body %s", rec.Code, rec.Body.String())
			}
			assertErrorCode(t, rec, "repo_forbidden")
		})
		t.Run(rt.name+" mode f: admin bypass", func(t *testing.T) {
			f := newFakeCampaignRepo()
			c := seedCampaignOnRepo(f, "other/secret", time.Now().UTC())
			s := campaignVisibilityServer(f, newFakeRepoVisibility(map[string]bool{}), account.RoleAdmin)
			req := httptest.NewRequest(http.MethodGet, rt.path+c.ID.String(), nil)
			req.SetPathValue("campaign_id", c.ID.String())
			rec := httptest.NewRecorder()
			rt.invoke(s, rec, withIdentity(req, memberIdentity()))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// --- #2355: reconcile-on-read autonomy refresh + cancel verb ---

// newAutonomyRefreshServer wires a Server with the fake campaign repo, a run
// repo, a recording audit repo, and the runlessGitHub stub (which now serves
// issue labels) so the reconcile-on-read autonomy refresh (#2355) is exercised.
func newAutonomyRefreshServer(t *testing.T, crepo *fakeCampaignRepo, ghState *runlessGitHub) (*Server, *campaignAuditRecorder) {
	t.Helper()
	aud := &campaignAuditRecorder{}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: gh})
	return s, aud
}

// TestGetCampaignStatus_RefreshesStaleAutonomyEndToEnd is the headline
// cross-boundary done-means for half 1 (#2355): a campaign whose item is stored
// autonomy:low, whose GitHub issue now carries autonomy:medium, moves on a status
// read from rollup.human_led to rollup.eligible with next_action start_run, AND
// the re-read DB row carries "medium". It drives GET /status through the REAL
// Postgres campaign repository so the seam from label parse -> column -> rollup is
// proven, not just each end.
//
// COUNTERFACTUAL (#2355 condition 6 / plan cf-1): deleting the
// SetCampaignItemAutonomy call in refreshItemAutonomyFromIssues turns this RED —
// and because the control's effect is COMMITTED STATE, the test reads the
// campaign_items row after the response returns, not only the response body.
func TestGetCampaignStatus_RefreshesStaleAutonomyEndToEnd(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)
	ctx := context.Background()

	c, err := repo.CreateCampaign(ctx, campaign.CreateCampaignParams{Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99"})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	item, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{
		CampaignID: c.ID, IssueRef: "issue:100", Autonomy: "low",
	})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}

	// The issue is OPEN (so the settle pass never fires) but relabelled medium.
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "open", labels: []string{"type:feature", "autonomy:medium"}},
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: repo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}, GitHub: gh})

	st := getCampaignStatusBody(t, s, c.ID)
	// Wire rollup: the ref left human_led and entered eligible; next_action start_run.
	if containsRefTest(st.Rollup.HumanLed, "issue:100") {
		t.Errorf("rollup.HumanLed still contains issue:100 = %v; refresh should have moved it", st.Rollup.HumanLed)
	}
	if !containsRefTest(st.Rollup.Eligible, "issue:100") {
		t.Errorf("rollup.Eligible = %v, want it to contain issue:100 after refresh", st.Rollup.Eligible)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:100" {
		t.Errorf("next_action = %+v, want start_run issue:100", st.NextAction)
	}
	// COMMITTED STATE: re-read the DB row and assert the persisted tier is medium.
	got, err := repo.GetCampaignItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("re-read item: %v", err)
	}
	if got.Autonomy != "medium" {
		t.Errorf("persisted autonomy = %q, want medium (committed refresh)", got.Autonomy)
	}
}

// TestGetCampaignStatus_RefreshesAutonomyOnRunlessTerminalItem is the
// union-widening counterfactual (#2355, plan cf-6). A RUN-LESS failed item
// (RunID nil) is OUTSIDE the settle classes A/B — the pre-#2355 fetch set — but
// INSIDE the autonomy-relevant set, so only the widened fetch reaches it. Stored
// autonomy:low keeps it in rollup.failed; the issue carries autonomy:medium, so
// the refresh moves it to restartable (still riding the failed wire slice, its
// own state, #5267) with next_action start_run. Reverting the Phase-1 fetch gate
// to isClassA||isClassB leaves the item unfetched, unrefreshed and not
// restartable, so next_action is not start_run — RED.
//
// (The plan named this ...RunLinkedTerminalItem; a run-LINKED terminal item is
// class B and would still be fetched under the reverted gate, so the counterfactual
// requires a RUN-LESS terminal item — documented in the PR notes.)
func TestGetCampaignStatus_RefreshesAutonomyOnRunlessTerminalItem(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)
	ctx := context.Background()

	c, err := repo.CreateCampaign(ctx, campaign.CreateCampaignParams{Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99"})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	item, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{
		CampaignID: c.ID, IssueRef: "issue:100", Autonomy: "low",
	})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	// Drive it run-less failed (pending -> failed keeps RunID nil).
	if _, err := repo.TransitionCampaignItem(ctx, item.ID, campaign.ItemStateFailed); err != nil {
		t.Fatalf("transition item to failed: %v", err)
	}

	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "open", labels: []string{"autonomy:medium"}},
	}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: repo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}, GitHub: gh})

	st := getCampaignStatusBody(t, s, c.ID)
	// A restartable failed item rides the failed wire slice of its own state
	// (#5267), never cancelled.
	if !containsRefTest(st.Rollup.Failed, "issue:100") {
		t.Errorf("rollup.Failed = %v, want issue:100 (a restartable failed item rides failed, #5267)", st.Rollup.Failed)
	}
	if containsRefTest(st.Rollup.Cancelled, "issue:100") {
		t.Errorf("rollup.Cancelled = %v, must not contain issue:100 (a failed item is never shown as cancelled, #5267)", st.Rollup.Cancelled)
	}
	// The widened refresh makes it restartable, so next_action is start_run.
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:100" {
		t.Errorf("next_action = %+v, want start_run issue:100 (widened refresh should divert it to restartable)", st.NextAction)
	}
	got, err := repo.GetCampaignItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("re-read item: %v", err)
	}
	if got.Autonomy != "medium" {
		t.Errorf("persisted autonomy = %q, want medium", got.Autonomy)
	}
}

// containsRefTest reports whether ref is in refs (test-local helper).
func containsRefTest(refs []string, ref string) bool {
	for _, r := range refs {
		if r == ref {
			return true
		}
	}
	return false
}

// seedHumanLedItemCampaign seeds a running campaign with a single run-less,
// deps-satisfied autonomy:low item — the human-led shape whose tier the refresh
// re-reads. Returns the campaign.
func seedHumanLedItemCampaign(f *fakeCampaignRepo, repoName string) *campaign.Campaign {
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"}
	c := f.seedCampaignWithItems(repoName, "issue:99", []*campaign.Item{item})
	c.State = campaign.StateRunning
	return c
}

// assertHumanLedUnrefreshed asserts a status read still returned 200 with the
// item in human_led (the pre-existing tier), proving the refresh's best-effort
// guard never failed the read and never changed the tier.
func assertHumanLedUnrefreshed(t *testing.T, st campaignStatusBody) {
	t.Helper()
	if !containsRefTest(st.Rollup.HumanLed, "issue:100") {
		t.Errorf("rollup.HumanLed = %v, want issue:100 (tier left unrefreshed)", st.Rollup.HumanLed)
	}
}

// TestRefreshAutonomy_NilGitHubClientSkips: GitHub unwired -> refresh skipped,
// read still 200 with the stored tier.
func TestRefreshAutonomy_NilGitHubClientSkips(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "kuhlman-labs/fishhawk")
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}}) // GitHub nil
	st := getCampaignStatusBody(t, s, c.ID)
	assertHumanLedUnrefreshed(t, st)
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (no GitHub, no refresh)", crepo.setAutonomyCalls)
	}
}

// TestRefreshAutonomy_RepoNotOwnerNameSkips: a repo not in owner/name form -> the
// settle+refresh pass short-circuits, read still 200.
func TestRefreshAutonomy_RepoNotOwnerNameSkips(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "not-a-valid-repo")
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:medium"}}}}
	s, _ := newAutonomyRefreshServer(t, crepo, ghState)
	st := getCampaignStatusBody(t, s, c.ID)
	assertHumanLedUnrefreshed(t, st)
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (bad repo, pass skipped)", crepo.setAutonomyCalls)
	}
}

// TestRefreshAutonomy_InstallationResolveErrorSkips: the installation resolve
// fails -> the whole pass is skipped, read still 200.
func TestRefreshAutonomy_InstallationResolveErrorSkips(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "kuhlman-labs/fishhawk")
	ghState := &runlessGitHub{installStatus: http.StatusInternalServerError, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:medium"}}}}
	s, _ := newAutonomyRefreshServer(t, crepo, ghState)
	st := getCampaignStatusBody(t, s, c.ID)
	assertHumanLedUnrefreshed(t, st)
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (install error, pass skipped)", crepo.setAutonomyCalls)
	}
}

// TestRefreshAutonomy_GetIssueErrorLeavesTierUnchanged: a GetIssue error leaves
// the item out of the fetched map, so it is not refreshed; read still 200.
func TestRefreshAutonomy_GetIssueErrorLeavesTierUnchanged(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "kuhlman-labs/fishhawk")
	ghState := &runlessGitHub{installID: 4242, issuesStatus: http.StatusInternalServerError, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:medium"}}}}
	s, _ := newAutonomyRefreshServer(t, crepo, ghState)
	st := getCampaignStatusBody(t, s, c.ID)
	assertHumanLedUnrefreshed(t, st)
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (GetIssue error, no refresh)", crepo.setAutonomyCalls)
	}
}

// TestRefreshAutonomy_UnparseableIssueRefSkips: a non issue:N ref (a Jira key) has
// no GitHub issue, so it is never fetched or refreshed; read still 200.
func TestRefreshAutonomy_UnparseableIssueRefSkips(t *testing.T) {
	crepo := newFakeCampaignRepo()
	item := &campaign.Item{IssueRef: "PROJ-42", State: campaign.ItemStatePending, Autonomy: "low"}
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StateRunning
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{}}
	s, _ := newAutonomyRefreshServer(t, crepo, ghState)
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String()+"/status", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (non issue:N ref never fetched)", crepo.setAutonomyCalls)
	}
	if ghState.issueCalls != 0 {
		t.Errorf("issueCalls = %d, want 0 (a Jira key triggers no GitHub read)", ghState.issueCalls)
	}
}

// TestRefreshAutonomy_UnchangedTierPerformsNoWrite: when the issue's tier matches
// the stored tier, the refresh performs ZERO SetCampaignItemAutonomy calls — the
// no-op-write guarantee. The item is stored autonomy:low and the issue carries
// autonomy:low.
func TestRefreshAutonomy_UnchangedTierPerformsNoWrite(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "kuhlman-labs/fishhawk")
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:low"}}}}
	s, _ := newAutonomyRefreshServer(t, crepo, ghState)
	st := getCampaignStatusBody(t, s, c.ID)
	assertHumanLedUnrefreshed(t, st)
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (tier unchanged -> no write)", crepo.setAutonomyCalls)
	}
	// The issue IS fetched (autonomy-relevant), but no write follows.
	if ghState.issueCalls != 1 {
		t.Errorf("issueCalls = %d, want 1 (fetched once, no write)", ghState.issueCalls)
	}
}

// TestRefreshAutonomy_SetAutonomyErrorNeverFailsTheRead: a SetCampaignItemAutonomy
// failure is swallowed — the status read still returns 200 with the stored tier.
func TestRefreshAutonomy_SetAutonomyErrorNeverFailsTheRead(t *testing.T) {
	crepo := newFakeCampaignRepo()
	crepo.setAutonomyErr = errInjected
	c := seedHumanLedItemCampaign(crepo, "kuhlman-labs/fishhawk")
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:medium"}}}}
	s, _ := newAutonomyRefreshServer(t, crepo, ghState)
	st := getCampaignStatusBody(t, s, c.ID)
	// The write was attempted (and failed), but the read still succeeded and the
	// tier is unchanged (the fake left it low because the write errored).
	assertHumanLedUnrefreshed(t, st)
	if crepo.setAutonomyCalls != 1 {
		t.Errorf("setAutonomyCalls = %d, want 1 (attempted once, errored)", crepo.setAutonomyCalls)
	}
}

// TestGetCampaignStatus_RefreshDeniedCallerCannotWrite is the explicit
// visibility-gate assertion (#2355 condition 5): a caller who cannot see the repo
// is refused 403 repo_forbidden BEFORE the reconcile-on-read pass, so the GET
// performs NO durable autonomy write even though the issue carries a fresh tier.
func TestGetCampaignStatus_RefreshDeniedCallerCannotWrite(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "other/secret")
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:medium"}}}}
	gh := newRunlessGitHubClient(t, ghState)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{},
		GitHub: gh, AccountRoles: fakeAccountRoles{role: account.RoleMember},
		RepoVisibility: newFakeRepoVisibility(map[string]bool{})})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String()+"/status", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	rec := httptest.NewRecorder()
	s.handleGetCampaignStatus(rec, withIdentity(req, memberIdentity()))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec, "repo_forbidden")
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (denied caller must not drive the write)", crepo.setAutonomyCalls)
	}
	if ghState.issueCalls != 0 {
		t.Errorf("issueCalls = %d, want 0 (denied before any forge read)", ghState.issueCalls)
	}
}

// TestStartCampaignItemRun_RefreshesAutonomyBeforeGate is the start-verb targeted
// refresh (#2355, plan cf-5): a relabelled item (stored autonomy:low, issue now
// autonomy:medium) is NOT refused item_human_led — the verb re-reads the tier
// before the DAG gate and starts the run. Deleting the targeted refresh in
// handleStartCampaignItemRun turns this RED (the item is refused item_human_led).
func TestStartCampaignItemRun_RefreshesAutonomyBeforeGate(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := newFakeRepo()
	aud := &campaignAuditRecorder{}
	gh := autonomyStartGitHub(t, []string{"autonomy:medium"})
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: gh})
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"}
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — the relabelled item should start, not be refused item_human_led (body=%s)", w.Code, w.Body.String())
	}
	// The stored tier was refreshed to medium.
	if got := crepo.itemsByCmp[c.ID][0].Autonomy; got != "medium" {
		t.Errorf("item autonomy = %q, want medium (refreshed before gate)", got)
	}
}

// TestStartCampaignItemRun_HumanLedNotRelabelled_StillRefused: the fail-open
// control — when the issue still carries autonomy:low, the refresh is a no-op and
// the item is refused item_human_led exactly as today, with the discoverability
// remedy in the detail.
func TestStartCampaignItemRun_HumanLedNotRelabelled_StillRefused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	gh := autonomyStartGitHub(t, []string{"autonomy:low"})
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: gh})
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"}
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "item_human_led" {
		t.Errorf("code = %q, want item_human_led", code)
	}
	_ = details
}

// relistFakeRepo wraps the in-memory fakeCampaignRepo to (a) return SNAPSHOT
// copies from ListCampaignItemsForCampaign — breaking the fake's pointer aliasing
// so a stale post-refresh slice actually carries the PRE-refresh tier, exactly as
// the real Postgres repo's value rows do — and (b) fail that list on precisely the
// failOnCall-th call. Together they reproduce the start verb's relist-error-after-
// change branch WITHOUT the campaign_items.run_id foreign key a real Postgres repo
// would impose on the mint/link that follows the gate (which is why the
// cross-boundary start tests run on the fake, not Postgres).
type relistFakeRepo struct {
	*fakeCampaignRepo
	failOnCall int
	calls      int
}

func (r *relistFakeRepo) ListCampaignItemsForCampaign(ctx context.Context, id uuid.UUID) ([]*campaign.Item, error) {
	r.calls++
	if r.calls == r.failOnCall {
		return nil, errInjected
	}
	items, err := r.fakeCampaignRepo.ListCampaignItemsForCampaign(ctx, id)
	if err != nil {
		return nil, err
	}
	// Snapshot each item so a later in-place storage mutation (the autonomy
	// refresh's SetCampaignItemAutonomy) is NOT visible through this returned slice
	// — mirroring Postgres value rows, and undoing the fake's aliasing that would
	// otherwise mask the stale-slice bug.
	out := make([]*campaign.Item, len(items))
	for i, it := range items {
		cp := *it
		out[i] = &cp
	}
	return out, nil
}

// TestStartCampaignItemRun_RefreshChangedButRelistFails_StillStarts is the fixup
// counterfactual for the relist-error-after-change branch (#2355 fixup). With
// snapshot list rows (relistFakeRepo, as the real repo behaves), a relabelled item
// (stored autonomy:low, issue now autonomy:medium) has its tier refreshed before
// the DAG gate, but the follow-up relist FAILS. The verb must still partition
// NextEligible on the FRESH tier and start the run — not refuse item_human_led on
// the stale pre-refresh slice. Deleting the else-branch patch in
// handleStartCampaignItemRun turns this RED (409 item_human_led on the stale low
// tier).
func TestStartCampaignItemRun_RefreshChangedButRelistFails_StillStarts(t *testing.T) {
	fake := newFakeCampaignRepo()
	// Fail the post-refresh relist (call #2): #1 is the handler's initial list, #2
	// is the relist after the tier changed, #3 is the pending->running derivation
	// relist (which succeeds).
	crepo := &relistFakeRepo{fakeCampaignRepo: fake, failOnCall: 2}
	gh := autonomyStartGitHub(t, []string{"autonomy:medium"})
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}, GitHub: gh})
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"}
	c := fake.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — a relist failure after the tier changed must NOT refuse item_human_led on the stale slice (body=%s)", w.Code, w.Body.String())
	}
	// The persisted tier committed to medium before the relist failed.
	if got := fake.itemsByCmp[c.ID][0].Autonomy; got != "medium" {
		t.Errorf("item autonomy = %q, want medium (refreshed before gate)", got)
	}
}

// TestGetCampaignStatus_PausedItemStaleTierStaysPaused pins condition 4 (#2355):
// a PAUSED item is bucketed by NextEligible on STATE alone (engine.go: the paused
// case precedes every autonomy check AND the running catch-all), so a STALE
// autonomy:low tier on a paused item is provably harmless — it lands in
// rollup.paused, never human_led. This is why the autonomy refresh deliberately
// does NOT fetch paused items (their tier is never consulted). GitHub is unwired so
// no refresh runs and the seeded stale tier is exactly what NextEligible sees.
func TestGetCampaignStatus_PausedItemStaleTierStaysPaused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	// A paused item carrying a (stale) autonomy:low tier AND a run link — the
	// paused shape (E25.7): a run gate handed off to a human. The run link makes
	// this stronger: paused must win over the RunID-bearing running catch-all too.
	runID := uuid.New()
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePaused, Autonomy: "low", RunID: &runID}
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StatePaused
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}}) // GitHub nil: no refresh

	st := getCampaignStatusBody(t, s, c.ID)
	if !containsRefTest(st.Rollup.Paused, "issue:100") {
		t.Errorf("rollup.Paused = %v, want issue:100 (paused bucketed on state, tier ignored)", st.Rollup.Paused)
	}
	if containsRefTest(st.Rollup.HumanLed, "issue:100") {
		t.Errorf("rollup.HumanLed = %v, must NOT contain a paused item — its autonomy tier is never consulted", st.Rollup.HumanLed)
	}
	if crepo.setAutonomyCalls != 0 {
		t.Errorf("setAutonomyCalls = %d, want 0 (a paused item is never fetched or refreshed)", crepo.setAutonomyCalls)
	}
}

// autonomyStartGitHub serves the endpoints handleStartCampaignItemRun's
// mint+refresh path exercises: installation + workflow-spec (to reach
// CreateRunForTrigger), issue comments (hydration), and GET issue with the given
// labels (the targeted autonomy refresh reads them). The issue is OPEN.
func autonomyStartGitHub(t *testing.T, labels []string) *githubclient.Client {
	t.Helper()
	specJSON := `{"path":".fishhawk/workflows.yaml","sha":"spec_sha","content":"` +
		base64.StdEncoding.EncodeToString([]byte(gatedSpecYAML)) + `","encoding":"base64","type":"file"}`
	labelsJSON := make([]string, 0, len(labels))
	for _, l := range labels {
		b, _ := json.Marshal(l)
		labelsJSON = append(labelsJSON, `{"name":`+string(b)+`}`)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/installation", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":12345,"app_id":1}`)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/contents/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, specJSON)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}/comments", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[]`)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		num, _ := strconv.Atoi(r.PathValue("number"))
		fmt.Fprintf(w, `{"number":%d,"title":"t","body":"b","state":"open","labels":[%s]}`, num, strings.Join(labelsJSON, ","))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
}

// --- #5316: unlabelled / unrecognised autonomy resolves to the conventions default ---

// lowDefaultConventions returns the built-in conventions with every item type's
// label_defaults.autonomy rewritten to autonomy:low, so the repository's derived
// default tier is low. The Types map is deep-copied: Default() shares its maps.
func lowDefaultConventions(t *testing.T) workmgmt.Conventions {
	t.Helper()
	conv := workmgmt.Default()
	types := make(map[string]workmgmt.ItemType, len(conv.Types))
	for name, it := range conv.Types {
		ld := make(map[string]string, len(it.LabelDefaults))
		for k, v := range it.LabelDefaults {
			ld[k] = v
		}
		if _, ok := ld["autonomy"]; ok {
			ld["autonomy"] = "autonomy:low"
		}
		it.LabelDefaults = ld
		types[name] = it
	}
	conv.Types = types
	if got, _ := conv.DefaultAutonomyTier(); got != "low" {
		t.Fatalf("lowDefaultConventions DefaultAutonomyTier = %q, want low (fixture broken)", got)
	}
	return conv
}

// stubFailingConventionsLoader makes every conventions load fail and returns a
// pointer to the call count, so a test can assert a declared tier needed no read.
func stubFailingConventionsLoader(t *testing.T) *int {
	t.Helper()
	calls := 0
	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) {
		calls++
		return workmgmt.Conventions{}, errInjected
	}
	t.Cleanup(func() { conventionsLoader = prev })
	return &calls
}

// autonomyRefreshedPayloads decodes every campaign_item_autonomy_refreshed audit
// payload the recorder captured.
func autonomyRefreshedPayloads(t *testing.T, aud *campaignAuditRecorder) []map[string]any {
	t.Helper()
	aud.mu.Lock()
	defer aud.mu.Unlock()
	var out []map[string]any
	for _, e := range aud.entries {
		if e.Category != categoryCampaignItemAutonomyRefreshed {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode autonomy-refreshed payload: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// campaignItemTier reads an item's stored tier from the fake by issue ref.
func campaignItemTier(t *testing.T, crepo *fakeCampaignRepo, campaignID uuid.UUID, ref string) string {
	t.Helper()
	crepo.mu.Lock()
	defer crepo.mu.Unlock()
	for _, it := range crepo.itemsByCmp[campaignID] {
		if it.IssueRef == ref {
			return it.Autonomy
		}
	}
	t.Fatalf("item %s not found in campaign %s", ref, campaignID)
	return ""
}

// TestGetCampaignStatus_UnlabelledIssueResolvesToRepoDefaultTier is the
// cross-boundary done-means for #5316 (ADR-069 decision 4): conventions whose
// types declare autonomy:low → the REAL githubclient parse of an UNLABELLED
// GitHub issue → the reconcile-on-read refresh write → the engine partition →
// the wire rollup → the audit row. A pending, deps-satisfied item stored with
// the legacy empty tier
// becomes low and human_led, never eligible "by omission".
func TestGetCampaignStatus_UnlabelledIssueResolvesToRepoDefaultTier(t *testing.T) {
	stubConventionsProvider(t, lowDefaultConventions(t))
	crepo := newFakeCampaignRepo()
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: ""}
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StateRunning
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open"}}} // no labels
	s, aud := newAutonomyRefreshServer(t, crepo, ghState)

	st := getCampaignStatusBody(t, s, c.ID)
	if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "low" {
		t.Errorf("persisted autonomy = %q, want low (the repo conventions' default)", got)
	}
	if !containsRefTest(st.Rollup.HumanLed, "issue:100") {
		t.Errorf("rollup.HumanLed = %v, want issue:100 (unlabelled → conventions default low)", st.Rollup.HumanLed)
	}
	if containsRefTest(st.Rollup.Eligible, "issue:100") {
		t.Errorf("rollup.Eligible = %v, must not contain issue:100 (never non-human-led by omission)", st.Rollup.Eligible)
	}
	rows := autonomyRefreshedPayloads(t, aud)
	if len(rows) != 1 {
		t.Fatalf("campaign_item_autonomy_refreshed rows = %d, want 1: %v", len(rows), rows)
	}
	if rows[0]["from"] != "" || rows[0]["to"] != "low" || rows[0]["issue_ref"] != "issue:100" {
		t.Errorf("audit payload = %v, want issue:100 from '' to low", rows[0])
	}
}

// TestGetCampaignStatus_LegacyEmptyTierReResolvedToDefault: under the built-in
// conventions a legacy empty-tier row (pre-#5316) is re-resolved to medium on its next
// reconcile-on-read — one write, one audit row — stays eligible, and a second
// poll performs ZERO further writes (the no-op-write guarantee holds once the
// stored tier is in-set).
func TestGetCampaignStatus_LegacyEmptyTierReResolvedToDefault(t *testing.T) {
	stubConventionsProvider(t, workmgmt.Default())
	crepo := newFakeCampaignRepo()
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: ""}
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StateRunning
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open"}}}
	s, aud := newAutonomyRefreshServer(t, crepo, ghState)

	st := getCampaignStatusBody(t, s, c.ID)
	if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "medium" {
		t.Errorf("persisted autonomy = %q, want medium (legacy '' re-resolved)", got)
	}
	if !containsRefTest(st.Rollup.Eligible, "issue:100") {
		t.Errorf("rollup.Eligible = %v, want issue:100 (medium is non-human-led)", st.Rollup.Eligible)
	}
	if rows := autonomyRefreshedPayloads(t, aud); len(rows) != 1 || rows[0]["from"] != "" || rows[0]["to"] != "medium" {
		t.Errorf("audit rows = %v, want exactly one from '' to medium", rows)
	}
	if crepo.setAutonomyCalls != 1 {
		t.Fatalf("setAutonomyCalls after first poll = %d, want 1", crepo.setAutonomyCalls)
	}
	_ = getCampaignStatusBody(t, s, c.ID)
	if crepo.setAutonomyCalls != 1 {
		t.Errorf("setAutonomyCalls after second poll = %d, want still 1 (no further writes)", crepo.setAutonomyCalls)
	}
	if rows := autonomyRefreshedPayloads(t, aud); len(rows) != 1 {
		t.Errorf("audit rows after second poll = %d, want still 1", len(rows))
	}
}

// TestGetCampaignStatus_UnrecognisedTierResolvesToDefault: an issue labelled
// with an unrecognised tier (autonomy:critical) resolves to the conventions
// default (medium here), so a stored low item is refreshed to medium.
func TestGetCampaignStatus_UnrecognisedTierResolvesToDefault(t *testing.T) {
	stubConventionsProvider(t, workmgmt.Default())
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "kuhlman-labs/fishhawk")
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:critical"}}}}
	s, aud := newAutonomyRefreshServer(t, crepo, ghState)

	st := getCampaignStatusBody(t, s, c.ID)
	if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "medium" {
		t.Errorf("persisted autonomy = %q, want medium (unrecognised tier → conventions default)", got)
	}
	if !containsRefTest(st.Rollup.Eligible, "issue:100") {
		t.Errorf("rollup.Eligible = %v, want issue:100", st.Rollup.Eligible)
	}
	if rows := autonomyRefreshedPayloads(t, aud); len(rows) != 1 || rows[0]["from"] != "low" || rows[0]["to"] != "medium" {
		t.Errorf("audit rows = %v, want exactly one from low to medium", rows)
	}
}

// TestGetCampaignStatus_ConventionsLoadErrorSkipsDefaultingOnly pins approval
// condition FF1 (#5316): a conventions load error must NOT suppress an
// explicit in-set label. Under a failing loader, issue:100 (stored medium,
// relabelled autonomy:low) is still persisted low, while issue:101 and
// issue:102 (stored low, unlabelled) are left untouched — no guessed default is
// written. The read still returns 200, and the loader is consulted once for the
// pass.
//
// The fixture order is load-bearing: the refresh walks items in listing order
// (insertion order here), so an UNLABELLED item (issue:101) comes BEFORE the
// declared one and a SECOND unlabelled item (issue:102) comes after it. That
// isolates three controls in refreshItemAutonomyFromIssues:
//
// COUNTERFACTUAL: deleting the `!defaultOK` skip lets issue:101 and issue:102
// resolve against an empty default → medium → extra writes.
// COUNTERFACTUAL: turning that skip's `continue` into an early `return`
// abandons the pass at issue:101, so the declared issue:100 is never written.
// COUNTERFACTUAL: deleting the `defaultLoaded = true` memo reloads the
// conventions for issue:102, so loads == 2.
func TestGetCampaignStatus_ConventionsLoadErrorSkipsDefaultingOnly(t *testing.T) {
	loads := stubFailingConventionsLoader(t)
	crepo := newFakeCampaignRepo()
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:101", State: campaign.ItemStatePending, Autonomy: "low"},
		{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "medium"},
		{IssueRef: "issue:102", State: campaign.ItemStatePending, Autonomy: "low"},
	})
	c.State = campaign.StateRunning
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "open", labels: []string{"autonomy:low"}},
		101: {state: "open"}, // unlabelled: needs the (failing) conventions default
		102: {state: "open"}, // a second unlabelled item: pins the once-per-pass memo
	}}
	s, aud := newAutonomyRefreshServer(t, crepo, ghState)

	st := getCampaignStatusBody(t, s, c.ID) // fails the test on a non-200
	if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "low" {
		t.Errorf("issue:100 autonomy = %q, want low (declared tier applies without conventions, even after an unlabelled item hit the load error)", got)
	}
	for _, ref := range []string{"issue:101", "issue:102"} {
		if got := campaignItemTier(t, crepo, c.ID, ref); got != "low" {
			t.Errorf("%s autonomy = %q, want low (unlabelled item left untouched on load error)", ref, got)
		}
	}
	if crepo.setAutonomyCalls != 1 {
		t.Errorf("setAutonomyCalls = %d, want 1 (only the declared relabel is written)", crepo.setAutonomyCalls)
	}
	for _, ref := range []string{"issue:100", "issue:101", "issue:102"} {
		if !containsRefTest(st.Rollup.HumanLed, ref) {
			t.Errorf("rollup.HumanLed = %v, want it to contain %s", st.Rollup.HumanLed, ref)
		}
	}
	if rows := autonomyRefreshedPayloads(t, aud); len(rows) != 1 || rows[0]["issue_ref"] != "issue:100" {
		t.Errorf("audit rows = %v, want exactly one, for issue:100", rows)
	}
	if *loads != 1 {
		t.Errorf("conventions loads = %d, want 1 (resolved once per pass across two unlabelled items)", *loads)
	}
}

// mistypedAutonomyDefaultConventions returns the built-in conventions with the
// bug type's label_defaults.autonomy mistyped as "autonomy:lows" — a value
// conventions validation admits (it checks only the `autonomy:` prefix) but
// DefaultAutonomyTier ignores. The other types keep autonomy:medium, so the
// derived default is medium. The Types map is deep-copied: Default() shares
// its maps.
func mistypedAutonomyDefaultConventions(t *testing.T) workmgmt.Conventions {
	t.Helper()
	conv := workmgmt.Default()
	types := make(map[string]workmgmt.ItemType, len(conv.Types))
	for name, it := range conv.Types {
		ld := make(map[string]string, len(it.LabelDefaults))
		for k, v := range it.LabelDefaults {
			ld[k] = v
		}
		if name == "bug" {
			ld["autonomy"] = "autonomy:lows"
		}
		it.LabelDefaults = ld
		types[name] = it
	}
	conv.Types = types
	if got, ignored := conv.DefaultAutonomyTier(); got != "medium" || len(ignored) != 1 {
		t.Fatalf("mistypedAutonomyDefaultConventions DefaultAutonomyTier = %q, %v; want medium with one ignored value (fixture broken)", got, ignored)
	}
	return conv
}

// ignoredAutonomyDefaultWarns decodes the JSON log lines in buf and returns the
// WARN records conventionsAutonomyDefault emitted for an ignored value.
func ignoredAutonomyDefaultWarns(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		if rec["level"] == "WARN" && strings.HasPrefix(fmt.Sprint(rec["msg"]), "autonomy default: ignored") {
			out = append(out, rec)
		}
	}
	return out
}

// assertIgnoredAutonomyDefaultWarn requires exactly ONE ignored-default WARN for
// the resolution, naming the item type and the ignored value.
func assertIgnoredAutonomyDefaultWarn(t *testing.T, buf *bytes.Buffer) {
	t.Helper()
	warns := ignoredAutonomyDefaultWarns(t, buf)
	if len(warns) != 1 {
		t.Fatalf("ignored-autonomy-default WARNs = %d, want exactly 1 per resolution (log=%s)", len(warns), buf.String())
	}
	ignored, _ := warns[0]["ignored"].([]any)
	if len(ignored) != 1 || ignored[0] != "bug=autonomy:lows" {
		t.Errorf("WARN ignored = %v, want [bug=autonomy:lows] (names the item type and the ignored value)", warns[0]["ignored"])
	}
	if warns[0]["resolved_default"] != "medium" || warns[0]["repo"] != "kuhlman-labs/fishhawk" {
		t.Errorf("WARN resolved_default/repo = %v/%v, want medium/kuhlman-labs/fishhawk", warns[0]["resolved_default"], warns[0]["repo"])
	}
}

// TestCampaignAutonomyDefault_WarnsOnIgnoredConventionsValue pins the signal
// for the accepted residual (#5316): DefaultAutonomyTier ignores a mistyped
// label_defaults.autonomy ("autonomy:lows"), so the tier resolves to medium,
// and EVERY campaign resolution path logs ONE WARN naming the item type and the
// ignored value — the reconcile-on-read refresh and both assembly sources.
//
// COUNTERFACTUAL: emptying the WARN branch in conventionsAutonomyDefault turns
// every arm RED (zero WARNs), and routing a caller back to a bare
// conv.DefaultAutonomyTier() turns that caller's arm RED.
func TestCampaignAutonomyDefault_WarnsOnIgnoredConventionsValue(t *testing.T) {
	stubConventionsProvider(t, mistypedAutonomyDefaultConventions(t))
	newLogger := func() (*bytes.Buffer, *slog.Logger) {
		var buf bytes.Buffer
		return &buf, slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	t.Run("reconcile-on-read refresh", func(t *testing.T) {
		crepo := newFakeCampaignRepo()
		c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
			{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"},
		})
		c.State = campaign.StateRunning
		ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open"}}} // unlabelled
		buf, logger := newLogger()
		s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}, GitHub: newRunlessGitHubClient(t, ghState), Logger: logger})

		_ = getCampaignStatusBody(t, s, c.ID)
		if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "medium" {
			t.Errorf("issue:100 autonomy = %q, want medium (the mistyped low is ignored)", got)
		}
		assertIgnoredAutonomyDefaultWarn(t, buf)
	})
	t.Run("assembly epic source", func(t *testing.T) {
		fp := &fakeEpicProvider{result: smallDAG()}
		registerEpicProvider(t, fp)
		buf, logger := newLogger()
		s := New(Config{CampaignRepo: newFakeCampaignRepo(), Logger: logger})
		_ = decodePreview(t, postPreview(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`))
		if fp.captured.DefaultAutonomy != "medium" {
			t.Errorf("EpicChildrenRequest.DefaultAutonomy = %q, want medium", fp.captured.DefaultAutonomy)
		}
		assertIgnoredAutonomyDefaultWarn(t, buf)
	})
	t.Run("assembly issue-set source", func(t *testing.T) {
		fp := &fakeIssueSetProvider{result: noEpicDAG()}
		registerIssueSetProvider(t, fp)
		buf, logger := newLogger()
		s := New(Config{CampaignRepo: newFakeCampaignRepo(), Logger: logger})
		_ = decodePreview(t, postPreview(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101","issue:102"]}`))
		if fp.captured.DefaultAutonomy != "medium" {
			t.Errorf("IssueSetRequest.DefaultAutonomy = %q, want medium", fp.captured.DefaultAutonomy)
		}
		assertIgnoredAutonomyDefaultWarn(t, buf)
	})
	t.Run("in-set conventions log no WARN", func(t *testing.T) {
		stubConventionsProvider(t, lowDefaultConventions(t))
		fp := &fakeEpicProvider{result: smallDAG()}
		registerEpicProvider(t, fp)
		buf, logger := newLogger()
		s := New(Config{CampaignRepo: newFakeCampaignRepo(), Logger: logger})
		_ = decodePreview(t, postPreview(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`))
		if warns := ignoredAutonomyDefaultWarns(t, buf); len(warns) != 0 {
			t.Errorf("ignored-autonomy-default WARNs = %d, want 0 for in-set conventions", len(warns))
		}
	})
}

// TestGetCampaignStatus_DeclaredTierNeedsNoConventionsRead pins FF1's other
// half: when every fetched issue declares an in-set tier, the refresh applies it
// without touching the conventions loader at all.
func TestGetCampaignStatus_DeclaredTierNeedsNoConventionsRead(t *testing.T) {
	loads := stubFailingConventionsLoader(t)
	crepo := newFakeCampaignRepo()
	c := seedHumanLedItemCampaign(crepo, "kuhlman-labs/fishhawk")
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{100: {state: "open", labels: []string{"autonomy:medium"}}}}
	s, _ := newAutonomyRefreshServer(t, crepo, ghState)

	st := getCampaignStatusBody(t, s, c.ID)
	if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "medium" {
		t.Errorf("persisted autonomy = %q, want medium (declared tier)", got)
	}
	if !containsRefTest(st.Rollup.Eligible, "issue:100") {
		t.Errorf("rollup.Eligible = %v, want issue:100", st.Rollup.Eligible)
	}
	if *loads != 0 {
		t.Errorf("conventions loads = %d, want 0 (a declared tier needs no conventions read)", *loads)
	}
}

// TestStartCampaignItemRun_UnlabelledIssueResolvesToRepoDefaultBeforeGate is the
// start verb's targeted refresh (#5316): under low-default conventions a ”
// item whose issue is unlabelled is refreshed to low by refreshOneItemAutonomy
// before the DAG gate, so the verb refuses 409 item_human_led instead of
// starting it as non-human-led by omission.
func TestStartCampaignItemRun_UnlabelledIssueResolvesToRepoDefaultBeforeGate(t *testing.T) {
	stubConventionsProvider(t, lowDefaultConventions(t))
	crepo := newFakeCampaignRepo()
	gh := autonomyStartGitHub(t, nil)
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}, GitHub: gh})
	item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: ""}
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StatePending

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "item_human_led" {
		t.Fatalf("status/code = %d/%s, want 409 item_human_led (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
	if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "low" {
		t.Errorf("item autonomy = %q, want low (refreshed to the conventions default before the gate)", got)
	}
}

// TestStartCampaignItemRun_ConventionsLoadErrorAppliesOnlyDeclaredTier pins FF1
// on the start verb: under a failing loader an item relabelled autonomy:low is
// still refreshed to low (refused item_human_led), and an unlabelled item stored
// low keeps its stored tier with no write (also refused) — the failure never
// degrades it to a guessed, more permissive default.
func TestStartCampaignItemRun_ConventionsLoadErrorAppliesOnlyDeclaredTier(t *testing.T) {
	cases := []struct {
		name       string
		labels     []string
		stored     string
		wantWrites int
	}{
		{"declared low applied", []string{"autonomy:low"}, "medium", 1},
		{"unlabelled left untouched", nil, "low", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubFailingConventionsLoader(t)
			crepo := newFakeCampaignRepo()
			gh := autonomyStartGitHub(t, tc.labels)
			s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}, GitHub: gh})
			item := &campaign.Item{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: tc.stored}
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
			c.State = campaign.StatePending

			w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
			if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "item_human_led" {
				t.Fatalf("status/code = %d/%s, want 409 item_human_led (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
			}
			if got := campaignItemTier(t, crepo, c.ID, "issue:100"); got != "low" {
				t.Errorf("item autonomy = %q, want low", got)
			}
			if crepo.setAutonomyCalls != tc.wantWrites {
				t.Errorf("setAutonomyCalls = %d, want %d", crepo.setAutonomyCalls, tc.wantWrites)
			}
		})
	}
}

// --- cancel verb (#2355) ---

// postCancel POSTs to handleCancelCampaign with an operator identity (write scope
// via withAuth).
func postCancel(t *testing.T, s *Server, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+id+"/cancel", nil)
	req.SetPathValue("campaign_id", id)
	w := httptest.NewRecorder()
	s.handleCancelCampaign(w, withAuth(req))
	return w
}

// cancelledAuditPayload decodes the first campaign_cancelled audit payload.
func cancelledAuditPayload(t *testing.T, aud *campaignAuditRecorder) map[string]any {
	t.Helper()
	aud.mu.Lock()
	defer aud.mu.Unlock()
	for _, e := range aud.entries {
		if e.Category == categoryCampaignCancelled {
			var p map[string]any
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatalf("decode cancelled payload: %v", err)
			}
			return p
		}
	}
	t.Fatal("no campaign_cancelled audit entry captured")
	return nil
}

// TestCancelCampaign_MarksCampaignAndItemsCancelled is the done-means for half 2
// (#2355): after the call the campaign is cancelled and every non-terminal item
// is cancelled, so GET /v0/campaigns lists it in state cancelled — no longer
// indistinguishable from live work. A terminal (succeeded) sibling is left as-is.
//
// COUNTERFACTUAL (#2355 condition 6 / plan cancel cf): deleting the
// item-transition loop turns the item-state assertions RED — the items survive
// the campaign's cancellation.
func TestCancelCampaign_MarksCampaignAndItemsCancelled(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateRunning),
		cItem("issue:101", nil, campaign.ItemStatePending),
		cItem("issue:102", nil, campaign.ItemStateSucceeded), // terminal, left as-is
	})
	c.State = campaign.StateRunning

	w := postCancel(t, s, c.ID.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var resp campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != string(campaign.StateCancelled) {
		t.Errorf("campaign state = %q, want cancelled", resp.State)
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateCancelled {
		t.Errorf("persisted campaign state = %q, want cancelled", got)
	}
	byRef := map[string]campaign.ItemState{}
	for _, it := range crepo.itemsByCmp[c.ID] {
		byRef[it.IssueRef] = it.State
	}
	if byRef["issue:100"] != campaign.ItemStateCancelled {
		t.Errorf("issue:100 = %q, want cancelled", byRef["issue:100"])
	}
	if byRef["issue:101"] != campaign.ItemStateCancelled {
		t.Errorf("issue:101 = %q, want cancelled", byRef["issue:101"])
	}
	if byRef["issue:102"] != campaign.ItemStateSucceeded {
		t.Errorf("issue:102 = %q, want succeeded (terminal item untouched)", byRef["issue:102"])
	}
	// Audit: campaign_cancelled with items_cancelled=2 (the two non-terminal ones).
	p := cancelledAuditPayload(t, aud)
	if p["from"] != string(campaign.StateRunning) {
		t.Errorf("audit from = %v, want running", p["from"])
	}
	if got, _ := p["items_cancelled"].(float64); int(got) != 2 {
		t.Errorf("audit items_cancelled = %v, want 2", p["items_cancelled"])
	}
	// GET /v0/campaigns lists it cancelled.
	listReq := httptest.NewRequest(http.MethodGet, "/v0/campaigns?state=cancelled", nil)
	lw := httptest.NewRecorder()
	s.handleListCampaigns(lw, withAuth(listReq))
	if lw.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200 (body=%s)", lw.Code, lw.Body.String())
	}
	if !strings.Contains(lw.Body.String(), c.ID.String()) {
		t.Errorf("cancelled campaign %s not in state=cancelled listing: %s", c.ID, lw.Body.String())
	}
}

// TestCancelCampaign_RefusesTerminalCampaign is the counterfactual for the
// terminal-state guard: a succeeded campaign is refused 409
// campaign_not_cancellable (error IDENTITY) and its row is untouched. Deleting
// the guard turns this RED.
func TestCancelCampaign_RefusesTerminalCampaign(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateSucceeded),
	})
	c.State = campaign.StateSucceeded

	w := postCancel(t, s, c.ID.String())
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_cancellable" {
		t.Errorf("code = %q, want campaign_not_cancellable", code)
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateSucceeded {
		t.Errorf("campaign state = %q, want succeeded (untouched)", got)
	}
}

// TestCancelCampaign_RequiresWriteScope is the counterfactual for the
// requireWriteScope guard: a token lacking write:campaigns is refused 403
// insufficient_scope. Deleting requireWriteScope turns this RED.
func TestCancelCampaign_RequiresWriteScope(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateRunning),
	})
	c.State = campaign.StateRunning
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}})
	id := Identity{Subject: "github:op", TokenID: "tok_no_campaigns", Scopes: []string{"write:runs"}}
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+c.ID.String()+"/cancel", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	w := httptest.NewRecorder()
	s.handleCancelCampaign(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "insufficient_scope" {
		t.Errorf("code = %q, want insufficient_scope", code)
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateRunning {
		t.Errorf("campaign state = %q, want running (no write on denied scope)", got)
	}
}

// TestCancelCampaign_UnconfiguredRepoReturns503 asserts the nil-CampaignRepo guard
// fires BEFORE the write-scope check.
func TestCancelCampaign_UnconfiguredRepoReturns503(t *testing.T) {
	s := New(Config{}) // no CampaignRepo
	w := postCancel(t, s, uuid.New().String())
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_repo_unconfigured" {
		t.Errorf("code = %q, want campaign_repo_unconfigured", code)
	}
}

// TestCancelCampaign_UnknownCampaignReturns404.
func TestCancelCampaign_UnknownCampaignReturns404(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), RunRepo: newFakeRepo()})
	w := postCancel(t, s, uuid.New().String())
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_found" {
		t.Errorf("code = %q, want campaign_not_found", code)
	}
}

// TestCancelCampaign_InvalidUUIDReturns400.
func TestCancelCampaign_InvalidUUIDReturns400(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), RunRepo: newFakeRepo()})
	w := postCancel(t, s, "not-a-uuid")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// TestCancelCampaign_LeavesLinkedRunsUntouched asserts the documented
// non-behavior: cancelling a campaign does NOT cancel its linked runs. A running
// item linked to a live run is cancelled, but the run itself keeps running.
func TestCancelCampaign_LeavesLinkedRunsUntouched(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := newFakeRepo()
	runID := seedRunningRun(t, rrepo)
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: &campaignAuditRecorder{}})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateRunning, runID),
	})
	c.State = campaign.StateRunning

	w := postCancel(t, s, c.ID.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	// The item is cancelled...
	if got := crepo.itemsByCmp[c.ID][0].State; got != campaign.ItemStateCancelled {
		t.Errorf("item state = %q, want cancelled", got)
	}
	// ...but the linked run is UNTOUCHED (still running, not cancelled).
	got, err := rrepo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.State == run.StateCancelled {
		t.Errorf("linked run was cancelled; cancel_campaign must NOT touch runs (fishhawk_cancel_run owns that)")
	}
}

// TestCancelCampaign_PartialFailureConvergence is the operator condition-2
// recovery-contract test: the verb is idempotent and convergent. It drives a
// GENUINE mid-loop partial failure — the FIRST item is cancelled and the SECOND
// item's transition errors, so the campaign is left half-cancelled (some items
// cancelled, campaign still running) — then re-invokes with the fault cleared and
// asserts convergence. This is the defining error path condition 2 demands: a
// failure AFTER some item already transitioned, not merely a failure before any
// item moved (which cannot exercise re-entry over already-cancelled items).
//
// COUNTERFACTUAL: convergence hinges on the campaign transition running LAST — so
// a mid-loop item failure leaves the campaign NON-terminal and therefore still
// cancellable on re-invoke. Transitioning the campaign before/among the items (the
// exact no-atomicity defect condition 2 warns of) strands it cancelled while
// issue:101 survives, and this test's partial-state assertion (campaign still
// running) goes RED. (The re-invoke's own re-entry over the already-cancelled
// issue:100 rides idempotent same-state transitions, so the defensive
// terminal-item skip is not itself load-bearing for convergence here.)
func TestCancelCampaign_PartialFailureConvergence(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{}})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateRunning),
		cItem("issue:101", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	// Fail the SECOND item transition: issue:100 cancels, issue:101 errors. This
	// leaves the campaign genuinely HALF-cancelled — the state a whole-loop
	// transItemErr (which fails the FIRST item, before any transition commits) can
	// never reach.
	crepo.transItemErrOnCall = 2
	w := postCancel(t, s, c.ID.String())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("first cancel status = %d, want 500 (mid-loop failure) (body=%s)", w.Code, w.Body.String())
	}
	// Observable partial state: issue:100 IS cancelled, issue:101 is NOT, and the
	// campaign is still running (the campaign transition runs last and was never
	// reached). This is the half-cancelled state the recovery must converge from.
	partial := map[string]campaign.ItemState{}
	for _, it := range crepo.itemsByCmp[c.ID] {
		partial[it.IssueRef] = it.State
	}
	if partial["issue:100"] != campaign.ItemStateCancelled {
		t.Fatalf("issue:100 = %q, want cancelled (first item transitioned before the mid-loop fault)", partial["issue:100"])
	}
	if partial["issue:101"] == campaign.ItemStateCancelled {
		t.Fatalf("issue:101 = %q, want NOT cancelled (the fault fired on its transition)", partial["issue:101"])
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateRunning {
		t.Fatalf("after partial failure campaign state = %q, want running (still cancellable)", got)
	}

	// Clear the fault and re-invoke: convergence from the half-cancelled state. The
	// already-cancelled issue:100 is terminal and skipped; issue:101 is cancelled;
	// the campaign transitions cancelled.
	crepo.transItemErrOnCall = 0
	w2 := postCancel(t, s, c.ID.String())
	if w2.Code != http.StatusOK {
		t.Fatalf("re-invoke status = %d, want 200 (convergence) (body=%s)", w2.Code, w2.Body.String())
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateCancelled {
		t.Errorf("after re-invoke campaign state = %q, want cancelled (converged)", got)
	}
	for _, it := range crepo.itemsByCmp[c.ID] {
		if it.State != campaign.ItemStateCancelled {
			t.Errorf("item %s = %q, want cancelled (converged)", it.IssueRef, it.State)
		}
	}
}

// --- terminal-failed campaign reopen + `closed` next_action (#2681) ---

// seedTerminalFailedCampaign seeds a campaign in the #2681 wedge shape: N-1
// succeeded items plus one FAILED, deps-satisfied, non-human-led item, with the
// campaign itself terminal-FAILED (exactly what campaign.DeriveState returns for
// anyFailed && allTerminal). NextEligible classifies the failed item as
// Restartable, so the handler's restart branch is reachable — but only if the
// campaign-state gate admits a failed campaign.
func seedTerminalFailedCampaign(f *fakeCampaignRepo, staleRun *uuid.UUID) (*campaign.Campaign, *campaign.Item) {
	items := make([]*campaign.Item, 0, 12)
	for i := 0; i < 11; i++ {
		items = append(items, cItem(fmt.Sprintf("issue:%d", 100+i), nil, campaign.ItemStateSucceeded))
	}
	failed := cItem("issue:111", nil, campaign.ItemStateFailed)
	failed.RunID = staleRun
	items = append(items, failed)
	c := f.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", items)
	c.State = campaign.StateFailed
	return c, failed
}

// TestStartCampaignItemRun_TerminalFailedCampaign_ReopensAndRestarts is the
// recovery half's headline done-means: the campaign whose LAST unsettled item
// failed (so it went terminal-failed) admits the restart verb, which reopens the
// campaign AND resets the item, mints a fresh run, links it, and emits BOTH the
// campaign_advanced (failed -> running) and campaign_issue_restarted audits.
func TestStartCampaignItemRun_TerminalFailedCampaign_ReopensAndRestarts(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, aud := newCampaignStartServer(t, crepo)
	staleRun := uuid.New()
	c, item := seedTerminalFailedCampaign(crepo, &staleRun)

	// Pre-condition: the status surface advertises start_run on the failed item
	// even though the campaign is terminal — the verb this test proves is legal.
	st := getCampaignStatusBody(t, s, c.ID)
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:111" {
		t.Fatalf("next_action = %+v, want start_run issue:111 (the restartable arm survives the terminal filter)", st.NextAction)
	}
	if !strings.Contains(st.NextAction.Detail, "REOPENS") {
		t.Errorf("detail = %q, want it to name the reopen semantics", st.NextAction.Detail)
	}

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:111","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Item.State != string(campaign.ItemStateRunning) {
		t.Errorf("item state = %q, want running", body.Item.State)
	}
	if body.Item.RunID == nil || *body.Item.RunID != body.Run.ID {
		t.Errorf("item run_id = %v, want linked to the fresh run %s", body.Item.RunID, body.Run.ID)
	}
	if body.Run.ID == staleRun {
		t.Errorf("run id = %s, want a NEW run distinct from the stale one", body.Run.ID)
	}
	// COMMITTED STATE, not just the response body.
	if c.State != campaign.StateRunning {
		t.Errorf("campaign state = %q, want running (reopened)", c.State)
	}
	if item.State != campaign.ItemStateRunning {
		t.Errorf("item state = %q, want running", item.State)
	}
	if crepo.reopenCalls != 1 {
		t.Errorf("reopenCalls = %d, want 1", crepo.reopenCalls)
	}
	if crepo.restartCalls != 0 {
		t.Errorf("restartCalls = %d, want 0 (the reopen primitive replaces the plain restart under a failed campaign)", crepo.restartCalls)
	}
	if n := aud.count("campaign_advanced"); n != 1 {
		t.Errorf("campaign_advanced count = %d, want 1", n)
	}
	if n := aud.count("campaign_issue_restarted"); n != 1 {
		t.Errorf("campaign_issue_restarted count = %d, want 1", n)
	}
	// The campaign_advanced entry names the real edge.
	var found bool
	for _, e := range aud.entries {
		if e.Category != "campaign_advanced" {
			continue
		}
		found = true
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("decode campaign_advanced payload: %v", err)
		}
		if payload["from"] != "failed" || payload["to"] != "running" {
			t.Errorf("campaign_advanced payload = %v, want from=failed to=running", payload)
		}
	}
	if !found {
		t.Errorf("no campaign_advanced entry recorded")
	}
}

// TestStartCampaignItemRun_ReopenIsAtomicUnderReconcilingRead drives a REAL
// reconciling GET /v0/campaigns/{id}/status through the handler from inside the
// start flow's post-commit window and asserts that read never observes the
// incoherent intermediate (a running campaign whose every item is still
// terminal) and never derives the campaign back to failed.
//
// SCOPE, stated honestly: fakeCampaignRepo's atomicity is a MUTEX, not a
// transaction, so this test proves the SHAPE of the interleaving — that the
// handler exposes no window in which the pair is half-applied to a reconciling
// reader, and that reconcile-on-read does not undo the reopen. The TRANSACTIONAL
// guarantee is proven separately, under a real Postgres, by
// TestReopenCampaignForItemRestart_RejectsNonRestartableItem's still-failed
// assertion in backend/internal/campaign/postgres_test.go.
func TestStartCampaignItemRun_ReopenIsAtomicUnderReconcilingRead(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	staleRun := uuid.New()
	c, _ := seedTerminalFailedCampaign(crepo, &staleRun)

	var observed campaignStatusBody
	var observedOnce bool
	crepo.afterReopen = func() {
		if observedOnce {
			return
		}
		observedOnce = true
		observed = getCampaignStatusBody(t, s, c.ID)
	}

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:111","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !observedOnce {
		t.Fatal("the reconciling read never fired — the interleaving was not exercised")
	}

	// (i) the read never saw a running campaign whose every item is terminal.
	allTerminal := true
	for _, it := range observed.Items {
		switch campaign.ItemState(it.State) {
		case campaign.ItemStateSucceeded, campaign.ItemStateFailed, campaign.ItemStateCancelled:
		default:
			allTerminal = false
		}
	}
	if observed.Campaign.State == string(campaign.StateRunning) && allTerminal {
		t.Errorf("reconciling read observed campaign=running with EVERY item terminal — the incoherent intermediate the single transaction exists to prevent (items=%+v)", observed.Items)
	}
	// The read saw the coherent post-commit pair: campaign running, item pending.
	if observed.Campaign.State != string(campaign.StateRunning) {
		t.Errorf("reconciling read campaign state = %q, want running", observed.Campaign.State)
	}
	var sawPending bool
	for _, it := range observed.Items {
		if it.IssueRef == "issue:111" {
			sawPending = it.State == string(campaign.ItemStatePending) && it.RunID == nil
		}
	}
	if !sawPending {
		t.Errorf("reconciling read did not see issue:111 as pending+unlinked; items = %+v", observed.Items)
	}
	// (ii) the reconciling read did NOT derive the campaign back to failed.
	if c.State == campaign.StateFailed {
		t.Errorf("campaign state after the reconciling read = failed, want it to stay reopened")
	}
	// (iii) the outer start still completed coherently.
	if c.State != campaign.StateRunning {
		t.Errorf("end-state campaign = %q, want running", c.State)
	}
	items, _ := crepo.ListCampaignItemsForCampaign(context.Background(), c.ID)
	for _, it := range items {
		if it.IssueRef == "issue:111" && it.State != campaign.ItemStateRunning {
			t.Errorf("end-state item = %q, want running", it.State)
		}
	}
}

// TestStartCampaignItemRun_TerminalFailedCampaign_NonRestartableItemRefusedWithoutReopen
// is the reopen-AFTER-the-DAG-gate ORDERING counterfactual vehicle: a failed
// campaign whose named failed item is NOT restartable is refused at the DAG gate
// with the campaign LEFT FAILED and the reopen primitive never called. Moving
// the reopen ahead of the gate turns the reopenCalls==0 / still-failed
// assertions RED.
//
// Two sub-cases cover both ways NextEligible leaves a failed item OUT of
// Restartable: deps-unsatisfied, and autonomy:low (human-led).
func TestStartCampaignItemRun_TerminalFailedCampaign_NonRestartableItemRefusedWithoutReopen(t *testing.T) {
	cases := []struct {
		name  string
		items func() []*campaign.Item
	}{
		{
			name: "deps unsatisfied",
			items: func() []*campaign.Item {
				// The dependency itself failed, so issue:201's deps are NOT satisfied
				// and it stays in Failed rather than diverting to Restartable.
				return []*campaign.Item{
					cItem("issue:200", nil, campaign.ItemStateFailed),
					cItem("issue:201", []string{"issue:200"}, campaign.ItemStateFailed),
				}
			},
		},
		{
			name: "autonomy low (human-led)",
			items: func() []*campaign.Item {
				humanLed := cItem("issue:201", nil, campaign.ItemStateFailed)
				humanLed.Autonomy = "low"
				return []*campaign.Item{
					cItem("issue:200", nil, campaign.ItemStateSucceeded),
					humanLed,
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			s, _, aud := newCampaignStartServer(t, crepo)
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", tc.items())
			c.State = campaign.StateFailed

			w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:201","workflow_id":"feature_change","runner_kind":"local"}`)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
			}
			if code := decodeCampaignError(t, w); code != "item_not_eligible" {
				t.Errorf("error code = %q, want item_not_eligible", code)
			}
			// THE ORDERING ASSERTIONS: the gate refused BEFORE any reopen.
			if crepo.reopenCalls != 0 {
				t.Errorf("reopenCalls = %d, want 0 — the DAG gate must refuse BEFORE the reopen", crepo.reopenCalls)
			}
			if c.State != campaign.StateFailed {
				t.Errorf("campaign state = %q, want failed (left untouched by a refused start)", c.State)
			}
			if n := aud.count("campaign_advanced"); n != 0 {
				t.Errorf("campaign_advanced count = %d, want 0", n)
			}
			if n := aud.count("campaign_issue_restarted"); n != 0 {
				t.Errorf("campaign_issue_restarted count = %d, want 0", n)
			}
		})
	}
}

// TestStartCampaignItemRun_ClosedCampaignsStillRefuse pins the NARROWED
// campaign-state gate: paused, cancelled and succeeded campaigns still refuse
// 409 campaign_not_startable with no run minted, no state change and no audits —
// only FAILED was admitted. The paused detail points at resume; the
// cancelled/succeeded detail says the campaign is closed.
func TestStartCampaignItemRun_ClosedCampaignsStillRefuse(t *testing.T) {
	cases := []struct {
		state          campaign.State
		detailContains string
	}{
		{campaign.StatePaused, "fishhawk_resume_campaign"},
		{campaign.StateCancelled, "closed"},
		{campaign.StateSucceeded, "closed"},
	}
	for _, tc := range cases {
		t.Run(string(tc.state), func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			s, rrepo, aud := newCampaignStartServer(t, crepo)
			item := cItem("issue:100", nil, campaign.ItemStateFailed)
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
			c.State = tc.state

			w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
			if w.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
			}
			code, details := decodeCampaignErrorDetails(t, w)
			if code != "campaign_not_startable" {
				t.Errorf("error code = %q, want campaign_not_startable", code)
			}
			if details["state"] != string(tc.state) {
				t.Errorf("details.state = %v, want %q", details["state"], tc.state)
			}
			var env errorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			if !strings.Contains(env.Error.Message, tc.detailContains) {
				t.Errorf("message = %q, want it to contain %q", env.Error.Message, tc.detailContains)
			}
			// Nothing happened.
			if c.State != tc.state {
				t.Errorf("campaign state = %q, want %q (unchanged)", c.State, tc.state)
			}
			if item.State != campaign.ItemStateFailed {
				t.Errorf("item state = %q, want failed (unchanged)", item.State)
			}
			if crepo.reopenCalls != 0 || crepo.restartCalls != 0 {
				t.Errorf("reopenCalls=%d restartCalls=%d, want 0/0", crepo.reopenCalls, crepo.restartCalls)
			}
			if n := len(rrepo.runs); n != 0 {
				t.Errorf("runs minted = %d, want 0", n)
			}
			if n := aud.count("campaign_advanced") + aud.count("campaign_issue_restarted") + aud.count("campaign_issue_started"); n != 0 {
				t.Errorf("audits emitted = %d, want 0", n)
			}
		})
	}
}

// TestStartCampaignItemRun_ReopenFailure_NoAuditNoStateChange pins the reopen
// error arms. Each injected failure maps to its own status/code, and on EVERY
// one of them BOTH audits are ABSENT, no run is minted, and both rows are
// unchanged.
func TestStartCampaignItemRun_ReopenFailure_NoAuditNoStateChange(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantErr  string
	}{
		{
			name: "campaign left the failed state underneath us",
			err: campaign.InvalidTransitionError{
				Kind: "campaign", From: string(campaign.StateCancelled), To: string(campaign.StateRunning),
			},
			wantCode: http.StatusConflict,
			wantErr:  "campaign_not_startable",
		},
		{
			name: "item raced off its terminal state",
			err: campaign.InvalidTransitionError{
				Kind: "campaign_item", From: string(campaign.ItemStateRunning), To: string(campaign.ItemStatePending),
			},
			wantCode: http.StatusConflict,
			wantErr:  "item_not_eligible",
		},
		{
			// The campaign-shaped miss must NOT be reported under the item-shaped
			// code (#2681 binding condition 3).
			name:     "campaign row vanished",
			err:      campaign.ErrCampaignNotFound,
			wantCode: http.StatusNotFound,
			wantErr:  "campaign_not_found",
		},
		{
			name:     "item row vanished or belongs to another campaign",
			err:      campaign.ErrCampaignItemNotFound,
			wantCode: http.StatusNotFound,
			wantErr:  "campaign_item_not_found",
		},
		{
			name:     "unexpected repository failure",
			err:      errInjected,
			wantCode: http.StatusInternalServerError,
			wantErr:  "internal_error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			s, rrepo, aud := newCampaignStartServer(t, crepo)
			staleRun := uuid.New()
			c, item := seedTerminalFailedCampaign(crepo, &staleRun)
			crepo.reopenErr = tc.err

			w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:111","workflow_id":"feature_change","runner_kind":"local"}`)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body=%s)", w.Code, tc.wantCode, w.Body.String())
			}
			if code := decodeCampaignError(t, w); code != tc.wantErr {
				t.Errorf("error code = %q, want %q", code, tc.wantErr)
			}
			if crepo.reopenCalls != 1 {
				t.Errorf("reopenCalls = %d, want 1 (the reopen branch was reached)", crepo.reopenCalls)
			}
			// ABSENCE assertions: no audit, no run, no state change.
			if n := aud.count("campaign_advanced"); n != 0 {
				t.Errorf("campaign_advanced count = %d, want 0", n)
			}
			if n := aud.count("campaign_issue_restarted"); n != 0 {
				t.Errorf("campaign_issue_restarted count = %d, want 0", n)
			}
			if n := aud.count("campaign_issue_started"); n != 0 {
				t.Errorf("campaign_issue_started count = %d, want 0", n)
			}
			if n := len(rrepo.runs); n != 0 {
				t.Errorf("runs minted = %d, want 0", n)
			}
			if c.State != campaign.StateFailed {
				t.Errorf("campaign state = %q, want failed (unchanged)", c.State)
			}
			if item.State != campaign.ItemStateFailed {
				t.Errorf("item state = %q, want failed (unchanged)", item.State)
			}
		})
	}
}

// TestStartCampaignItemRun_FailedCampaignNonRestartableAtGate_Refused pins the
// DEFENSIVE guard between the DAG gate and the restart branch: a FAILED campaign
// whose named item passes the gate as ELIGIBLE (not restartable) is refused
// campaign_not_startable rather than minting a run inside a still-failed
// campaign. Under DeriveState that pairing is unreachable (a failed campaign has
// no non-terminal item), so the state is seeded BY CONSTRUCTION.
func TestStartCampaignItemRun_FailedCampaignNonRestartableAtGate_Refused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, aud := newCampaignStartServer(t, crepo)
	// Deliberately inconsistent with DeriveState: a FAILED campaign carrying a
	// deps-satisfied PENDING item, which NextEligible classifies as Eligible.
	item := cItem("issue:100", nil, campaign.ItemStatePending)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StateFailed

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	if code := decodeCampaignError(t, w); code != "campaign_not_startable" {
		t.Errorf("error code = %q, want campaign_not_startable", code)
	}
	if crepo.reopenCalls != 0 || crepo.restartCalls != 0 {
		t.Errorf("reopenCalls=%d restartCalls=%d, want 0/0", crepo.reopenCalls, crepo.restartCalls)
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0 (never mint inside a still-failed campaign)", n)
	}
	if c.State != campaign.StateFailed {
		t.Errorf("campaign state = %q, want failed (unchanged)", c.State)
	}
	if n := aud.count("campaign_advanced"); n != 0 {
		t.Errorf("campaign_advanced count = %d, want 0", n)
	}
}

// TestStartCampaignItemRun_RunningCampaignUsesUnchangedRestartPath is the
// no-regression pin for #1729/#1838: a RUNNING campaign with a restartable item
// still takes RestartCampaignItem and never the new reopen primitive.
func TestStartCampaignItemRun_RunningCampaignUsesUnchangedRestartPath(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, aud := newCampaignStartServer(t, crepo)
	c, _ := seedRestartableCampaign(crepo) // seeded running by seedCampaignWithItems

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if crepo.restartCalls != 1 {
		t.Errorf("restartCalls = %d, want 1 (the unchanged #1729/#1838 path)", crepo.restartCalls)
	}
	if crepo.reopenCalls != 0 {
		t.Errorf("reopenCalls = %d, want 0 (a non-failed campaign never reopens)", crepo.reopenCalls)
	}
	if n := aud.count("campaign_advanced"); n != 0 {
		t.Errorf("campaign_advanced count = %d, want 0 (no reopen edge on a running campaign)", n)
	}
	if n := aud.count("campaign_issue_restarted"); n != 1 {
		t.Errorf("campaign_issue_restarted count = %d, want 1", n)
	}
}

// TestComputeCampaignNextAction_TerminalCampaignReportsClosed pins the terminal
// post-filter's observable mapping: for each terminal state, a partition that
// would otherwise yield an actionable verb reports `closed` instead — EXCEPT the
// two arms that are already truthful (failed + restartable keeps start_run;
// all-done keeps complete). Non-terminal states are byte-identical to the base
// computation, including PAUSED, which keeps advertising resume.
func TestComputeCampaignNextAction_TerminalCampaignReportsClosed(t *testing.T) {
	terminal := []campaign.State{campaign.StateFailed, campaign.StateCancelled, campaign.StateSucceeded}
	partitions := []struct {
		name string
		elig campaign.Eligibility
		ref  string
	}{
		{"would be start_run (eligible)", campaign.Eligibility{Eligible: []string{"issue:6"}}, "issue:6"},
		{"would be attention", campaign.Eligibility{Failed: []string{"issue:10"}}, "issue:10"},
		{"would be wait", campaign.Eligibility{Running: []string{"issue:7"}}, ""},
		{"would be resume", campaign.Eligibility{Paused: []string{"issue:9"}}, "issue:9"},
		{"would be attend_human_led", campaign.Eligibility{HumanLed: []string{"issue:12"}}, "issue:12"},
	}
	for _, state := range terminal {
		for _, p := range partitions {
			t.Run(string(state)+"/"+p.name, func(t *testing.T) {
				got := computeCampaignNextAction(state, p.elig)
				if got.Action != "closed" {
					t.Fatalf("action = %q, want closed (a terminal campaign must not advertise a refused verb)", got.Action)
				}
				if got.IssueRef != p.ref {
					t.Errorf("issue_ref = %q, want %q (the stranded ref is carried through)", got.IssueRef, p.ref)
				}
				if !strings.Contains(got.Detail, string(state)) {
					t.Errorf("detail = %q, want it to name the terminal state %q", got.Detail, state)
				}
				if !strings.Contains(got.Detail, "fishhawk_start_run") {
					t.Errorf("detail = %q, want it to point at driving the issue standalone", got.Detail)
				}
			})
		}
	}

	// EXCEPTION 1: failed + restartable KEEPS start_run — the reopen makes it legal.
	got := computeCampaignNextAction(campaign.StateFailed, campaign.Eligibility{
		Done: []string{"issue:100"}, Restartable: []string{"issue:111"},
	})
	if got.Action != "start_run" || got.IssueRef != "issue:111" {
		t.Errorf("failed+restartable = %+v, want start_run issue:111", got)
	}
	if !strings.Contains(got.Detail, "REOPENS") {
		t.Errorf("failed+restartable detail = %q, want it to name the reopen", got.Detail)
	}
	// A restartable item under a CANCELLED or SUCCEEDED campaign has no legal
	// verb (those verdicts are never undone), so it closes.
	for _, state := range []campaign.State{campaign.StateCancelled, campaign.StateSucceeded} {
		got := computeCampaignNextAction(state, campaign.Eligibility{Restartable: []string{"issue:111"}})
		if got.Action != "closed" {
			t.Errorf("%s+restartable action = %q, want closed", state, got.Action)
		}
	}

	// EXCEPTION 2: all-done KEEPS complete (it advertises no verb at all).
	got = computeCampaignNextAction(campaign.StateSucceeded, campaign.Eligibility{Done: []string{"issue:9"}})
	if got.Action != "complete" {
		t.Errorf("succeeded+all-done action = %q, want complete", got.Action)
	}

	// NON-terminal states are unfiltered. PAUSED in particular still advertises
	// resume — correct, because resume is legal on a paused campaign (binding
	// condition 1); reporting closed there would tell the operator to abandon a
	// campaign that is one verb away from continuing.
	for _, state := range []campaign.State{campaign.StatePending, campaign.StateRunning, campaign.StatePaused} {
		got := computeCampaignNextAction(state, campaign.Eligibility{Paused: []string{"issue:9"}, Eligible: []string{"issue:6"}})
		if got.Action != "resume" || got.IssueRef != "issue:9" {
			t.Errorf("%s = %+v, want resume issue:9 (non-terminal is unfiltered)", state, got)
		}
	}
}

// TestCampaignStatus_AdvertisedActionIsLegal is the issue's general property:
// for a matrix of (campaign state x item configuration) fixtures, compute the
// status response and then ACTUALLY INVOKE the verb the advertised action names
// against the same fixture, asserting the state machine does not refuse it.
//
// The `default:` arm FAILS on any action value the test has no arm for, so a
// future added next_action cannot silently skip the invariant.
//
// Note the PAUSED row (binding condition 1): a paused campaign with leftover
// work advertises `resume`, and this test proves that satisfies the invariant by
// invoking POST /resume and asserting it is not refused campaign_not_paused —
// rather than forcing `closed`, which would be the actual defect.
func TestCampaignStatus_AdvertisedActionIsLegal(t *testing.T) {
	cases := []struct {
		name       string
		state      campaign.State
		items      []*campaign.Item
		startRef   string // the ref a start_run arm should POST
		wantAction string // documents the expected advertisement; "" = don't pin
	}{
		{
			name:       "running with an eligible item -> start_run",
			state:      campaign.StateRunning,
			items:      []*campaign.Item{cItem("issue:100", nil, campaign.ItemStatePending)},
			startRef:   "issue:100",
			wantAction: "start_run",
		},
		{
			// #5379: a replanning item's advertised start_run must be a verb the
			// start handler admits (it restarts the item onto a fresh run).
			name:  "running with a replanning item -> start_run (the #5379 replan)",
			state: campaign.StateRunning,
			items: []*campaign.Item{
				cItemWithRun("issue:150", nil, campaign.ItemStateReplanning, uuid.New()),
			},
			startRef:   "issue:150",
			wantAction: "start_run",
		},
		{
			name:  "TERMINAL-FAILED with a restartable item -> start_run (the #2681 recovery)",
			state: campaign.StateFailed,
			items: []*campaign.Item{
				cItem("issue:100", nil, campaign.ItemStateSucceeded),
				cItem("issue:111", nil, campaign.ItemStateFailed),
			},
			startRef:   "issue:111",
			wantAction: "start_run",
		},
		{
			name:  "PAUSED with leftover work -> resume (legal: resume works on a paused campaign)",
			state: campaign.StatePaused,
			items: []*campaign.Item{
				func() *campaign.Item {
					it := cItem("issue:200", nil, campaign.ItemStatePaused)
					it.PauseReason = &campaign.PauseReason{PageEvent: "campaign_gate_paged"}
					return it
				}(),
				cItem("issue:201", nil, campaign.ItemStatePending),
			},
			wantAction: "resume",
		},
		{
			name:  "CANCELLED with leftover work -> closed",
			state: campaign.StateCancelled,
			items: []*campaign.Item{
				cItem("issue:300", nil, campaign.ItemStateSucceeded),
				cItem("issue:301", nil, campaign.ItemStateFailed),
			},
			wantAction: "closed",
		},
		{
			name:  "SUCCEEDED with every item done -> complete",
			state: campaign.StateSucceeded,
			items: []*campaign.Item{cItem("issue:400", nil, campaign.ItemStateSucceeded)},
			// complete is the terminal no-verb advertisement.
			wantAction: "complete",
		},
		{
			name:  "running with only human-led work -> attend_human_led",
			state: campaign.StateRunning,
			items: []*campaign.Item{func() *campaign.Item {
				it := cItem("issue:500", nil, campaign.ItemStatePending)
				it.Autonomy = "low"
				return it
			}()},
			wantAction: "attend_human_led",
		},
		{
			name:       "running with work in flight -> wait",
			state:      campaign.StateRunning,
			items:      []*campaign.Item{cItem("issue:600", nil, campaign.ItemStateRunning)},
			wantAction: "wait",
		},
		{
			name:  "running with a stuck failed item -> attention",
			state: campaign.StateRunning,
			items: []*campaign.Item{
				// 700 is in flight, so 701's dependency is UNSATISFIED — the failed
				// item stays in Failed rather than diverting to Restartable.
				func() *campaign.Item {
					it := cItem("issue:700", nil, campaign.ItemStateRunning)
					id := uuid.New()
					it.RunID = &id
					return it
				}(),
				cItem("issue:701", []string{"issue:700"}, campaign.ItemStateFailed),
			},
			wantAction: "attention",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			s, _, _ := newCampaignStartServer(t, crepo)
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", tc.items)
			c.State = tc.state

			st := getCampaignStatusBody(t, s, c.ID)
			if tc.wantAction != "" && st.NextAction.Action != tc.wantAction {
				t.Fatalf("next_action = %+v, want action %q", st.NextAction, tc.wantAction)
			}

			switch st.NextAction.Action {
			case "start_run":
				// INVOKE it: the state machine must not refuse the advertised verb.
				w := postStartItemRun(t, s, c.ID,
					fmt.Sprintf(`{"issue_ref":%q,"workflow_id":"feature_change","runner_kind":"local"}`, tc.startRef))
				if w.Code == http.StatusConflict {
					if code := decodeCampaignError(t, w); code == "campaign_not_startable" {
						t.Fatalf("status advertised start_run on %s but the verb was refused campaign_not_startable (body=%s)", tc.startRef, w.Body.String())
					}
				}
				if w.Code != http.StatusCreated {
					t.Fatalf("advertised start_run was refused: status = %d (body=%s)", w.Code, w.Body.String())
				}
			case "resume":
				// INVOKE it: a paused campaign's advertised resume must be accepted.
				w := postResume(t, s, c.ID.String())
				if w.Code == http.StatusConflict {
					if code := decodeCampaignError(t, w); code == "campaign_not_paused" {
						t.Fatalf("status advertised resume but the verb was refused campaign_not_paused (body=%s)", w.Body.String())
					}
				}
				if w.Code != http.StatusOK {
					t.Fatalf("advertised resume was refused: status = %d (body=%s)", w.Code, w.Body.String())
				}
			case "closed", "complete", "wait", "attention", "attend_human_led":
				// These advertise only read-only polls or STANDALONE verbs outside the
				// campaign state machine (fishhawk_get_campaign_status,
				// fishhawk_get_run_status, fishhawk_start_run) — nothing the campaign
				// gate can refuse. What must hold is the converse: the campaign-item
				// verb they DON'T advertise is indeed refused, which is what makes the
				// non-advertisement truthful rather than merely silent.
				if st.NextAction.IssueRef != "" {
					w := postStartItemRun(t, s, c.ID,
						fmt.Sprintf(`{"issue_ref":%q,"workflow_id":"feature_change","runner_kind":"local"}`, st.NextAction.IssueRef))
					if w.Code == http.StatusCreated {
						t.Errorf("action %q named issue_ref %s but the campaign-item verb SUCCEEDED on it — it should have been advertised as start_run",
							st.NextAction.Action, st.NextAction.IssueRef)
					}
				}
			default:
				t.Fatalf("next_action %q has no arm in this invariant test — add one (a new action must not silently skip the advertised-verb-is-legal check)", st.NextAction.Action)
			}
		})
	}
}

// TestDanglingDependencyDetails_UnparsableRefsUnderStateUnreadable pins that an
// unresolvable dropped edge (ToRef/ToRefDigest, #2956) lands under the
// dangling_state_unreadable key as a plain JSON string naming the token, never
// issue:0.
func TestDanglingDependencyDetails_UnparsableRefsUnderStateUnreadable(t *testing.T) {
	de := &campaign.DanglingDependencyError{
		StateUnreadable: []workmgmt.DependsEdge{{
			From: 2032, To: 0, Reason: workmgmt.DropTargetStateUnreadable,
			ToRef: "other/repo#12", ToRefDigest: "0123456789abcdef",
		}},
	}
	details := DanglingDependencyDetails(de, "#25")
	raw, ok := details["dangling_state_unreadable"]
	if !ok {
		t.Fatalf("details missing dangling_state_unreadable: %+v", details)
	}
	refs, ok := raw.([]string)
	if !ok || len(refs) != 1 {
		t.Fatalf("dangling_state_unreadable = %#v, want one string ref", raw)
	}
	if !strings.Contains(refs[0], "other/repo#12") || !strings.Contains(refs[0], "unparsable:") {
		t.Errorf("ref %q does not name the unparsable token", refs[0])
	}
	if strings.Contains(refs[0], "issue:0") {
		t.Errorf("ref %q renders issue:0 for an unresolvable target — forbidden", refs[0])
	}
	// The details map JSON-marshals to plain strings (the wire shape the MCP
	// consumer decodes as []any of string).
	b, err := json.Marshal(details)
	if err != nil {
		t.Fatalf("marshal details: %v", err)
	}
	if !strings.Contains(string(b), `unparsable:0123456789abcdef:\"other/repo#12\"`) {
		t.Errorf("marshaled details %s missing the quoted unparsable ref", b)
	}
}

// TestCreateCampaign_EpicRef_ThreadsNilGuard pins that a non-grooming (epic_ref)
// campaign threads a NIL guard, so its create takes the byte-identical unguarded
// CreateCampaign path.
func TestCreateCampaign_EpicRef_ThreadsNilGuard(t *testing.T) {
	fake := newFakeCampaignRepo()
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	gh := recordingInstallGitHubClient(t, 7788, &installRecorder{})
	s := New(Config{CampaignRepo: fake, GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if !fake.lastCreateParamsSet {
		t.Fatal("no CreateCampaign recorded")
	}
	if guard := fake.lastCreateParams.GroomingGuard; guard != nil {
		t.Fatalf("epic_ref campaign threaded GroomingGuard = %+v, want nil", guard)
	}
}

// --- work-item provider selector + registry-aware refusal (E69.x / #3645) ---

// stubConventionsProvider points conventionsLoader at a fixed provider id (and
// optional GitLab connection block) for the duration of the test.
func stubConventionsProvider(t *testing.T, conv workmgmt.Conventions) {
	t.Helper()
	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) { return conv, nil }
	t.Cleanup(func() { conventionsLoader = prev })
}

// stubRegisteredWorkItemProviders presents a DETERMINISTIC registered set to
// the handler's body-validation check. It goes through the campaigns.go seam
// rather than mutating the process-global registry, which has no Unregister —
// a registration would leak into every later test in the package and make this
// assertion order-dependent.
func stubRegisteredWorkItemProviders(t *testing.T, ids []string) {
	t.Helper()
	prev := registeredWorkItemProvidersFn
	registeredWorkItemProvidersFn = func() []string { return ids }
	t.Cleanup(func() { registeredWorkItemProvidersFn = prev })
}

// stubWorkItemProviderLookup presents a deterministic registry LOOKUP result.
// The zero-registered arm (mode m1) is unreachable through the real global
// registry inside a test binary that has already registered fakes, so the
// lookup is a seam for the same reason product_report.go's feedbackProviderFor
// is (#3628).
func stubWorkItemProviderLookup(t *testing.T, fn func(string) (workmgmt.Provider, error)) {
	t.Helper()
	prev := workItemProviderFor
	workItemProviderFor = fn
	t.Cleanup(func() { workItemProviderFor = prev })
}

// TestCreateCampaign_ExplicitProviderUnregistered_Rejects is refusal mode m3:
// an explicit `provider` naming an id absent from the LIVE registry is a 400
// validation_failed on field `provider`, raised with the other body checks so
// it costs no forge round-trip, and carrying the exact accepted set.
//
// COUNTERFACTUAL VEHICLE for the registry check: delete the check from
// handleCreateCampaign's body-validation block and this goes red (the request
// falls through to the provider dispatch instead of the 400).
func TestCreateCampaign_ExplicitProviderUnregistered_Rejects(t *testing.T) {
	stubRegisteredWorkItemProviders(t, []string{"github_projects", "gitlab"})
	// Seeded BY CONSTRUCTION: a provider that would SUCCEED if the guard were
	// absent, so the RED lands on the behavioural assertion and never on a
	// missing fixture.
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","provider":"never_registered"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", code)
	}
	if details["field"] != "provider" {
		t.Errorf("details.field = %v, want provider", details["field"])
	}
	if details["got"] != "never_registered" {
		t.Errorf("details.got = %v, want never_registered", details["got"])
	}
	reg, _ := details["registered"].([]any)
	if len(reg) != 2 || reg[0] != "github_projects" || reg[1] != "gitlab" {
		t.Errorf("details.registered = %v, want the live registered set [github_projects gitlab]", details["registered"])
	}
	// The refusal must cost NO provider dispatch: it is a body check.
	if fp.called {
		t.Error("EpicChildren was dispatched despite the 400 — the registry check must precede provider resolution")
	}
}

// TestCreateCampaign_NoProviderRegistered_RemedyNamesWiring is refusal mode m1:
// the deployment registered NO work-item provider at all, so the 501's remedy
// names the deployment WIRING. Asserted on the SHIPPED RESPONSE BYTES (i.e.
// post-redaction), which is what makes the static-literal remedy — a string no
// compiler enforces — done-means pinned.
//
// COUNTERFACTUAL VEHICLE for the m1/m2 branch split.
func TestCreateCampaign_NoProviderRegistered_RemedyNamesWiring(t *testing.T) {
	stubConventionsProvider(t, workmgmt.Conventions{Provider: "github_projects"})
	stubWorkItemProviderLookup(t, func(id string) (workmgmt.Provider, error) {
		return nil, &workmgmt.UnknownProviderError{ID: id, Known: nil}
	})
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "provider_unimplemented" {
		t.Fatalf("code = %q, want provider_unimplemented", code)
	}
	remedy, _ := details["remedy"].(string)
	if remedy == "" {
		t.Fatalf("501 body carries no remedy (details=%v) — the actionable half was lost", details)
	}
	// m1's DISTINGUISHING substrings: the wiring env vars.
	for _, want := range []string{"FISHHAWKD_GITHUB_APP_ID", "FISHHAWKD_GITLAB_BASE_URL"} {
		if !strings.Contains(remedy, want) {
			t.Errorf("m1 remedy = %q, want it to name %s", remedy, want)
		}
	}
	// m1 must NOT offer the in-band selector: there is no registered id to name.
	if strings.Contains(remedy, "work-management.yaml") {
		t.Errorf("m1 remedy = %q, want the WIRING remedy, not m2's conventions lever", remedy)
	}
}

// TestCreateCampaign_UnknownProvider_RemedyNamesRegisteredAlternative is refusal
// mode m2: providers ARE registered but not the resolved id. The remedy must
// name BOTH the in-band `provider` selector and the durable conventions lever,
// and must NOT name FISHHAWKD_SINGLE_TENANT_PROVIDER (that flag selects the
// single-tenant ACCOUNT's forge, never Conventions.Provider).
//
// COUNTERFACTUAL VEHICLE for the m1/m2 branch split.
func TestCreateCampaign_UnknownProvider_RemedyNamesRegisteredAlternative(t *testing.T) {
	stubConventionsProvider(t, workmgmt.Conventions{Provider: "never_registered_provider"})
	stubWorkItemProviderLookup(t, func(id string) (workmgmt.Provider, error) {
		return nil, &workmgmt.UnknownProviderError{ID: id, Known: []string{"github_projects"}}
	})
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "provider_unimplemented" {
		t.Fatalf("code = %q, want provider_unimplemented", code)
	}
	if details["provider"] != "never_registered_provider" {
		t.Errorf("details.provider = %v, want never_registered_provider", details["provider"])
	}
	reg, _ := details["registered"].([]any)
	if len(reg) != 1 || reg[0] != "github_projects" {
		t.Errorf("details.registered = %v, want [github_projects]", details["registered"])
	}
	remedy, _ := details["remedy"].(string)
	if remedy == "" {
		t.Fatalf("501 body carries no remedy (details=%v)", details)
	}
	// m2's DISTINGUISHING substrings: the in-band selector AND the durable levers.
	for _, want := range []string{"pass `provider` on this request", ".fishhawk/work-management.yaml", "FISHHAWKD_WORKMGMT_CONVENTIONS"} {
		if !strings.Contains(remedy, want) {
			t.Errorf("m2 remedy = %q, want it to name %q", remedy, want)
		}
	}
	if strings.Contains(remedy, "FISHHAWKD_SINGLE_TENANT_PROVIDER") {
		t.Errorf("m2 remedy = %q names FISHHAWKD_SINGLE_TENANT_PROVIDER, which selects the single-tenant ACCOUNT's forge and never Conventions.Provider", remedy)
	}
}

// TestCreateCampaign_ExplicitProviderOverridesConventions is operator condition
// 3(a): a REGISTERED explicit provider overrides the conventions default, and
// the campaign is assembled against the EXPLICIT one. The resolved provider is
// not a column on the campaign row, so it is asserted through the two surfaces
// that DO observe it: which provider was dispatched, and the item set the
// created campaign therefore carries.
//
// COUNTERFACTUAL VEHICLE for the explicit-wins rung of
// resolveCampaignProviderID: delete it and the conventions provider's fake is
// invoked, yielding smallDAG's {100,101} instead of noEpicDAG's {101,102}.
func TestCreateCampaign_ExplicitProviderOverridesConventions(t *testing.T) {
	const explicitID = "explicit_override_provider"
	stubConventionsProvider(t, workmgmt.Conventions{Provider: workmgmt.Default().Provider})
	stubRegisteredWorkItemProviders(t, []string{workmgmt.Default().Provider, explicitID})

	conventionsFake := &fakeEpicProvider{name: workmgmt.Default().Provider, result: smallDAG()}
	explicitFake := &fakeEpicProvider{name: explicitID, result: noEpicDAG()}
	byID := map[string]workmgmt.Provider{
		workmgmt.Default().Provider: conventionsFake,
		explicitID:                  explicitFake,
	}
	var dispatched string
	stubWorkItemProviderLookup(t, func(id string) (workmgmt.Provider, error) {
		dispatched = id
		p, ok := byID[id]
		if !ok {
			return nil, &workmgmt.UnknownProviderError{ID: id, Known: []string{workmgmt.Default().Provider, explicitID}}
		}
		return p, nil
	})

	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","provider":"`+explicitID+`"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if dispatched != explicitID {
		t.Errorf("resolved provider = %q, want the EXPLICIT %q (the conventions default must not win)", dispatched, explicitID)
	}
	if conventionsFake.called {
		t.Error("the CONVENTIONS provider was dispatched despite an explicit provider on the request")
	}
	if !explicitFake.called {
		t.Fatal("the EXPLICIT provider was never dispatched")
	}
	// The created campaign's item set is the explicit provider's DAG.
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	var refs []string
	for _, it := range items {
		refs = append(refs, it.IssueRef)
	}
	// noEpicDAG (the explicit fake) yields {101,102}; smallDAG (the conventions
	// fake) would yield {100,101}.
	if len(refs) != 2 || !containsRefTest(refs, "issue:101") || !containsRefTest(refs, "issue:102") {
		t.Errorf("created campaign items = %v, want the EXPLICIT provider's set [issue:101 issue:102]", refs)
	}
}

// TestCreateCampaign_NonGitHubProvider_SkipsInstallationLookup is operator
// condition 3(b): an explicit non-GitHub provider NEVER calls the GitHub App
// installation lookup. Asserted as a ZERO CALL COUNT on the recording GitHub
// stub (condition 3(b) names the call count specifically; a t.Fatal inside the
// httptest handler would fire on a non-test goroutine, which is invalid Go).
//
// COUNTERFACTUAL VEHICLE for the `providerID == workmgmtgithub.ProviderName`
// guard on the installation lookup: delete it and hits climbs to 1.
func TestCreateCampaign_NonGitHubProvider_SkipsInstallationLookup(t *testing.T) {
	const nonGitHubID = "gitlab"
	stubConventionsProvider(t, workmgmt.Conventions{Provider: nonGitHubID})
	stubRegisteredWorkItemProviders(t, []string{nonGitHubID})
	fp := &fakeEpicProvider{name: nonGitHubID, result: smallDAG()}
	stubWorkItemProviderLookup(t, func(string) (workmgmt.Provider, error) { return fp, nil })

	rec := &installRecorder{}
	gh := recordingInstallGitHubClient(t, 4242, rec)
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	rec.mu.Lock()
	hits := rec.hits
	rec.mu.Unlock()
	if hits != 0 {
		t.Errorf("GetRepoInstallation call count = %d, want 0 — a non-GitHub provider must never dial the GitHub App installation lookup", hits)
	}
	// The Target's scope is left at its zero value, the existing
	// unresolved-installation posture the GitLab provider already runs under.
	if !fp.captured.Target.Scope.IsZero() {
		t.Errorf("Target.Scope = %v, want the zero (unresolved-installation) value for a non-GitHub provider", fp.captured.Target.Scope)
	}
}

// TestCreateCampaign_TargetCarriesGitLabConnection pins the conventions' GitLab
// connection block reaching the provider, which the handler silently dropped:
// workmgmt.Target has carried GitLab since ADR-058 but the campaign path built
// its Target with Project + Jira only.
//
// COUNTERFACTUAL VEHICLE for the `GitLab: conv.GitLab` field.
func TestCreateCampaign_TargetCarriesGitLabConnection(t *testing.T) {
	conn := &workmgmt.GitLabConnection{Project: "group/subgroup/proj"}
	stubConventionsProvider(t, workmgmt.Conventions{Provider: workmgmt.Default().Provider, GitLab: conn})
	fp := &fakeEpicProvider{name: workmgmt.Default().Provider, result: smallDAG()}
	stubWorkItemProviderLookup(t, func(string) (workmgmt.Provider, error) { return fp, nil })
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	got := fp.captured.Target.GitLab
	if got == nil {
		t.Fatal("Target.GitLab is nil — the conventions' GitLab connection block was dropped")
	}
	if got.Project != "group/subgroup/proj" {
		t.Errorf("Target.GitLab.Project = %q, want group/subgroup/proj", got.Project)
	}
}

// TestCreateCampaign_ProviderOmitted_UnchangedBehaviour is the REGRESSION pin
// for operator condition 4: with NO `provider` key on the body, both the
// pre-change happy path and the pre-change repo_not_installed path still hold.
func TestCreateCampaign_ProviderOmitted_UnchangedBehaviour(t *testing.T) {
	t.Run("happy path still 201 against the conventions provider", func(t *testing.T) {
		fp := &fakeEpicProvider{result: smallDAG()}
		registerEpicProvider(t, fp)
		rec := &installRecorder{}
		gh := recordingInstallGitHubClient(t, 7788, rec)
		s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: gh})

		w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
		}
		if !fp.called {
			t.Error("the conventions provider was not dispatched")
		}
		// The conventions default IS github_projects, so the installation
		// lookup still runs — byte-identical to pre-#3645.
		rec.mu.Lock()
		hits := rec.hits
		rec.mu.Unlock()
		if hits != 1 {
			t.Errorf("GetRepoInstallation call count = %d, want 1 — the github_projects path must still resolve the installation", hits)
		}
	})

	t.Run("repo_not_installed still 422", func(t *testing.T) {
		fp := &fakeEpicProvider{result: smallDAG()}
		registerEpicProvider(t, fp)
		s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: newInstallationGitHubClient(t, 0, true)})

		w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
		}
		if code := decodeCampaignError(t, w); code != "repo_not_installed" {
			t.Errorf("code = %q, want repo_not_installed", code)
		}
	})
}

// TestCreateCampaign_UninstalledNonGitHubProvider_PrecedenceChange is the
// EXPLICIT before/after pin for the one acknowledged error-precedence change
// (operator condition 4). A repo that is SIMULTANEOUSLY un-installed AND
// resolves to a non-github provider used to report 422 repo_not_installed
// (BEFORE: the installation lookup ran unconditionally, ahead of the provider);
// it now reports the PROVIDER-side outcome (AFTER: the lookup is gated on the
// resolved provider being github_projects, so it never runs).
//
// The pairing is the discriminator: an un-installed GitHub-provider repo still
// reports 422 (the sibling case above), so the change is scoped to exactly the
// pairing named here.
func TestCreateCampaign_UninstalledNonGitHubProvider_PrecedenceChange(t *testing.T) {
	const nonGitHubID = "gitlab"
	stubConventionsProvider(t, workmgmt.Conventions{Provider: nonGitHubID})
	fp := &fakeEpicProvider{name: nonGitHubID, result: smallDAG()}
	stubWorkItemProviderLookup(t, func(string) (workmgmt.Provider, error) { return fp, nil })
	// An un-installed repo: BEFORE this change, this alone produced a 422
	// repo_not_installed regardless of the provider.
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: newInstallationGitHubClient(t, 0, true)})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code == http.StatusUnprocessableEntity {
		if code := decodeCampaignError(t, w); code == "repo_not_installed" {
			t.Fatal("status = 422 repo_not_installed — the installation lookup still precedes provider resolution; a non-GitHub tracker's campaign must not die on a GitHub installation it does not need")
		}
	}
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — the provider-side outcome (body=%s)", w.Code, w.Body.String())
	}
}

// TestCreateCampaign_IdempotentReplay_PrecedesProviderValidation is operator
// condition 2's named pin: a REPLAY carrying a now-unregistered explicit
// provider returns the STORED response, not a 400. A replay is a read of an
// already-committed decision — re-validating its body would let a deployment
// state change AFTER the original create turn a replay into a refusal.
//
// COUNTERFACTUAL VEHICLE for the idempotency-before-validation ordering: move
// the Idempotency-Key lookup back below the body checks and this goes red with
// a 400 validation_failed.
func TestCreateCampaign_IdempotentReplay_PrecedesProviderValidation(t *testing.T) {
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo})

	// FIRST call: `provider` names a registered id, so it is created normally.
	stubRegisteredWorkItemProviders(t, []string{workmgmt.Default().Provider})
	body := `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","provider":"` + workmgmt.Default().Provider + `"}`
	first := postCampaignWithKey(t, s, body, "replay-key-3645")
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201 (body=%s)", first.Code, first.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode first: %v", err)
	}

	// DEPLOYMENT STATE CHANGES: that provider is no longer registered. Seeded
	// BY CONSTRUCTION through the seam, never by calling the control.
	stubRegisteredWorkItemProviders(t, []string{"some_other_provider"})

	second := postCampaignWithKey(t, s, body, "replay-key-3645")
	if second.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200 (body=%s) — a replay must return the stored response, not re-validate the body", second.Code, second.Body.String())
	}
	var replayed campaignResponse
	if err := json.Unmarshal(second.Body.Bytes(), &replayed); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if replayed.ID != created.ID {
		t.Errorf("replay id = %s, want the stored campaign %s", replayed.ID, created.ID)
	}
	if !replayed.Idempotent {
		t.Error("replay response is not flagged idempotent")
	}
}

// TestCreateCampaign_GitLabProvider_EpicChildrenUnsupported pins that selecting
// a provider by id (`provider: gitlab`) that resolves to a File-only instance
// reaches 501 epic_children_unsupported naming the RESOLVED id. The fake is a
// File-only stand-in: the REAL gitlab provider serves both campaign sources
// since #3658 (TestCreateCampaign_GitLabItems_RealProvider_E2E), so this now
// pins the resolved-id refusal shape, not the GitLab capability surface.
func TestCreateCampaign_GitLabProvider_EpicChildrenUnsupported(t *testing.T) {
	stubConventionsProvider(t, workmgmt.Conventions{Provider: workmgmt.Default().Provider})
	stubRegisteredWorkItemProviders(t, []string{workmgmt.Default().Provider, "gitlab"})
	// A File-only provider (the pre-#3658 GitLab capability surface).
	stubWorkItemProviderLookup(t, func(id string) (workmgmt.Provider, error) {
		return &fakeFileOnlyProvider{name: id}, nil
	})
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","provider":"gitlab"}`)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "epic_children_unsupported" {
		t.Fatalf("code = %q, want epic_children_unsupported", code)
	}
	// The 501 names the RESOLVED provider, not the conventions one.
	if details["provider"] != "gitlab" {
		t.Errorf("details.provider = %v, want the RESOLVED gitlab (not the conventions default)", details["provider"])
	}
}

// fakeFileOnlyProvider implements Provider and NOTHING else — a File-only
// capability surface (the jira provider's; gitlab's before #3658).
type fakeFileOnlyProvider struct{ name string }

func (f *fakeFileOnlyProvider) Name() string { return f.name }

func (f *fakeFileOnlyProvider) File(_ context.Context, _ workmgmt.ProviderRequest) (*workmgmt.CreatedItem, error) {
	return &workmgmt.CreatedItem{Provider: f.name}, nil
}

// --- advisory admission screen (#3649) ---

// admissionScreenDAG is a two-candidate set: #100 declared runnable:no, #101
// naming a forbidden path in its body.
func admissionScreenDAG() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{
			{Number: 100, Title: "record a decision", NotRunnable: true},
			{Number: 101, Title: "ci tweak", Body: "Update `.gitlab-ci.yml` to cache modules."},
		},
	}
}

func decodeCreatedCampaign(t *testing.T, w *httptest.ResponseRecorder) campaignResponse {
	t.Helper()
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	return created
}

// TestCreateCampaign_AdmissionScreen_ReportedOnCreateResponse is the
// cross-boundary DONE-MEANS test: the REAL POST /v0/campaigns, a work-management
// provider returning a runnable:no child and a child naming `.gitlab-ci.yml`,
// and a GitHub client serving a spec whose implement stage forbids it. The
// DECODED response carries an admission_screen naming both, plus one audit row.
func TestCreateCampaign_AdmissionScreen_ReportedOnCreateResponse(t *testing.T) {
	registerEpicProvider(t, &fakeEpicProvider{result: admissionScreenDAG()})
	repo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	gh := screenGitHub(t, newFakeGitHubForRuns(screenSpecYAML))
	s := New(Config{CampaignRepo: repo, AuditRepo: aud, GitHub: gh})

	created := decodeCreatedCampaign(t, postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`))
	sc := created.AdmissionScreen
	if sc == nil {
		t.Fatal("admission_screen absent from the create response")
	}
	want := []campaignScreenFinding{
		{Issue: 100, Kind: campaignScreenKindNotRunnable},
		{Issue: 101, Kind: campaignScreenKindForbiddenPath, Path: ".gitlab-ci.yml", Location: "body", ForbiddenPattern: ".gitlab-ci.yml"},
	}
	if !reflect.DeepEqual(sc.Findings, want) || !sc.Advisory || !sc.ForbiddenPathsScreened || sc.Truncated {
		t.Fatalf("admission_screen = %+v, want findings %+v advisory+screened", sc, want)
	}
	// #5267: the block names the one workflow the screen checked (the driver's
	// workflow, feature_change by default), not a union across workflows.
	if sc.WorkflowID != "feature_change" {
		t.Errorf("admission_screen.workflow_id = %q, want feature_change", sc.WorkflowID)
	}
	if n := aud.count(categoryCampaignAdmissionScreened); n != 1 {
		t.Errorf("%s audits = %d, want 1", categoryCampaignAdmissionScreened, n)
	}
	// Advisory: both candidates were still admitted.
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("persisted items = %d, want 2 (the screen never excludes)", len(items))
	}
}

// TestCreateCampaign_AdmissionScreen_AbsentOnCleanSet: a clean candidate set
// yields no admission_screen key and no audit.
func TestCreateCampaign_AdmissionScreen_AbsentOnCleanSet(t *testing.T) {
	registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
	aud := &campaignAuditRecorder{}
	gh := screenGitHub(t, newFakeGitHubForRuns(screenSpecYAML))
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), AuditRepo: aud, GitHub: gh})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	decodeCreatedCampaign(t, w)
	if strings.Contains(w.Body.String(), "admission_screen") {
		t.Errorf("clean set carries admission_screen: %s", w.Body.String())
	}
	if n := aud.count(categoryCampaignAdmissionScreened); n != 0 {
		t.Errorf("%s audits = %d, want 0", categoryCampaignAdmissionScreened, n)
	}
}

// TestCreateCampaign_AdmissionScreen_OmittedOnGet: the block is
// create-response-only (never persisted), mirroring satisfied_dependencies.
func TestCreateCampaign_AdmissionScreen_OmittedOnGet(t *testing.T) {
	registerEpicProvider(t, &fakeEpicProvider{result: admissionScreenDAG()})
	gh := screenGitHub(t, newFakeGitHubForRuns(screenSpecYAML))
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: gh})

	created := decodeCreatedCampaign(t, postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`))
	if created.AdmissionScreen == nil {
		t.Fatal("precondition: create response carries no admission_screen")
	}
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+created.ID.String(), nil)
	req.SetPathValue("campaign_id", created.ID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaign(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("get status = %d (body=%s)", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "admission_screen") {
		t.Errorf("GET carries admission_screen: %s", w.Body.String())
	}
}

// TestCreateCampaign_AdmissionScreen_NoEpicSource_ScreensBody drives the
// no-epic (#2051) items-only source end to end: the class-2 screen reads the
// resolver's EpicChild.Body there too. (The github provider populating Body at
// its ResolveDependencies site is pinned by the workmgmt/github package's own
// TestResolveDependencies_PopulatesBody.)
func TestCreateCampaign_AdmissionScreen_NoEpicSource_ScreensBody(t *testing.T) {
	registerIssueSetProvider(t, &fakeIssueSetProvider{result: &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{
			{Number: 101, Title: "first", Body: "rewrite .github/workflows/ci.yml"},
			{Number: 102, Title: "second"},
		},
	}})
	gh := screenGitHub(t, newFakeGitHubForRuns(screenSpecYAML))
	s := New(Config{CampaignRepo: newFakeCampaignRepo(), GitHub: gh})

	created := decodeCreatedCampaign(t, postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:101","issue:102"]}`))
	sc := created.AdmissionScreen
	if sc == nil || len(sc.Findings) != 1 || sc.Findings[0].Issue != 101 ||
		sc.Findings[0].Path != ".github/workflows/ci.yml" || sc.Findings[0].ForbiddenPattern != ".github/workflows/**" {
		t.Fatalf("admission_screen = %+v, want one body-sourced .github/workflows/** finding on #101", sc)
	}
}

// TestCreateCampaign_AdmissionScreen_OnlyAdmittedItems: an epic_ref + items
// subset screens only the ASSEMBLED items — a runnable:no sibling the subset
// excluded is never reported.
func TestCreateCampaign_AdmissionScreen_OnlyAdmittedItems(t *testing.T) {
	registerEpicProvider(t, &fakeEpicProvider{result: &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{
			{Number: 100, Title: "excluded", NotRunnable: true},
			{Number: 101, Title: "admitted"},
		},
	}})
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","items":["issue:101"]}`)
	decodeCreatedCampaign(t, w)
	if strings.Contains(w.Body.String(), "admission_screen") {
		t.Errorf("excluded sibling was screened: %s", w.Body.String())
	}
}

// --- the REAL gitlab provider behind the campaign handler (#3658) ---

// fakeGitLabAPI is an in-memory workmgmtgitlab.API: the REAL gitlab provider is
// constructed over it, so these tests cross the handler -> provider ->
// gitlabclient-seam boundary with only the transport faked. Every piece of
// bookkeeping is mutex-guarded: the provider fans GetIssue / ListIssueLinks out
// over a bounded worker pool (AGENTS.md #3226), so an unguarded map would make
// a -race red attributable to the fake rather than to the control under test.
type fakeGitLabAPI struct {
	mu        sync.Mutex
	projectID int
	issues    map[int]*gitlabclient.Issue
	links     map[int][]gitlabclient.IssueLink
	calls     int // every API call, of any kind
	created   int
}

func newFakeGitLabAPI(projectID int) *fakeGitLabAPI {
	return &fakeGitLabAPI{
		projectID: projectID,
		issues:    map[int]*gitlabclient.Issue{},
		links:     map[int][]gitlabclient.IssueLink{},
	}
}

// addIssue seeds one open issue; blockedBy names local is_blocked_by targets
// and relatesTo local relates_to links.
func (f *fakeGitLabAPI) addIssue(iid int, title, body string, blockedBy, relatesTo []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues[iid] = &gitlabclient.Issue{
		IID: iid, Title: title, Description: body, State: "opened",
		WebURL: "https://gitlab.example/group/app/-/issues/" + strconv.Itoa(iid),
	}
	for _, t := range blockedBy {
		f.links[iid] = append(f.links[iid], gitlabclient.IssueLink{IID: t, ProjectID: f.projectID, LinkType: "is_blocked_by"})
	}
	for _, t := range relatesTo {
		f.links[iid] = append(f.links[iid], gitlabclient.IssueLink{IID: t, ProjectID: f.projectID, LinkType: "relates_to"})
	}
}

func (f *fakeGitLabAPI) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeGitLabAPI) GetProject(_ context.Context, _ string) (*gitlabclient.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return &gitlabclient.Project{ID: f.projectID, WebURL: "https://gitlab.example/group/app"}, nil
}

func (f *fakeGitLabAPI) CreateIssue(_ context.Context, _ int, p gitlabclient.CreateIssueParams) (*gitlabclient.CreatedIssue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.created++
	iid := 900 + f.created
	return &gitlabclient.CreatedIssue{IID: iid, WebURL: "https://gitlab.example/group/app/-/issues/" + strconv.Itoa(iid)}, nil
}

func (f *fakeGitLabAPI) LinkIssues(_ context.Context, _, _, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return nil
}

func (f *fakeGitLabAPI) GetIssue(_ context.Context, _, iid int) (*gitlabclient.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	is, ok := f.issues[iid]
	if !ok {
		return nil, fmt.Errorf("fake gitlab: issue %d not found", iid)
	}
	cp := *is
	return &cp, nil
}

func (f *fakeGitLabAPI) ListIssueLinks(_ context.Context, _, iid int) ([]gitlabclient.IssueLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return append([]gitlabclient.IssueLink(nil), f.links[iid]...), nil
}

// registerRealGitLabProvider registers the REAL gitlab provider over api under
// its production id and points the conventions at it with a gitlab block.
// Non-parallel callers only: it mutates the process-global registry and
// conventionsLoader.
func registerRealGitLabProvider(t *testing.T, api *fakeGitLabAPI) {
	t.Helper()
	workmgmt.Register(workmgmtgitlab.New(api))
	conv := workmgmt.Default()
	conv.Provider = workmgmtgitlab.ProviderName
	conv.GitLab = &workmgmt.GitLabConnection{Project: "group/app"}
	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) { return conv, nil }
	t.Cleanup(func() { conventionsLoader = prev })
}

// TestCreateCampaign_GitLabItems_RealProvider_E2E is the cross-boundary seam for
// #3658: POST /v0/campaigns in items mode against the REAL gitlab provider (only
// the gitlabclient transport is faked). Issue 12 is_blocked_by 11 — the
// GitLab link type the provider maps to depends_on — so the persisted wave DAG
// must carry 12 -> 11, and 13 (no links) must be independent. Before #3658 this
// request answered 501 issue_set_resolution_unsupported.
func TestCreateCampaign_GitLabItems_RealProvider_E2E(t *testing.T) {
	api := newFakeGitLabAPI(55)
	api.addIssue(11, "first", "", nil, nil)
	api.addIssue(12, "second", "", []int{11}, nil)
	api.addIssue(13, "third", "", nil, []int{11}) // relates_to is NOT an edge
	registerRealGitLabProvider(t, api)
	repo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: repo}) // GitHub nil: a gitlab campaign needs none

	w := postCampaign(t, s, `{"repo":"group/app","items":["11","#12","issue:13"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created campaign: %v", err)
	}
	items, err := repo.ListCampaignItemsForCampaign(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	deps := map[string][]string{}
	for _, it := range items {
		deps[it.IssueRef] = it.DependsOn
	}
	if len(deps) != 3 {
		t.Fatalf("persisted items = %v, want exactly {11,12,13}", deps)
	}
	if got := deps["issue:12"]; len(got) != 1 || got[0] != "issue:11" {
		t.Errorf("issue:12 depends_on = %v, want [issue:11] (the is_blocked_by edge)", got)
	}
	if got := deps["issue:11"]; len(got) != 0 {
		t.Errorf("issue:11 depends_on = %v, want none", got)
	}
	if got := deps["issue:13"]; len(got) != 0 {
		t.Errorf("issue:13 depends_on = %v, want none (relates_to is not a dependency)", got)
	}
}

// TestCreateCampaign_GitLabGroupEpicRef_RefusedBeforeAnyProviderCall is operator
// condition 2 of #3658, pinned in-loop: now that the REAL gitlab provider serves
// both campaign sources, a Premium group-epic ref (`group&5`) must STILL be
// refused 422 campaign_epic_ref_group_unsupported — and refused BEFORE any
// provider call, so the fake gitlab API records ZERO calls (no GetProject, no
// GetIssue, no ListIssueLinks). campaign_sources_supported reports both sources
// the provider serves.
func TestCreateCampaign_GitLabGroupEpicRef_RefusedBeforeAnyProviderCall(t *testing.T) {
	api := newFakeGitLabAPI(55)
	api.addIssue(5, "an issue sharing the group epic's number", "", nil, nil)
	registerRealGitLabProvider(t, api)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaign(t, s, `{"repo":"group/app","epic_ref":"group&5"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "campaign_epic_ref_group_unsupported" {
		t.Fatalf("code = %q, want campaign_epic_ref_group_unsupported (body=%s)", code, w.Body.String())
	}
	srcs, _ := details["campaign_sources_supported"].([]any)
	if len(srcs) != 2 || srcs[0] != "epic_ref" || srcs[1] != "items" {
		t.Errorf("campaign_sources_supported = %v, want [epic_ref items] for the gitlab provider", details["campaign_sources_supported"])
	}
	if n := api.callCount(); n != 0 {
		t.Errorf("gitlab API called %d times, want 0 — a group-epic ref must be refused before any forge round-trip", n)
	}
}

// --- E72.24 / #3563: the issue-closed settle's classifier matrix + surfaces ---

// TestGetCampaignStatus_IssueClosedSettle_TwoPollTransition is the E72.24
// (#3563) headline cross-boundary done-means, exactly the transition the issue's
// Done-means specifies: poll 1 reports the item non-terminal with next_action
// naming it; the forge then closes the issue; poll 2 reports it settled with
// resolved_by=issue_closed.
//
// It is written as a TWO-POLL test on purpose — a single-poll assertion cannot
// distinguish "settled on observing the closure" from "was already settled at
// seed time", and the observation-triggered transition is the whole behavior.
// Both closure outcomes are covered as sibling subtests: completed -> succeeded
// (rollup.done) and not_planned -> cancelled (rollup.cancelled, NO start_run).
func TestGetCampaignStatus_IssueClosedSettle_TwoPollTransition(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stateReason string
		wantState   campaign.ItemState
		// inDone reports which rollup slice the settled ref must land in.
		inDone bool
	}{
		{"completed_settles_succeeded", "completed", campaign.ItemStateSucceeded, true},
		{"not_planned_settles_cancelled", "not_planned", campaign.ItemStateCancelled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			aud := &campaignAuditRecorder{}
			// Poll 1: the issue is still OPEN.
			ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
				100: {state: "open", stateReason: ""},
			}}
			s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
				cItem("issue:100", nil, campaign.ItemStatePending),
			})
			c.State = campaign.StateRunning

			st1 := getCampaignStatusBody(t, s, c.ID)
			if len(st1.Items) != 1 || st1.Items[0].State != string(campaign.ItemStatePending) {
				t.Fatalf("poll 1 items = %+v, want one pending item", st1.Items)
			}
			if st1.Items[0].ResolvedBy != "" {
				t.Errorf("poll 1 resolved_by = %q, want absent (nothing settled yet)", st1.Items[0].ResolvedBy)
			}
			if st1.NextAction.Action != "start_run" || st1.NextAction.IssueRef != "issue:100" {
				t.Errorf("poll 1 next_action = %+v, want start_run issue:100 (non-terminal)", st1.NextAction)
			}
			if n := aud.count("campaign_issue_settled"); n != 0 {
				t.Fatalf("poll 1 campaign_issue_settled = %d, want 0", n)
			}

			// The forge closes the issue between polls.
			ghState.issues[100] = runlessIssue{state: "closed", stateReason: tc.stateReason}

			st2 := getCampaignStatusBody(t, s, c.ID)
			if len(st2.Items) != 1 || st2.Items[0].State != string(tc.wantState) {
				t.Fatalf("poll 2 items = %+v, want one %s item", st2.Items, tc.wantState)
			}
			if st2.Items[0].ResolvedBy != campaign.ResolvedByIssueClosed {
				t.Errorf("poll 2 resolved_by = %q, want %q", st2.Items[0].ResolvedBy, campaign.ResolvedByIssueClosed)
			}
			if tc.inDone {
				if !containsRef(st2.Rollup.Done, "issue:100") {
					t.Errorf("poll 2 rollup.Done = %v, want to contain issue:100", st2.Rollup.Done)
				}
			} else {
				if !containsRef(st2.Rollup.Cancelled, "issue:100") {
					t.Errorf("poll 2 rollup.Cancelled = %v, want to contain issue:100", st2.Rollup.Cancelled)
				}
				if containsRef(st2.Rollup.Done, "issue:100") {
					t.Errorf("poll 2 rollup.Done = %v, must NOT contain an abandoned issue", st2.Rollup.Done)
				}
			}
			// Either way the settled item is no longer offered for a run.
			if st2.NextAction.Action == "start_run" && st2.NextAction.IssueRef == "issue:100" {
				t.Errorf("poll 2 next_action = %+v, must not offer start_run for a settled item", st2.NextAction)
			}
			if n := aud.count("campaign_issue_settled"); n != 1 {
				t.Errorf("poll 2 campaign_issue_settled = %d, want 1", n)
			}
			// IDEMPOTENT: a third poll re-observes the same closure and settles
			// nothing further (the item is no longer in a settleable from-state).
			getCampaignStatusBody(t, s, c.ID)
			if n := aud.count("campaign_issue_settled"); n != 1 {
				t.Errorf("poll 3 campaign_issue_settled = %d, want still 1 (idempotent)", n)
			}
		})
	}
}

// TestGetCampaignStatus_ClosedIssueClassifierMatrix drives ONE case per
// enumerated branch of classifyClosedIssueOutcome through the REAL status route,
// asserting the OBSERVED outcome rather than the classifier's return value.
//
// The three settling reasons and the four non-settling ones each have their own
// row: an unrecognised reason, `reopened`, an EMPTY reason and an open issue must
// all leave the item exactly as it stands — that is the fail-closed default arm,
// and it is the control that keeps an unrecognised closure from being read as a
// delivery.
func TestGetCampaignStatus_ClosedIssueClassifierMatrix(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       string
		stateReason string
		// wantState is the item state after the poll. Pending means UNSETTLED.
		wantState campaign.ItemState
		wantMark  bool
	}{
		{"closed_completed", "closed", "completed", campaign.ItemStateSucceeded, true},
		{"closed_not_planned", "closed", "not_planned", campaign.ItemStateCancelled, true},
		{"closed_duplicate", "closed", "duplicate", campaign.ItemStateCancelled, true},
		// --- fail-closed default arm: every row below is left UNSETTLED.
		{"closed_empty_reason", "closed", "", campaign.ItemStatePending, false},
		{"closed_reopened", "closed", "reopened", campaign.ItemStatePending, false},
		{"closed_unrecognised_reason", "closed", "wontfix_someday", campaign.ItemStatePending, false},
		{"open", "open", "", campaign.ItemStatePending, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			aud := &campaignAuditRecorder{}
			ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
				100: {state: tc.state, stateReason: tc.stateReason},
			}}
			s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
				cItem("issue:100", nil, campaign.ItemStatePending),
			})
			c.State = campaign.StateRunning

			st := getCampaignStatusBody(t, s, c.ID)
			if len(st.Items) != 1 {
				t.Fatalf("items = %+v, want one", st.Items)
			}
			if got := st.Items[0].State; got != string(tc.wantState) {
				t.Errorf("item state = %q, want %q", got, tc.wantState)
			}
			wantMark := ""
			if tc.wantMark {
				wantMark = campaign.ResolvedByIssueClosed
			}
			if got := st.Items[0].ResolvedBy; got != wantMark {
				t.Errorf("resolved_by = %q, want %q", got, wantMark)
			}
			wantAudits := 0
			if tc.wantMark {
				wantAudits = 1
			}
			if n := aud.count("campaign_issue_settled"); n != wantAudits {
				t.Errorf("campaign_issue_settled = %d, want %d", n, wantAudits)
			}
			// No settle means no write at all through the atomic settle path.
			wantCalls := wantAudits
			if crepo.settleClosedIssueCalls != wantCalls {
				t.Errorf("settleClosedIssueCalls = %d, want %d", crepo.settleClosedIssueCalls, wantCalls)
			}
		})
	}
}

// TestGetCampaignStatus_ClosedUnrecognisedReasonLeavesItemUnsettled is the
// dedicated COUNTERFACTUAL VEHICLE for the classifier's fail-closed default arm.
// Deleting that arm (so any closed issue classifies as completed) makes this test
// go RED: the item settles succeeded and an audit fires.
//
// It exists separately from the matrix above so the counterfactual is run against
// one named test rather than a table whose other rows would mask the signal.
func TestGetCampaignStatus_ClosedUnrecognisedReasonLeavesItemUnsettled(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "wontfix_someday"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Items) != 1 || st.Items[0].State != string(campaign.ItemStatePending) {
		t.Errorf("items = %+v, want one PENDING item (an unrecognised state_reason must not settle)", st.Items)
	}
	if st.Items[0].ResolvedBy != "" {
		t.Errorf("resolved_by = %q, want absent", st.Items[0].ResolvedBy)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0", n)
	}
	if crepo.settleClosedIssueCalls != 0 {
		t.Errorf("settleClosedIssueCalls = %d, want 0 (nothing written)", crepo.settleClosedIssueCalls)
	}
}

// TestGetCampaignStatus_ClosedIssueNonIssueRef_NotSettled: an item whose ref is
// not an `issue:N` token (a Jira key) has no forge issue to read, so it is never
// a candidate and no GetIssue is attempted for it.
func TestGetCampaignStatus_ClosedIssueNonIssueRef_NotSettled(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{}}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("PROJ-123", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Items) != 1 || st.Items[0].State != string(campaign.ItemStatePending) {
		t.Errorf("items = %+v, want one pending item", st.Items)
	}
	if ghState.issueCalls != 0 {
		t.Errorf("issueCalls = %d, want 0 (a non issue:N ref is never fetched)", ghState.issueCalls)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0", n)
	}
}

// TestGetCampaignStatus_AllItemsTerminalDerivesSucceeded asserts the campaign
// DERIVATION over an issue-closed settle: a campaign whose LAST non-terminal item
// settles this way derives campaign state succeeded through the status route.
//
// The seeded pair is deliberately one already-succeeded item plus one pending
// item whose issue is closed-as-completed, so the settle is what takes the
// campaign terminal rather than the seed.
func TestGetCampaignStatus_AllItemsTerminalDerivesSucceeded(t *testing.T) {
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		101: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStateSucceeded),
		cItem("issue:101", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if st.Campaign.State != string(campaign.StateSucceeded) {
		t.Errorf("campaign state = %q, want succeeded (the settle took the last item terminal)", st.Campaign.State)
	}
	if len(st.Rollup.Done) != 2 {
		t.Errorf("rollup.Done = %v, want both items done", st.Rollup.Done)
	}
	if st.NextAction.Action != "complete" {
		t.Errorf("next_action = %+v, want complete", st.NextAction)
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateSucceeded {
		t.Errorf("persisted campaign state = %q, want succeeded", got)
	}
}

// TestStartCampaignItemRun_RefusesIssueClosedCancelledItem is the operator-verb
// half of the #3563 single-control claim: handleStartCampaignItemRun's DAG gate
// IS campaign.NextEligible, so the Restartable suppression makes the start verb
// refuse an issue-closed cancellation with no second guard.
//
// Run over a REAL Postgres because the assertion is on COMMITTED STATE, not only
// on error identity (per the counterfactual rules): a control that fires and is
// then rolled back returns a byte-identical 409, so the item row is RE-READ after
// the call to prove no run was linked and the state did not move.
//
// The cancelled+marked state is seeded through the repository's own settle
// method, NOT through the engine conjunct under test, so a RED under that
// conjunct's deletion lands on the behavioral assertion and never on setup.
func TestStartCampaignItemRun_RefusesIssueClosedCancelledItem(t *testing.T) {
	ctx := context.Background()
	s, campaigns, _, _ := newCampaignStartServerPG(t)

	c, err := campaigns.CreateCampaign(ctx, campaign.CreateCampaignParams{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99", WorkingDir: seededCampaignWorkingDir,
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	it, err := campaigns.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:100"})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	// Seed the abandoned shape: cancelled WITH the issue-closed marker.
	settled, err := campaigns.SettleCampaignItemForClosedIssue(ctx, it.ID, campaign.ItemStateCancelled)
	if err != nil {
		t.Fatalf("seed issue-closed cancellation: %v", err)
	}
	if settled.ResolvedBy != campaign.ResolvedByIssueClosed {
		t.Fatalf("seeded resolved_by = %q, want %q", settled.ResolvedBy, campaign.ResolvedByIssueClosed)
	}
	if _, err := campaigns.TransitionCampaign(ctx, c.ID, campaign.StateRunning); err != nil {
		t.Fatalf("campaign→running: %v", err)
	}

	// The status surface must not advertise the item either.
	st := getCampaignStatusBody(t, s, c.ID)
	if st.NextAction.Action == "start_run" && st.NextAction.IssueRef == "issue:100" {
		t.Errorf("next_action = %+v, must not offer start_run for an abandoned issue", st.NextAction)
	}

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "item_not_eligible" {
		t.Fatalf("start = %d/%s, want 409 item_not_eligible (body=%s)", w.Code, decodeCampaignError(t, w), w.Body.String())
	}
	// COMMITTED STATE: the refusal wrote nothing — no run link, state unmoved,
	// marker intact. Error identity alone cannot prove this.
	after, err := campaigns.GetCampaignItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("re-read item: %v", err)
	}
	if after.RunID != nil {
		t.Errorf("item run_id = %v, want nil (the refusal must mint and link NO run)", after.RunID)
	}
	if after.State != campaign.ItemStateCancelled {
		t.Errorf("item state = %q, want cancelled (unmoved)", after.State)
	}
	if after.ResolvedBy != campaign.ResolvedByIssueClosed {
		t.Errorf("item resolved_by = %q, want %q (unmoved)", after.ResolvedBy, campaign.ResolvedByIssueClosed)
	}
}

// TestStartCampaignItemRun_OperatorCancelledStaysStartable is the ANTI-OVER-REACH
// pin paired with TestStartCampaignItemRun_RefusesIssueClosedCancelledItem: the
// verb refuses ONLY an issue-closed cancellation. An OPERATOR cancellation
// (resolved_by == "", seeded by construction through the ordinary transition
// path, never through a settle) is still restartable, exactly as #1729 shipped
// it. It must stay GREEN under the same deletion that reddens its sibling.
func TestStartCampaignItemRun_OperatorCancelledStaysStartable(t *testing.T) {
	ctx := context.Background()
	s, campaigns, _, _ := newCampaignStartServerPG(t)

	c, err := campaigns.CreateCampaign(ctx, campaign.CreateCampaignParams{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99", WorkingDir: seededCampaignWorkingDir,
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	it, err := campaigns.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:100"})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	// Operator cancellation: the ordinary guarded transition, which stamps no
	// marker. Asserted, so the fixture cannot silently drift.
	cancelled, err := campaigns.TransitionCampaignItem(ctx, it.ID, campaign.ItemStateCancelled)
	if err != nil {
		t.Fatalf("→cancelled: %v", err)
	}
	if cancelled.ResolvedBy != campaign.ResolvedByUnset {
		t.Fatalf("operator-cancelled resolved_by = %q, want %q", cancelled.ResolvedBy, campaign.ResolvedByUnset)
	}
	if _, err := campaigns.TransitionCampaign(ctx, c.ID, campaign.StateRunning); err != nil {
		t.Fatalf("campaign→running: %v", err)
	}

	st := getCampaignStatusBody(t, s, c.ID)
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:100" {
		t.Fatalf("next_action = %+v, want start_run issue:100 (an operator cancellation is restartable)", st.NextAction)
	}
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
}

// TestGetCampaignStatus_OutOfBandTerminal_NotPlanned_NotSettled pins the
// class-B COMPLETED-ONLY guard (#3563): the out-of-band-terminal arm settles only
// on a closed-as-COMPLETED issue, because a run-linked item is ALREADY terminal
// and a not_planned/duplicate closure would settle it to a state it effectively
// already holds — while reaching the guard-bypassing SettleCampaignItemOutOfBand,
// whose only target is succeeded.
//
// Deleting the `if isClassB && target != ItemStateSucceeded` guard makes this
// test go RED: the cancelled item settles SUCCEEDED off an abandonment.
func TestGetCampaignStatus_OutOfBandTerminal_NotPlanned_NotSettled(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := newFakeRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "not_planned"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	runID := seedTerminalRun(t, rrepo, run.StateCancelled)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateCancelled, runID),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Items) != 1 {
		t.Fatalf("items = %+v, want one", st.Items)
	}
	if got := st.Items[0].State; got != string(campaign.ItemStateCancelled) {
		t.Errorf("item state = %q, want cancelled (a non-delivery closure must not settle a run-linked terminal item)", got)
	}
	if containsRef(st.Rollup.Done, "issue:100") {
		t.Errorf("rollup.Done = %v, must NOT contain issue:100", st.Rollup.Done)
	}
	if crepo.settleOOBCalls != 0 {
		t.Errorf("settleOOBCalls = %d, want 0 (the guard-bypassing settle is never reached)", crepo.settleOOBCalls)
	}
	if n := aud.count("campaign_issue_settled"); n != 0 {
		t.Errorf("campaign_issue_settled = %d, want 0", n)
	}
}

// TestGetCampaignStatus_OutOfBandTerminal_Completed_StampsResolvedBy is the
// positive control paired with the guard above: a run-linked CANCELLED item whose
// issue IS closed-as-completed still settles succeeded through
// SettleCampaignItemOutOfBand, now ALSO carrying resolved_by=issue_closed and its
// retained run_id in the audit. It must stay GREEN under the class-B guard's
// deletion, which is what makes that RED discrimination.
func TestGetCampaignStatus_OutOfBandTerminal_Completed_StampsResolvedBy(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := newFakeRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	runID := seedTerminalRun(t, rrepo, run.StateCancelled)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateCancelled, runID),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Items) != 1 || st.Items[0].State != string(campaign.ItemStateSucceeded) {
		t.Fatalf("items = %+v, want one succeeded item", st.Items)
	}
	if st.Items[0].ResolvedBy != campaign.ResolvedByIssueClosed {
		t.Errorf("resolved_by = %q, want %q", st.Items[0].ResolvedBy, campaign.ResolvedByIssueClosed)
	}
	if crepo.settleOOBCalls != 1 {
		t.Errorf("settleOOBCalls = %d, want 1", crepo.settleOOBCalls)
	}
	p := settledAuditPayload(t, aud)
	if p["resolved_by"] != campaign.ResolvedByIssueClosed {
		t.Errorf("audit resolved_by = %v, want %q", p["resolved_by"], campaign.ResolvedByIssueClosed)
	}
	if p["run_id"] != runID.String() {
		t.Errorf("audit run_id = %v, want %s retained (the class-B distinguishing field)", p["run_id"], runID)
	}
	if p["state_reason"] != "completed" {
		t.Errorf("audit state_reason = %v, want completed", p["state_reason"])
	}
}

// ---------------------------------------------------------------------------
// awaiting_human: the derived NON-terminal campaign state (E72.33 / #3660)
// ---------------------------------------------------------------------------

// TestGetCampaignStatus_AwaitingHumanWhenOnlyHumanLedRemains is the DONE-MEANS
// test for #3660, run over a REAL Postgres because it crosses the whole change in
// ONE test: engine -> DeriveState -> TransitionCampaign -> the migration-0087
// campaigns_state_check -> the wire payload. A per-layer unit would pass while the
// CHECK rejected the write.
//
// Fixture: item A autonomy:medium SUCCEEDED, item B autonomy:low PENDING with no
// depends_on. B's stored tier starts EMPTY and its issue carries autonomy:low, so
// the reconcile-on-read autonomy refresh reports a change and the read re-derives
// — which is how the campaign row reaches awaiting_human on this poll rather than
// waiting for another trigger.
func TestGetCampaignStatus_AwaitingHumanWhenOnlyHumanLedRemains(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)
	ctx := context.Background()

	c, err := repo.CreateCampaign(ctx, campaign.CreateCampaignParams{Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99"})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	itemA, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{
		CampaignID: c.ID, IssueRef: "issue:100", Autonomy: "medium",
	})
	if err != nil {
		t.Fatalf("create item A: %v", err)
	}
	if _, err := repo.TransitionCampaignItem(ctx, itemA.ID, campaign.ItemStateSucceeded); err != nil {
		t.Fatalf("transition item A to succeeded: %v", err)
	}
	if _, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{
		CampaignID: c.ID, IssueRef: "issue:101",
	}); err != nil {
		t.Fatalf("create item B: %v", err)
	}

	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		101: {state: "open", labels: []string{"type:feature", "autonomy:low"}},
	}}
	s := New(Config{CampaignRepo: repo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{},
		GitHub: newRunlessGitHubClient(t, ghState)})

	st := getCampaignStatusBody(t, s, c.ID)
	if st.Campaign.State != string(campaign.StateAwaitingHuman) {
		t.Errorf("campaign.state = %q, want awaiting_human (the only open item is human-led)", st.Campaign.State)
	}
	if st.NextAction.Action != "attend_human_led" {
		t.Errorf("next_action.action = %q, want attend_human_led (awaiting_human is NON-terminal, so #2681 never rewrites it to closed)", st.NextAction.Action)
	}
	if !strings.Contains(st.NextAction.Detail, "issue:101") {
		t.Errorf("next_action.detail = %q, want it to NAME the remaining human-led ref", st.NextAction.Detail)
	}
	if !strings.Contains(st.NextAction.Detail, "1 human-led") {
		t.Errorf("next_action.detail = %q, want it to carry the count \"1 human-led\"", st.NextAction.Detail)
	}
	if !containsRefTest(st.Rollup.HumanLed, "issue:101") {
		t.Errorf("rollup.human_led = %v, want it to contain issue:101", st.Rollup.HumanLed)
	}
	// COMMITTED STATE: the derived state was actually WRITTEN through the widened
	// CHECK, not merely reported by the response.
	got, err := repo.GetCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("re-read campaign: %v", err)
	}
	if got.State != campaign.StateAwaitingHuman {
		t.Errorf("persisted campaign state = %q, want awaiting_human", got.State)
	}
}

// TestGetCampaignStatus_AwaitingHumanDetailNamesEveryRef is the shape campaign
// 6e97b69a is actually in: FOUR autonomy:low pending items, no agent-drivable work
// at all. The detail must name all four refs and report count 4 — the enrichment
// #3660 asks for (the pre-change detail named only the first item and no count).
func TestGetCampaignStatus_AwaitingHumanDetailNamesEveryRef(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)
	ctx := context.Background()

	c, err := repo.CreateCampaign(ctx, campaign.CreateCampaignParams{Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99"})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	refs := []string{"issue:201", "issue:202", "issue:203", "issue:204"}
	issues := map[int]runlessIssue{}
	for i, ref := range refs {
		if _, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{
			CampaignID: c.ID, IssueRef: ref,
		}); err != nil {
			t.Fatalf("create item %s: %v", ref, err)
		}
		issues[201+i] = runlessIssue{state: "open", labels: []string{"autonomy:low"}}
	}
	s := New(Config{CampaignRepo: repo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{},
		GitHub: newRunlessGitHubClient(t, &runlessGitHub{installID: 4242, issues: issues})})

	st := getCampaignStatusBody(t, s, c.ID)
	if st.Campaign.State != string(campaign.StateAwaitingHuman) {
		t.Errorf("campaign.state = %q, want awaiting_human (every item is human-led and never started)", st.Campaign.State)
	}
	if st.NextAction.Action != "attend_human_led" {
		t.Errorf("next_action.action = %q, want attend_human_led", st.NextAction.Action)
	}
	if !strings.Contains(st.NextAction.Detail, "4 human-led") {
		t.Errorf("next_action.detail = %q, want the count \"4 human-led\"", st.NextAction.Detail)
	}
	for _, ref := range refs {
		if !strings.Contains(st.NextAction.Detail, ref) {
			t.Errorf("next_action.detail = %q, want it to name %s", st.NextAction.Detail, ref)
		}
	}
}

// TestGetCampaignStatus_RelabelWithoutStartLeavesPending is REVISION FIX 1's
// END-TO-END half (r2) over a REAL persisted row, and counterfactual c9's vehicle.
//
// Sequence: an all-autonomy:low NEVER-STARTED campaign is driven to
// `awaiting_human` by one status read; the operator then relabels one issue
// autonomy:medium WITHOUT starting it; the next status read must re-derive
// `pending` — a state reachable ONLY through the awaiting_human -> pending edge,
// because with zero progress items DeriveState's progress arm cannot return
// Running.
//
// The PERSISTED row is the load-bearing assertion, not the response body: the
// body reports the derived value either way, so only the row read pins the
// transition edge. With the StateAwaitingHuman -> StatePending map entry deleted,
// deriveCampaignAfterChange's ValidCampaignTransition guard silently drops the
// write, the row stays awaiting_human, and next_action still advertises start_run —
// exactly the stuck-state contradiction the fix exists to prevent.
//
// Per binding condition 1, this is where the `next_action == start_run` half is
// asserted; baseCampaignNextAction stays unexported.
func TestGetCampaignStatus_RelabelWithoutStartLeavesPending(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)
	ctx := context.Background()

	c, err := repo.CreateCampaign(ctx, campaign.CreateCampaignParams{Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99"})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	for _, ref := range []string{"issue:100", "issue:101"} {
		if _, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{
			CampaignID: c.ID, IssueRef: ref,
		}); err != nil {
			t.Fatalf("create item %s: %v", ref, err)
		}
	}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "open", labels: []string{"autonomy:low"}},
		101: {state: "open", labels: []string{"autonomy:low"}},
	}}
	s := New(Config{CampaignRepo: repo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{},
		GitHub: newRunlessGitHubClient(t, ghState)})

	// POLL 1 persists awaiting_human.
	first := getCampaignStatusBody(t, s, c.ID)
	if first.Campaign.State != string(campaign.StateAwaitingHuman) {
		t.Fatalf("poll 1 campaign.state = %q, want awaiting_human (setup)", first.Campaign.State)
	}
	if persisted, err := repo.GetCampaign(ctx, c.ID); err != nil {
		t.Fatalf("re-read campaign after poll 1: %v", err)
	} else if persisted.State != campaign.StateAwaitingHuman {
		t.Fatalf("persisted state after poll 1 = %q, want awaiting_human (setup)", persisted.State)
	}

	// THE RELABEL, with no start: issue:100 becomes autonomy:medium at the forge.
	ghState.mu.Lock()
	ghState.issues[100] = runlessIssue{state: "open", labels: []string{"autonomy:medium"}}
	ghState.mu.Unlock()

	// POLL 2 must re-derive pending and PERSIST it.
	second := getCampaignStatusBody(t, s, c.ID)
	if second.Campaign.State != string(campaign.StatePending) {
		t.Errorf("poll 2 campaign.state = %q, want pending (the relabelled item is Eligible, so the awaiting_human arm must stop firing)", second.Campaign.State)
	}
	if second.NextAction.Action != "start_run" || second.NextAction.IssueRef != "issue:100" {
		t.Errorf("poll 2 next_action = %+v, want start_run on issue:100", second.NextAction)
	}
	// THE ASSERTION THAT PINS THE EDGE: the committed row, not the body.
	persisted, err := repo.GetCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("re-read campaign after poll 2: %v", err)
	}
	if persisted.State != campaign.StatePending {
		t.Errorf("PERSISTED campaign state after relabel = %q, want pending — the awaiting_human -> pending edge was refused and the row STUCK while next_action advertised start_run", persisted.State)
	}
}

// TestListCampaigns_StateFilterAcceptsAwaitingHuman asserts the state-vocabulary
// widening at the list handler: ?state=awaiting_human is a 200, and a bogus state
// still 400s validation_failed (the widening did not open the filter).
//
// COUNTERFACTUAL c6: deleting the validCampaignStates entry makes the first
// request take the 400 branch.
func TestListCampaigns_StateFilterAcceptsAwaitingHuman(t *testing.T) {
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns?state=awaiting_human", nil)
	w := httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for ?state=awaiting_human (body=%s)", w.Code, w.Body.String())
	}

	// The closed set is still closed.
	req = httptest.NewRequest(http.MethodGet, "/v0/campaigns?state=awaiting_humans", nil)
	w = httptest.NewRecorder()
	s.handleListCampaigns(w, withAuth(req))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a bogus state", w.Code)
	}
	if code := decodeCampaignError(t, w); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if !strings.Contains(w.Body.String(), "awaiting_human") {
		t.Errorf("400 detail should enumerate awaiting_human: %s", w.Body.String())
	}
}

// TestStartCampaignItemRun_AwaitingHumanCampaignIsStartable asserts the
// campaign-state gate widening: an awaiting_human campaign is NOT refused
// campaign_not_startable — the request reaches the ITEM gate, which refuses
// item_human_led for a still-low item and SUCCEEDS (201) for an item whose
// refreshed tier is medium.
//
// COUNTERFACTUAL c5: restoring the pre-change three-state condition makes the 201
// arm return 409 campaign_not_startable instead.
func TestStartCampaignItemRun_AwaitingHumanCampaignIsStartable(t *testing.T) {
	// Arm 1: still autonomy:low at the forge — the ITEM gate refuses, proving the
	// request got PAST the campaign-state gate.
	t.Run("still low reaches the item gate", func(t *testing.T) {
		crepo := newFakeCampaignRepo()
		s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{},
			GitHub: autonomyStartGitHub(t, []string{"autonomy:low"})})
		c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
			{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"},
		})
		c.State = campaign.StateAwaitingHuman

		w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
		code := decodeCampaignError(t, w)
		if code == "campaign_not_startable" {
			t.Fatalf("code = campaign_not_startable, want the ITEM gate's refusal — an awaiting_human campaign must be startable (body=%s)", w.Body.String())
		}
		if w.Code != http.StatusConflict || code != "item_human_led" {
			t.Fatalf("status/code = %d/%s, want 409 item_human_led", w.Code, code)
		}
	})

	// Arm 2: relabelled autonomy:medium — the targeted refresh runs AFTER the
	// campaign-state gate, so refusing there would make this path unreachable.
	t.Run("relabelled medium starts", func(t *testing.T) {
		crepo := newFakeCampaignRepo()
		s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{},
			GitHub: autonomyStartGitHub(t, []string{"autonomy:medium"})})
		c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
			{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"},
		})
		c.State = campaign.StateAwaitingHuman

		w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 — an awaiting_human campaign whose item was relabelled must be startable (body=%s)", w.Code, w.Body.String())
		}
	})
}

// TestStartCampaignItemRun_AwaitingHumanDerivesRunning asserts the post-start
// derivation widening (step 5c): starting a just-relabelled item on an
// awaiting_human campaign moves the campaign row to `running` in the SAME request,
// instead of leaving it advertising attend_human_led until the next status poll.
//
// COUNTERFACTUAL c8: restoring `c.State == campaign.StatePending` skips the
// derivation and leaves the row at awaiting_human after the 201.
func TestStartCampaignItemRun_AwaitingHumanDerivesRunning(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo, RunRepo: newFakeRepo(), AuditRepo: &campaignAuditRecorder{},
		GitHub: autonomyStartGitHub(t, []string{"autonomy:medium"})})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		{IssueRef: "issue:100", State: campaign.ItemStatePending, Autonomy: "low"},
	})
	c.State = campaign.StateAwaitingHuman

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateRunning {
		t.Errorf("campaign state after the 201 = %q, want running (the awaiting_human -> running derivation must fire in the same request)", got)
	}
}

// TestComputeCampaignNextAction_AwaitingHumanIsNotClosed is the test that goes RED
// if awaiting_human is ever made TERMINAL. The #2681 post-filter rewrites every
// non-complete base action on a terminal campaign into `closed`, whose detail tells
// the operator the campaign will not track the issue — the first of the three
// reasons terminal `succeeded` was rejected for this case.
func TestComputeCampaignNextAction_AwaitingHumanIsNotClosed(t *testing.T) {
	got := computeCampaignNextAction(campaign.StateAwaitingHuman, campaign.Eligibility{
		Done:     []string{"issue:100"},
		HumanLed: []string{"issue:101", "issue:102"},
	})
	if got.Action == "closed" {
		t.Fatalf("action = closed — awaiting_human must be NON-terminal so the #2681 post-filter never fires (detail=%q)", got.Detail)
	}
	if got.Action != "attend_human_led" {
		t.Errorf("action = %q, want attend_human_led", got.Action)
	}
	if got.IssueRef != "issue:101" {
		t.Errorf("issue_ref = %q, want issue:101 (the first human-led ref, unchanged)", got.IssueRef)
	}
	if !strings.Contains(got.Detail, "2 human-led") {
		t.Errorf("detail = %q, want the count \"2 human-led\"", got.Detail)
	}
	for _, ref := range []string{"issue:101", "issue:102"} {
		if !strings.Contains(got.Detail, ref) {
			t.Errorf("detail = %q, want it to name %s", got.Detail, ref)
		}
	}
	// The pre-#3660 guidance sentence is preserved BYTE-IDENTICALLY as the prefix.
	if !strings.Contains(got.Detail, "a human must lead it — do not dispatch an agent run") {
		t.Errorf("detail = %q, want the unchanged guidance sentence", got.Detail)
	}
}

// TestAttendHumanLedDetail_CapsEnumeration pins the enumeration bound: at most
// humanLedRefsInDetail refs are named and the remainder is summarized as a
// "(+N more)" tail, so a large campaign's detail stays bounded rather than
// unbounded-or-truncated. The COUNT always reflects every human-led item.
func TestAttendHumanLedDetail_CapsEnumeration(t *testing.T) {
	refs := make([]string, 0, humanLedRefsInDetail+3)
	for i := 0; i < humanLedRefsInDetail+3; i++ {
		refs = append(refs, fmt.Sprintf("issue:%d", 900+i))
	}
	got := attendHumanLedDetail(refs)
	if !strings.Contains(got, fmt.Sprintf("%d human-led items remain", len(refs))) {
		t.Errorf("detail = %q, want the FULL count %d", got, len(refs))
	}
	if !strings.Contains(got, "(+3 more)") {
		t.Errorf("detail = %q, want a \"(+3 more)\" tail", got)
	}
	// The refs WITHIN the cap are all still enumerated. Without this arm a
	// regression dropping every enumerated ref in the overflow branch still
	// satisfies the count, the tail and the past-the-cap omission below.
	for _, ref := range refs[:humanLedRefsInDetail] {
		if !strings.Contains(got, ref) {
			t.Errorf("detail = %q, want %s enumerated within the cap", got, ref)
		}
	}
	// The capped-off refs are NOT enumerated.
	for _, ref := range refs[humanLedRefsInDetail:] {
		if strings.Contains(got, ref) {
			t.Errorf("detail = %q, should not enumerate %s past the cap", got, ref)
		}
	}
	// Singular wording for exactly one.
	if one := attendHumanLedDetail([]string{"issue:1"}); !strings.Contains(one, "1 human-led item remains: issue:1") {
		t.Errorf("single-item detail = %q, want singular \"1 human-led item remains: issue:1\"", one)
	}
}

// --- native "blocked by" reads and legacy_text warnings (#4028) ---

// fakeCampaignEpicProvider implements BOTH EpicChildrenQuerier and the
// campaign-only CampaignEpicChildrenQuerier, returning DIFFERENT results from
// each so a test can tell which one the campaign epic branch called.
type fakeCampaignEpicProvider struct {
	name           string
	epicResult     *workmgmt.EpicChildrenResult
	campaignResult *workmgmt.EpicChildrenResult
	campaignErr    error
	epicCalls      int
	campaignCalls  int
}

func (f *fakeCampaignEpicProvider) Name() string { return f.name }

func (f *fakeCampaignEpicProvider) File(_ context.Context, _ workmgmt.ProviderRequest) (*workmgmt.CreatedItem, error) {
	return &workmgmt.CreatedItem{Provider: f.name}, nil
}

func (f *fakeCampaignEpicProvider) EpicChildren(_ context.Context, _ workmgmt.EpicChildrenRequest) (*workmgmt.EpicChildrenResult, error) {
	f.epicCalls++
	return f.epicResult, nil
}

func (f *fakeCampaignEpicProvider) CampaignEpicChildren(_ context.Context, _ workmgmt.EpicChildrenRequest) (*workmgmt.EpicChildrenResult, error) {
	f.campaignCalls++
	if f.campaignErr != nil {
		return nil, f.campaignErr
	}
	return f.campaignResult, nil
}

func registerCampaignEpicProvider(t *testing.T, p *fakeCampaignEpicProvider) {
	t.Helper()
	if p.name == "" {
		p.name = workmgmt.Default().Provider
	}
	workmgmt.Register(p)
}

// decodeErrorBody decodes a refusal's full error body (code, message, details).
func decodeErrorBody(t *testing.T, w *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, w.Body.String())
	}
	return env.Error
}

// TestCampaignSource_NativeDependencyReadError_Refuses502Named is C13: a
// native "blocked by" read failure on ANY campaign source path — the epic
// branch through CampaignEpicChildren, the epic branch's EpicChildren
// fallback, and the no-epic items branch — is the SAME 502
// native_dependency_read_failed on BOTH create and preview, naming the issue
// and the reason. COUNTERFACTUAL VEHICLE: delete the nativeDependencyReadRefusal
// call in either branch of resolveCampaignSource and that branch's rows answer
// epic_children_query_failed / issue_set_resolution_failed with no issue_ref.
func TestCampaignSource_NativeDependencyReadError_Refuses502Named(t *testing.T) {
	nativeErr := func(issue int, reason workmgmt.NativeDependencyReadReason) error {
		return fmt.Errorf("workmgmt/github: resolve issue set: %w", &workmgmt.NativeDependencyReadError{
			Issue: issue, Reason: reason, Cause: errors.New("upstream said no"),
		})
	}
	sources := []struct {
		name     string
		register func(t *testing.T, err error)
		body     string
	}{
		{"epic_campaign_capability", func(t *testing.T, err error) {
			registerCampaignEpicProvider(t, &fakeCampaignEpicProvider{epicResult: smallDAG(), campaignErr: err})
		}, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`},
		{"epic_fallback", func(t *testing.T, err error) {
			registerEpicProvider(t, &fakeEpicProvider{queryErr: err})
		}, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`},
		{"items", func(t *testing.T, err error) {
			registerIssueSetProvider(t, &fakeIssueSetProvider{resolveErr: err})
		}, `{"repo":"kuhlman-labs/fishhawk","items":["issue:1","issue:7"]}`},
	}
	verbs := []struct {
		name string
		post func(t *testing.T, s *Server, body string) *httptest.ResponseRecorder
	}{
		{"create", postCampaign},
		{"preview", postPreview},
	}
	for _, src := range sources {
		for _, verb := range verbs {
			t.Run(src.name+"/"+verb.name, func(t *testing.T) {
				src.register(t, nativeErr(7, workmgmt.NativeReadForbidden))
				repo := newFakeCampaignRepo()
				s := New(Config{CampaignRepo: repo})
				w := verb.post(t, s, src.body)
				if w.Code != http.StatusBadGateway {
					t.Fatalf("status = %d, want 502 (body=%s)", w.Code, w.Body.String())
				}
				eb := decodeErrorBody(t, w)
				if eb.Code != "native_dependency_read_failed" {
					t.Fatalf("code = %q, want native_dependency_read_failed (body=%s)", eb.Code, w.Body.String())
				}
				if got := eb.Details["issue_ref"]; got != "issue:7" {
					t.Errorf("details.issue_ref = %v, want issue:7", got)
				}
				if got := eb.Details["reason"]; got != "forbidden" {
					t.Errorf("details.reason = %v, want forbidden", got)
				}
				if !strings.Contains(eb.Message, "issue #7") || !strings.Contains(eb.Message, "(forbidden)") {
					t.Errorf("message = %q, want it to name issue #7 and (forbidden)", eb.Message)
				}
				// The raw cause stays in the server log: neither the internal
				// cause key nor the upstream text reaches the 5xx wire.
				if _, leaked := eb.Details[internalCauseKey]; leaked {
					t.Errorf("details carry the internal cause key: %v", eb.Details)
				}
				if strings.Contains(w.Body.String(), "upstream said no") {
					t.Errorf("response leaks the raw cause: %s", w.Body.String())
				}
				// A refused create persists nothing.
				if all, _ := repo.ListCampaigns(context.Background(), campaign.ListCampaignsFilter{Limit: 10}); len(all) != 0 {
					t.Errorf("campaigns persisted = %d, want 0", len(all))
				}
			})
		}
	}

	// Issue 0 (the read could not be attempted at all): the reason still
	// rides details, but no issue_ref is fabricated.
	t.Run("unsupported_omits_issue_ref", func(t *testing.T) {
		registerIssueSetProvider(t, &fakeIssueSetProvider{resolveErr: nativeErr(0, workmgmt.NativeReadUnsupported)})
		s := New(Config{CampaignRepo: newFakeCampaignRepo()})
		w := postPreview(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:1"]}`)
		eb := decodeErrorBody(t, w)
		if w.Code != http.StatusBadGateway || eb.Code != "native_dependency_read_failed" {
			t.Fatalf("status/code = %d/%q, want 502 native_dependency_read_failed (body=%s)", w.Code, eb.Code, w.Body.String())
		}
		if _, ok := eb.Details["issue_ref"]; ok {
			t.Errorf("details.issue_ref present for Issue 0: %v", eb.Details)
		}
		if eb.Details["reason"] != "unsupported" {
			t.Errorf("details.reason = %v, want unsupported", eb.Details["reason"])
		}
		if strings.Contains(eb.Message, "issue #") {
			t.Errorf("message = %q, names an issue for Issue 0", eb.Message)
		}
	})

	// The typed timeout keeps precedence over the native arm on the no-epic
	// branch: a timeout is answered 504 even when a native error is also
	// wrapped in the chain.
	t.Run("timeout_keeps_precedence", func(t *testing.T) {
		timeout := &workmgmt.IssueSetResolutionTimeout{Resolved: 1, Total: 2}
		registerIssueSetProvider(t, &fakeIssueSetProvider{resolveErr: errors.Join(timeout, nativeErr(7, workmgmt.NativeReadFailed))})
		s := New(Config{CampaignRepo: newFakeCampaignRepo()})
		w := postPreview(t, s, `{"repo":"kuhlman-labs/fishhawk","items":["issue:1","issue:7"]}`)
		if w.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504 (body=%s)", w.Code, w.Body.String())
		}
	})
}

// TestNativeDependencyReadRefusal_Classification pins the helper's two
// defensive arms: an error with no typed native failure is NOT classified
// (the generic 502 stays), and a reason outside the known set falls back to
// read_failed rather than shipping an unknown reason with an empty remedy.
func TestNativeDependencyReadRefusal_Classification(t *testing.T) {
	if r := nativeDependencyReadRefusal(errors.New("transport down")); r != nil {
		t.Fatalf("plain error classified as native refusal: %+v", r)
	}
	r := nativeDependencyReadRefusal(&workmgmt.NativeDependencyReadError{Issue: 3, Reason: "mystery"})
	if r == nil {
		t.Fatal("typed native error not classified")
	}
	if r.Details["reason"] != "read_failed" {
		t.Errorf("unknown reason mapped to %v, want read_failed", r.Details["reason"])
	}
	if !strings.Contains(r.Message, "(read_failed): ") || strings.HasSuffix(r.Message, ": ") {
		t.Errorf("message = %q, want the read_failed remedy", r.Message)
	}
	for reason, remedy := range nativeDependencyReadRemedies {
		got := nativeDependencyReadRefusal(&workmgmt.NativeDependencyReadError{Issue: 3, Reason: reason})
		if got.Details["reason"] != string(reason) || !strings.HasSuffix(got.Message, remedy) {
			t.Errorf("reason %q: details=%v message=%q, want its own remedy", reason, got.Details, got.Message)
		}
	}
}

// TestCampaignSource_EpicBranchPrefersCampaignEpicChildren is C14: on the
// epic branch a provider implementing the campaign-only capability is asked
// through CampaignEpicChildren (which carries the native edge), not
// EpicChildren. COUNTERFACTUAL VEHICLE: call querier.EpicChildren
// unconditionally and the preview collapses to ONE wave with no edge.
func TestCampaignSource_EpicBranchPrefersCampaignEpicChildren(t *testing.T) {
	children := []workmgmt.EpicChild{{Number: 1, Title: "a"}, {Number: 2, Title: "b"}}
	fp := &fakeCampaignEpicProvider{
		epicResult: &workmgmt.EpicChildrenResult{Children: children},
		campaignResult: &workmgmt.EpicChildrenResult{
			Children: children,
			Edges:    []workmgmt.DependsEdge{{From: 2, To: 1, Source: workmgmt.DependencySourceNative}},
		},
	}
	registerCampaignEpicProvider(t, fp)
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	rep := decodePreview(t, postPreview(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`))
	if rep.WaveCount == nil || *rep.WaveCount != 2 {
		t.Fatalf("wave_count = %v, want 2 (the native edge 2->1 must order the waves)", rep.WaveCount)
	}
	want := []campaignPreviewEdge{{From: "issue:2", To: "issue:1", Source: "native"}}
	if !reflect.DeepEqual(rep.Edges, want) {
		t.Errorf("edges = %+v, want %+v", rep.Edges, want)
	}
	if fp.campaignCalls != 1 || fp.epicCalls != 0 {
		t.Errorf("CampaignEpicChildren calls = %d, EpicChildren calls = %d; want 1 and 0", fp.campaignCalls, fp.epicCalls)
	}

	// Fallback: a provider with ONLY EpicChildren still assembles.
	registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
	rep = decodePreview(t, postPreview(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`))
	if !rep.Valid || rep.WaveCount == nil || *rep.WaveCount != 2 {
		t.Errorf("EpicChildren-only fallback: valid=%v wave_count=%v, want valid with 2 waves", rep.Valid, rep.WaveCount)
	}
}

// legacyWarningResult is a three-item set where #3 relies on a legacy line
// (an in-set edge 3->1 and a satisfied edge 3->51) while #2's edge 2->1 is
// native.
func legacyWarningResult() *workmgmt.EpicChildrenResult {
	return &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 1, Title: "a"}, {Number: 2, Title: "b"}, {Number: 3, Title: "c"}},
		Edges: []workmgmt.DependsEdge{
			{From: 2, To: 1, Source: workmgmt.DependencySourceNative},
			{From: 3, To: 1, Source: workmgmt.DependencySourceLegacyText},
		},
		SatisfiedEdges: []workmgmt.SatisfiedEdge{
			{From: 2, To: 50, State: "closed", StateReason: "completed", Source: workmgmt.DependencySourceNative},
			{From: 3, To: 51, State: "closed", StateReason: "completed", Source: workmgmt.DependencySourceLegacyText},
		},
	}
}

// TestCreateCampaign_LegacyTextEdges_Warn is C15's create half: a create whose
// set relies on a legacy_text edge is still 201 (never refused) and carries ONE
// warning for the relying item; satisfied_dependencies carry each edge's
// source. COUNTERFACTUAL VEHICLE: delete the resp.Warnings assignment in
// handleCreateCampaign and the warnings assertion goes red.
func TestCreateCampaign_LegacyTextEdges_Warn(t *testing.T) {
	registerEpicProvider(t, &fakeEpicProvider{result: legacyWarningResult()})
	s := New(Config{CampaignRepo: newFakeCampaignRepo()})

	w := postCampaignWithKey(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`, "legacy-warn-1")
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — a warning never refuses (body=%s)", w.Code, w.Body.String())
	}
	var resp campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Warnings) != 1 {
		t.Fatalf("warnings = %+v, want exactly one (issue:3)", resp.Warnings)
	}
	got := resp.Warnings[0]
	if got.IssueRef != "issue:3" || got.Code != "legacy_text_dependency" ||
		!reflect.DeepEqual(got.Targets, []string{"issue:1", "issue:51"}) {
		t.Errorf("warning = %+v, want issue:3 legacy_text_dependency targets [issue:1 issue:51]", got)
	}
	if !strings.Contains(got.Message, "issue #3") || !strings.Contains(got.Message, `native "blocked by" link`) {
		t.Errorf("warning message = %q, want it to name issue #3 and the native-link remedy", got.Message)
	}
	sources := map[int]string{}
	for _, sd := range resp.SatisfiedDependencies {
		sources[sd.From] = sd.Source
	}
	if sources[2] != "native" || sources[3] != "legacy_text" {
		t.Errorf("satisfied_dependencies sources = %v, want 2:native 3:legacy_text", sources)
	}

	// An idempotent replay carries no warnings (create-response-only, the
	// satisfied_dependencies precedent).
	replay := postCampaignWithKey(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`, "legacy-warn-1")
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200", replay.Code)
	}
	if strings.Contains(replay.Body.String(), `"warnings"`) {
		t.Errorf("idempotent replay carries warnings: %s", replay.Body.String())
	}

	// A native-only set carries no warnings key at all.
	registerEpicProvider(t, &fakeEpicProvider{result: &workmgmt.EpicChildrenResult{
		Children: []workmgmt.EpicChild{{Number: 1, Title: "a"}, {Number: 2, Title: "b"}},
		Edges:    []workmgmt.DependsEdge{{From: 2, To: 1, Source: workmgmt.DependencySourceNative}},
	}})
	native := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if native.Code != http.StatusCreated {
		t.Fatalf("native-only status = %d, want 201 (body=%s)", native.Code, native.Body.String())
	}
	if strings.Contains(native.Body.String(), `"warnings"`) {
		t.Errorf("native-only create carries warnings: %s", native.Body.String())
	}
}

// TestLegacyDependencyWarnings_EveryEdgeClass pins the helper's walk over all
// three edge classes and its dedupe/sort rules directly: a legacy line whose
// edge dangles (DroppedEdges) or was elided as satisfied still warns, an
// unresolvable dropped target renders through TargetRef, targets are deduped
// and sorted, warnings are ordered by issue number, and a native edge never
// warns.
func TestLegacyDependencyWarnings_EveryEdgeClass(t *testing.T) {
	if got := legacyDependencyWarnings(nil); got != nil {
		t.Errorf("nil result = %+v, want nil", got)
	}
	res := &workmgmt.EpicChildrenResult{
		Edges: []workmgmt.DependsEdge{
			{From: 9, To: 1, Source: workmgmt.DependencySourceLegacyText},
			{From: 4, To: 1, Source: workmgmt.DependencySourceNative},
		},
		DroppedEdges: []workmgmt.DependsEdge{
			{From: 9, To: 1, Reason: workmgmt.DropNotChild, Source: workmgmt.DependencySourceLegacyText},
			{From: 5, To: 0, Reason: workmgmt.DropTargetStateUnreadable, ToRef: "other/repo#12", ToRefDigest: "0123456789abcdef", Source: workmgmt.DependencySourceLegacyText},
		},
		SatisfiedEdges: []workmgmt.SatisfiedEdge{
			{From: 9, To: 77, Source: workmgmt.DependencySourceLegacyText},
			{From: 4, To: 78, Source: workmgmt.DependencySourceNative},
		},
	}
	got := legacyDependencyWarnings(res)
	if len(got) != 2 {
		t.Fatalf("warnings = %+v, want two (issue:5, issue:9)", got)
	}
	if got[0].IssueRef != "issue:5" || got[1].IssueRef != "issue:9" {
		t.Errorf("order = %s, %s; want issue:5 then issue:9", got[0].IssueRef, got[1].IssueRef)
	}
	if len(got[0].Targets) != 1 || !strings.HasPrefix(got[0].Targets[0], "unparsable:0123456789abcdef:") {
		t.Errorf("issue:5 targets = %v, want the TargetRef rendering of the unresolvable ref", got[0].Targets)
	}
	if !reflect.DeepEqual(got[1].Targets, []string{"issue:1", "issue:77"}) {
		t.Errorf("issue:9 targets = %v, want deduped sorted [issue:1 issue:77]", got[1].Targets)
	}
	nativeOnly := &workmgmt.EpicChildrenResult{
		Edges:          []workmgmt.DependsEdge{{From: 2, To: 1, Source: workmgmt.DependencySourceNative}},
		SatisfiedEdges: []workmgmt.SatisfiedEdge{{From: 2, To: 3, Source: workmgmt.DependencySourceNative}},
		DroppedEdges:   []workmgmt.DependsEdge{{From: 2, To: 4, Source: workmgmt.DependencySourceNative}},
	}
	if w := legacyDependencyWarnings(nativeOnly); w != nil {
		t.Errorf("native-only warnings = %+v, want nil", w)
	}
}

// --- campaign hotfix visibility + workflow binding (#4234) ---

func expeditedItem(ref, workflow string, state campaign.ItemState) *campaign.Item {
	it := cItem(ref, nil, state)
	it.Expedite = &campaign.Expedite{Kind: campaign.ExpediteKindHotfix, Workflow: workflow, Reason: "sev1"}
	return it
}

func getCampaignStatusRaw(t *testing.T, s *Server, campaignID uuid.UUID) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+campaignID.String()+"/status", nil)
	req.SetPathValue("campaign_id", campaignID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

type statusWithHold struct {
	Items        []map[string]json.RawMessage `json:"items"`
	Rollup       campaignRollupPayload        `json:"rollup"`
	DispatchHold *dispatchHoldPayload         `json:"dispatch_hold"`
}

// Expedited fields ride only the expedited item: an ordinary item carries no
// expedited key at all (raw bytes), and a settled expedited item counts in
// done like any other (Q4).
func TestCampaignStatus_ExpeditedFieldsOnlyOnExpeditedItem(t *testing.T) {
	repo := newFakeCampaignRepo()
	hot := expeditedItem("issue:42", "feature_change", campaign.ItemStateSucceeded)
	hot.Position = -1
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "", []*campaign.Item{hot, cItem("issue:10", nil, campaign.ItemStatePending)})
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: repo})
	raw := getCampaignStatusRaw(t, s, c.ID)
	var st statusWithHold
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(st.Items) != 2 {
		t.Fatalf("items = %d", len(st.Items))
	}
	if string(st.Items[0]["expedited"]) != "true" || string(st.Items[0]["workflow"]) != `"feature_change"` ||
		string(st.Items[0]["expedite_kind"]) != `"hotfix"` || string(st.Items[0]["expedite_reason"]) != `"sev1"` {
		t.Errorf("expedited item = %v", st.Items[0])
	}
	for _, k := range []string{"expedited", "expedite_kind", "workflow", "expedite_reason"} {
		if _, ok := st.Items[1][k]; ok {
			t.Errorf("ordinary item carries %q: %s", k, raw)
		}
	}
	if !containsRef(st.Rollup.Done, "issue:42") {
		t.Errorf("rollup done = %v, want the settled expedited item counted", st.Rollup.Done)
	}
	if st.DispatchHold != nil || strings.Contains(string(raw), `"dispatch_hold"`) {
		t.Errorf("dispatch_hold present with no hold: %s", raw)
	}
}

// The status read reports an active hold, then lazily releases it once due
// (trigger=status_read, system actor) and drops the block.
func TestCampaignStatus_DispatchHoldBlockThenLazyRelease(t *testing.T) {
	repo := newFakeCampaignRepo()
	hot := expeditedItem("issue:42", "hotfix_change", campaign.ItemStateRunning)
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "", []*campaign.Item{hot})
	held := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	repo.holds[c.ID] = &campaign.DispatchHold{CampaignID: c.ID, HotfixItemID: hot.ID, HeldAt: held, ExpiresAt: held.Add(campaign.MaxDispatchHold)}
	aud := &campaignAuditRecorder{}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: repo, AuditRepo: aud})
	s.nowFunc = func() time.Time { return held.Add(time.Minute) }
	var st statusWithHold
	if err := json.Unmarshal(getCampaignStatusRaw(t, s, c.ID), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.DispatchHold == nil || st.DispatchHold.HotfixItemID != hot.ID || st.DispatchHold.HotfixIssueRef != "issue:42" ||
		!st.DispatchHold.ExpiresAt.Equal(held.Add(campaign.MaxDispatchHold)) {
		t.Fatalf("dispatch_hold = %+v", st.DispatchHold)
	}
	s.nowFunc = func() time.Time { return held.Add(campaign.MaxDispatchHold) }
	raw := getCampaignStatusRaw(t, s, c.ID)
	if strings.Contains(string(raw), `"dispatch_hold"`) {
		t.Fatalf("dispatch_hold still present after expiry: %s", raw)
	}
	if repo.holds[c.ID] != nil {
		t.Errorf("hold row survived the lazy release")
	}
	if n := aud.count(categoryCampaignHoldReleased); n != 1 {
		t.Fatalf("campaign_hold_released rows = %d, want 1", n)
	}
	for _, e := range aud.entries {
		if e.Category != categoryCampaignHoldReleased {
			continue
		}
		var p map[string]any
		_ = json.Unmarshal(e.Payload, &p)
		if p["trigger"] != holdReleaseTriggerStatusRead || p["reason"] != campaign.HoldReleasedTimeout {
			t.Errorf("payload = %v", p)
		}
		if e.ActorKind == nil || *e.ActorKind != audit.ActorSystem {
			t.Errorf("actor kind = %v, want system", e.ActorKind)
		}
	}
}

// C7: a status read by a caller WITHOUT campaignRefreshAccess (a foreign
// account) never triggers a release, even past expiry; it still reports the
// hold.
func TestCampaignStatus_NoHoldReleaseWithoutRefreshAccess(t *testing.T) {
	repo := newFakeCampaignRepo()
	hot := expeditedItem("issue:42", "hotfix_change", campaign.ItemStateSucceeded)
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "", []*campaign.Item{hot})
	repo.accounts[c.ID] = uuid.NewString()
	held := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	repo.holds[c.ID] = &campaign.DispatchHold{CampaignID: c.ID, HotfixItemID: hot.ID, HeldAt: held, ExpiresAt: held.Add(campaign.MaxDispatchHold)}
	aud := &campaignAuditRecorder{}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: repo, AuditRepo: aud})
	s.nowFunc = func() time.Time { return held.Add(3 * time.Hour) }
	var st statusWithHold
	if err := json.Unmarshal(getCampaignStatusRaw(t, s, c.ID), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if repo.releaseCalls != 0 || repo.holds[c.ID] == nil {
		t.Errorf("release calls = %d, hold = %+v; want no release", repo.releaseCalls, repo.holds[c.ID])
	}
	if n := aud.count(categoryCampaignHoldReleased); n != 0 {
		t.Errorf("campaign_hold_released rows = %d, want 0", n)
	}
	if st.DispatchHold == nil {
		t.Errorf("dispatch_hold missing for a foreign reader")
	}
	// A read error on that path omits the block and the read still succeeds.
	repo.holdErr = errInjected
	if raw := getCampaignStatusRaw(t, s, c.ID); strings.Contains(string(raw), `"dispatch_hold"`) {
		t.Errorf("dispatch_hold present on a read error: %s", raw)
	}
}

// A failed lazy release never fails the read: the still-active hold is
// reported.
func TestCampaignStatus_HoldReleaseFailureStillServesRead(t *testing.T) {
	repo := newFakeCampaignRepo()
	hot := expeditedItem("issue:42", "hotfix_change", campaign.ItemStateSucceeded)
	c := repo.seedCampaignWithItems("kuhlman-labs/fishhawk", "", []*campaign.Item{hot})
	held := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	repo.holds[c.ID] = &campaign.DispatchHold{CampaignID: c.ID, HotfixItemID: hot.ID, HeldAt: held, ExpiresAt: held.Add(campaign.MaxDispatchHold)}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: repo, AuditRepo: failingAuditRepo{}})
	s.nowFunc = func() time.Time { return held.Add(time.Minute) }
	var st statusWithHold
	if err := json.Unmarshal(getCampaignStatusRaw(t, s, c.ID), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.DispatchHold == nil || repo.holds[c.ID] == nil {
		t.Errorf("hold = %+v / %+v, want it reported and kept", st.DispatchHold, repo.holds[c.ID])
	}
}

// C14: an expedited item started under a different workflow is refused
// before any mutation, and no run is minted; the recorded workflow mints.
func TestStartCampaignItemRun_ExpeditedWorkflowMismatch(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "", []*campaign.Item{expeditedItem("issue:42", "hotfix_change", campaign.ItemStatePending)})
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:42","workflow_id":"feature_change"}`)
	if w.Code != http.StatusConflict || decodeCampaignError(t, w) != "campaign_item_workflow_mismatch" {
		t.Fatalf("status = %d %s, want 409 campaign_item_workflow_mismatch", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"recorded_workflow":"hotfix_change"`) || !strings.Contains(w.Body.String(), `"got":"feature_change"`) {
		t.Errorf("details = %s", w.Body.String())
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0", n)
	}
	if crepo.setRunCalls != 0 {
		t.Errorf("SetCampaignItemRun calls = %d, want 0", crepo.setRunCalls)
	}
	// #5266: refused before the claim-before-mint core, so no claim or link.
	if crepo.claimCalls != 0 || crepo.linkCalls != 0 {
		t.Errorf("claimCalls/linkCalls = %d/%d, want 0/0", crepo.claimCalls, crepo.linkCalls)
	}
}

func TestStartCampaignItemRun_ExpeditedRecordedWorkflowMints(t *testing.T) {
	crepo := newFakeCampaignRepo()
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "", []*campaign.Item{expeditedItem("issue:42", "feature_change", campaign.ItemStatePending)})
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:42","workflow_id":"feature_change"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d %s, want 201", w.Code, w.Body.String())
	}
	if n := len(rrepo.runs); n != 1 {
		t.Errorf("runs minted = %d, want 1", n)
	}
}

// --- #5266: create-open, detached board sweep, run-bound refusals, auto_dispatch ---

// epicBoardProvider is ONE registered workmgmt provider that serves both the
// create's EpicChildren query and the board Transitioner, because both
// register under the default conventions' provider id. When block is
// non-nil every Transition waits on it (or its context), so a test can prove
// a caller does not wait on the board sweep.
type epicBoardProvider struct {
	fakeEpicProvider
	mu    sync.Mutex
	moves []workmgmt.TransitionRequest
	block chan struct{}
}

func (p *epicBoardProvider) Transition(ctx context.Context, req workmgmt.TransitionRequest) (*workmgmt.TransitionResult, error) {
	if req.Trigger != lifecycleCampaignStarted {
		// Only the campaign_started sweep is under test; the run_started
		// move a mint makes is answered at once and not recorded.
		return &workmgmt.TransitionResult{Moved: true, From: "Up Next", To: "In Progress"}, nil
	}
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.mu.Lock()
	p.moves = append(p.moves, req)
	p.mu.Unlock()
	return &workmgmt.TransitionResult{Moved: true, From: "Backlog", To: "Up Next"}, nil
}

func (p *epicBoardProvider) moveCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.moves)
}

func registerEpicBoardProvider(t *testing.T, result *workmgmt.EpicChildrenResult) *epicBoardProvider {
	t.Helper()
	prev := conventionsLoader
	conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) { return workmgmt.Default(), nil }
	t.Cleanup(func() { conventionsLoader = prev })
	p := &epicBoardProvider{fakeEpicProvider: fakeEpicProvider{name: workmgmt.Default().Provider, result: result}}
	workmgmt.Register(p)
	return p
}

// countingGitHubClient is a GitHub client whose server counts EVERY request
// and answers the installation route; anything else 404s.
func countingGitHubClient(t *testing.T) (*githubclient.Client, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasSuffix(r.URL.Path, "/installation") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":4242}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  &fakeTokenProvider{tok: "ghs_t"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "ghs_jwt", nil },
	}, &hits
}

func postCampaignAs(t *testing.T, s *Server, body string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.handleCreateCampaign(w, withIdentity(req, id))
	// Join the detached campaign_started board sweep (#5266) so no sweep
	// goroutine outlives the call and races a later test's seam swap.
	s.waitCampaignBoardSweeps()
	return w
}

func postStartItemRunAs(t *testing.T, s *Server, campaignID uuid.UUID, body string, id Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+campaignID.String()+"/runs", strings.NewReader(body))
	req.SetPathValue("campaign_id", campaignID.String())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.handleStartCampaignItemRun(w, withIdentity(req, id))
	// Join the detached campaign_started board sweep (#5266) so no sweep
	// goroutine outlives the call and races a later test's seam swap.
	s.waitCampaignBoardSweeps()
	return w
}

// runBoundCampaignWriter is an mcp:run:<uuid> identity that HOLDS
// write:campaigns, so the scope gate admits it and only the run-bound
// refusal stands between it and the handler body.
func runBoundCampaignWriter() Identity {
	return Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "tok-run", Scopes: []string{"write:campaigns"}, AccountID: testOperatorAccountID}
}

// operatorCampaignWriter is the same scoped token identity, but operator-owned.
func operatorCampaignWriter() Identity {
	return Identity{Subject: "github:operator", TokenID: "tok-op", Scopes: []string{"write:campaigns"}, AccountID: testOperatorAccountID}
}

// e2eDriverStarter is the campaign driver's RunStarter over the server, the
// serve.go campaignRunStarter shape: the driver always stamps auto_dispatch.
type e2eDriverStarter struct{ s *Server }

func (a e2eDriverStarter) StartCampaignRun(ctx context.Context, item *campaign.Item, c *campaign.Campaign) (*run.Run, error) {
	return a.s.StartRunForCampaignIssue(ctx, StartRunForCampaignIssueParams{
		Repo: c.Repo, IssueRef: item.IssueRef, WorkflowID: "feature_change",
		RunnerKind: run.RunnerKindLocal, WorkingDir: c.WorkingDir, AutoDispatch: true,
	})
}

// TestCreateCampaign_DriverRuns_OpensRunning_PickedUpByNextTick_E2E crosses
// HTTP create -> Assemble/Persist -> real Postgres -> GET /status ->
// campaigndriver.Ticker.Tick -> RunStarter -> link -> GET /status (#5266):
// on a driver-run deployment the campaign opens running at create, and ONE
// driver tick starts its first eligible item with no hand-started item.
func TestCreateCampaign_DriverRuns_OpensRunning_PickedUpByNextTick_E2E(t *testing.T) {
	pool := pgtest.NewPool(t)
	crepo := campaign.NewPostgresRepository(pool)
	rrepo := run.NewPostgresRepository(pool)
	registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
	ghFake := newFakeGitHubForRuns(gatedSpecYAML)
	ghSrv := ghFake.server(t)
	gh := &githubclient.Client{
		BaseURL: ghSrv.URL,
		Tokens:  &ghTokensStub{tok: "ghs_test"},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "gha_app_jwt", nil },
	}
	aud := &campaignAuditRecorder{}
	s := New(Config{Addr: "127.0.0.1:0", CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: gh,
		CampaignAutoStartRunnerKind: run.RunnerKindLocal})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99","working_dir":"`+seededCampaignWorkingDir+`"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.State != string(campaign.StateRunning) {
		t.Fatalf("created state = %q, want running (opened at create on a driver-run deployment)", created.State)
	}
	before := getCampaignStatusBody(t, s, created.ID)
	if before.Campaign.State != string(campaign.StateRunning) {
		t.Errorf("status before tick = %q, want running", before.Campaign.State)
	}
	for _, it := range before.Items {
		if it.RunID != nil {
			t.Fatalf("item %s linked before any tick: %v", it.IssueRef, *it.RunID)
		}
	}

	tk := &campaigndriver.Ticker{Campaigns: crepo, Runs: rrepo, Starter: e2eDriverStarter{s: s}, Audit: aud}
	tk.Tick(context.Background())

	after := getCampaignStatusBody(t, s, created.ID)
	var first *campaignItemResponse
	for i := range after.Items {
		if after.Items[i].IssueRef == "issue:100" {
			first = &after.Items[i]
		}
	}
	if first == nil || first.RunID == nil || first.State != string(campaign.ItemStateRunning) {
		t.Fatalf("issue:100 after one tick = %+v, want running with a linked run", first)
	}
	got, err := rrepo.GetRun(context.Background(), *first.RunID)
	if err != nil {
		t.Fatalf("get started run: %v", err)
	}
	if !got.AutoDispatch {
		t.Errorf("driver-started run auto_dispatch = false, want true (the driver stamps it)")
	}
}

// TestCreateCampaign_DriverOff_StaysPending: with no campaign driver the
// create keeps today's pending campaign and emits no campaign_advanced.
func TestCreateCampaign_DriverOff_StaysPending(t *testing.T) {
	crepo := newFakeCampaignRepo()
	registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, AuditRepo: aud, GitHub: recordingInstallGitHubClient(t, 7788, &installRecorder{})})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.State != string(campaign.StatePending) {
		t.Errorf("created state = %q, want pending (driver off)", created.State)
	}
	if got := crepo.campaigns[created.ID].State; got != campaign.StatePending {
		t.Errorf("persisted state = %q, want pending", got)
	}
	if crepo.transCmpCalls != 0 || aud.count(categoryCampaignAdvanced) != 0 {
		t.Errorf("transCmpCalls/campaign_advanced = %d/%d, want 0/0", crepo.transCmpCalls, aud.count(categoryCampaignAdvanced))
	}
}

// TestCreateCampaign_DriverRuns_OpenTransitionFails_StaysPendingTruthfully:
// a create-open transition failure never unwinds the create and the 201 body
// reports the pending state the row actually holds.
func TestCreateCampaign_DriverRuns_OpenTransitionFails_StaysPendingTruthfully(t *testing.T) {
	crepo := newFakeCampaignRepo()
	crepo.transCmpErr = errInjected
	registerEpicProvider(t, &fakeEpicProvider{result: smallDAG()})
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, AuditRepo: aud, GitHub: recordingInstallGitHubClient(t, 7788, &installRecorder{}),
		CampaignAutoStartRunnerKind: run.RunnerKindLocal})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.State != string(campaign.StatePending) {
		t.Errorf("created state = %q, want pending (the open transition failed)", created.State)
	}
	if crepo.transCmpCalls != 1 {
		t.Errorf("transCmpCalls = %d, want 1 (the open was attempted)", crepo.transCmpCalls)
	}
	if n := aud.count(categoryCampaignAdvanced); n != 0 {
		t.Errorf("campaign_advanced = %d, want 0 on a failed open", n)
	}
	if len(crepo.campaigns) != 1 {
		t.Errorf("campaigns = %d, want 1 (create not unwound)", len(crepo.campaigns))
	}
}

// TestCreateCampaign_DriverRuns_SweepsQueuedItemsToUpNext: create-open sweeps
// every still-queued item onto Up Next (campaign_started), detached.
func TestCreateCampaign_DriverRuns_SweepsQueuedItemsToUpNext(t *testing.T) {
	crepo := newFakeCampaignRepo()
	p := registerEpicBoardProvider(t, smallDAG())
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, AuditRepo: aud, GitHub: recordingInstallGitHubClient(t, 7788, &installRecorder{}),
		CampaignAutoStartRunnerKind: run.RunnerKindLocal})

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	s.waitCampaignBoardSweeps()
	if n := p.moveCount(); n != 2 {
		t.Fatalf("board moves = %d, want 2 (both queued items)", n)
	}
	for _, mv := range p.moves {
		if mv.Trigger != lifecycleCampaignStarted || mv.CanonicalState != "up_next" {
			t.Errorf("move = %s/%s, want campaign_started/up_next", mv.Trigger, mv.CanonicalState)
		}
	}
	if n := aud.count(categoryCampaignAdvanced); n != 1 {
		t.Errorf("campaign_advanced = %d, want 1 (pending -> running at create)", n)
	}
}

// TestCreateCampaign_DriverRuns_ItemListError_StillOpensRunning covers
// openCampaignForDriver's item-list failure arm (#5266): the open has already
// committed, so the 201 reports the running campaign and only the board sweep
// is skipped. The repo returns a SNAPSHOT from CreateCampaign, as Postgres
// does, so the 201 body reads the opened row and not an alias of the created
// one that the fake's transition would mutate in place.
func TestCreateCampaign_DriverRuns_ItemListError_StillOpensRunning(t *testing.T) {
	crepo := newFakeCampaignRepo()
	p := registerEpicBoardProvider(t, smallDAG())
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: snapshotCreateCampaignRepo{crepo}, AuditRepo: aud, GitHub: recordingInstallGitHubClient(t, 7788, &installRecorder{}),
		CampaignAutoStartRunnerKind: run.RunnerKindLocal})
	// The create's only item list is the create-open sweep's.
	crepo.itemsErrOnCall = 1

	w := postCampaign(t, s, `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	s.waitCampaignBoardSweeps()
	if crepo.itemsCalls != 1 {
		t.Fatalf("itemsCalls = %d, want 1 (the injected error must hit the create-open sweep list)", crepo.itemsCalls)
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.State != string(campaign.StateRunning) {
		t.Errorf("created state = %q, want running (the open committed before the list failed)", created.State)
	}
	if got := crepo.campaigns[created.ID].State; got != campaign.StateRunning {
		t.Errorf("persisted state = %q, want running", got)
	}
	if n := p.moveCount(); n != 0 {
		t.Errorf("board moves = %d, want 0 (the sweep is skipped on a list error)", n)
	}
	if n := aud.count(categoryCampaignAdvanced); n != 1 {
		t.Errorf("campaign_advanced = %d, want 1 (pending -> running at create)", n)
	}
}

// snapshotCreateCampaignRepo returns a copy from CreateCampaign, breaking the
// fake's aliasing between the created campaign and its stored row.
type snapshotCreateCampaignRepo struct{ *fakeCampaignRepo }

func (r snapshotCreateCampaignRepo) CreateCampaign(ctx context.Context, p campaign.CreateCampaignParams) (*campaign.Campaign, error) {
	c, err := r.fakeCampaignRepo.CreateCampaign(ctx, p)
	if err != nil {
		return nil, err
	}
	cp := *c
	return &cp, nil
}

// TestStartCampaignItemRun_FirstStart_DoesNotWaitOnBoardSweep: the first
// item start's pending -> running derive spawns the campaign_started sweep
// DETACHED, so the handler returns while the board provider is still blocked.
func TestStartCampaignItemRun_FirstStart_DoesNotWaitOnBoardSweep(t *testing.T) {
	p := registerEpicBoardProvider(t, nil)
	p.block = make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(p.block) }) }
	t.Cleanup(release)

	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
		cItem("issue:101", nil, campaign.ItemStatePending),
		cItem("issue:102", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postStartItemRunUnjoined(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	}()
	var w *httptest.ResponseRecorder
	select {
	case w = <-done:
	case <-time.After(10 * time.Second):
		release()
		<-done
		t.Fatal("item start did not return within 10s while the board sweep was blocked (the sweep ran synchronously)")
	}
	if w.Code != http.StatusCreated {
		t.Fatalf("start = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if n := p.moveCount(); n != 0 {
		t.Errorf("board moves before release = %d, want 0 (sweep still blocked)", n)
	}
	release()
	s.waitCampaignBoardSweeps()
	if n := p.moveCount(); n != 2 {
		t.Errorf("board moves after release = %d, want 2 (the two still-queued items)", n)
	}
}

// TestStartCampaignItemRun_AutoDispatchTrue_StampsRun_StatusShowsHostDispatch:
// an explicit auto_dispatch:true reaches the persisted run and the status
// read classifies the item as awaiting the host dispatcher.
func TestStartCampaignItemRun_AutoDispatchTrue_StampsRun_StatusShowsHostDispatch(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	// A real Postgres run repo: the status read's awaiting block lists the
	// run's stages, which the in-memory fake run repo does not implement.
	rrepo := run.NewPostgresRepository(pgtest.NewPool(t))
	s.cfg.RunRepo = rrepo
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local","auto_dispatch":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Run.AutoDispatch {
		t.Errorf("201 run.auto_dispatch = false, want true")
	}
	if persisted, err := rrepo.GetRun(context.Background(), body.Run.ID); err != nil || !persisted.AutoDispatch {
		t.Fatalf("persisted run = %+v (err %v), want auto_dispatch true", persisted, err)
	}
	if kind, reason := campaignStatusAwaiting(t, s, c.ID); kind != awaitingKindHostDispatcher || reason != awaitingReasonHostDispatch {
		t.Errorf("status awaiting = %s/%s, want %s/%s", kind, reason, awaitingKindHostDispatcher, awaitingReasonHostDispatch)
	}
}

// campaignStatusAwaiting GETs /status (raw JSON) and returns the single
// item's awaiting kind and reason.
func campaignStatusAwaiting(t *testing.T, s *Server, campaignID uuid.UUID) (string, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+campaignID.String()+"/status", nil)
	req.SetPathValue("campaign_id", campaignID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	var st struct {
		Items []struct {
			Awaiting *struct {
				Kind   string `json:"kind"`
				Reason string `json:"reason"`
			} `json:"awaiting"`
		} `json:"items"`
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(st.Items) != 1 || st.Items[0].Awaiting == nil {
		t.Fatalf("status = %s, want one item with an awaiting block", w.Body.String())
	}
	return st.Items[0].Awaiting.Kind, st.Items[0].Awaiting.Reason
}

// TestStartCampaignItemRun_AutoDispatchOmitted_LeavesRunUnmarked_EvenOnDriverDeployment:
// nothing infers the mark from the driver posture (ADR-104 Q3).
func TestStartCampaignItemRun_AutoDispatchOmitted_LeavesRunUnmarked_EvenOnDriverDeployment(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, _ := newCampaignStartServer(t, crepo)
	// A real Postgres run repo: the status read's awaiting block lists the
	// run's stages, which the in-memory fake run repo does not implement.
	rrepo := run.NewPostgresRepository(pgtest.NewPool(t))
	s.cfg.RunRepo = rrepo
	s.cfg.CampaignAutoStartRunnerKind = run.RunnerKindLocal
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("start = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if persisted, err := rrepo.GetRun(context.Background(), body.Run.ID); err != nil || persisted.AutoDispatch {
		t.Fatalf("persisted run = %+v (err %v), want auto_dispatch false", persisted, err)
	}
	if kind, reason := campaignStatusAwaiting(t, s, c.ID); kind != awaitingKindHuman || reason != awaitingReasonOperatorDispatch {
		t.Errorf("status awaiting = %s/%s, want %s/%s", kind, reason, awaitingKindHuman, awaitingReasonOperatorDispatch)
	}
}

// assertItemStartRefusedRunToken asserts a 403 run_token_forbidden that
// reached no claim, minted no run and left the item unlinked.
func assertItemStartRefusedRunToken(t *testing.T, w *httptest.ResponseRecorder, crepo *fakeCampaignRepo, rrepo *fakeRepo, c *campaign.Campaign) {
	t.Helper()
	if w.Code != http.StatusForbidden || decodeCampaignError(t, w) != "run_token_forbidden" {
		t.Fatalf("start = %d %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if crepo.claimCalls != 0 {
		t.Errorf("claimCalls = %d, want 0 (refused before any claim)", crepo.claimCalls)
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0", n)
	}
	if it := crepo.itemsByCmp[c.ID][0]; it.RunID != nil || it.State != campaign.ItemStatePending {
		t.Errorf("item = {run_id:%v state:%s}, want unlinked + pending", it.RunID, it.State)
	}
}

func seedOneEligibleItem(crepo *fakeCampaignRepo) *campaign.Campaign {
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StateRunning
	return c
}

// TestStartCampaignItemRun_RunBoundTokenAutoDispatch_Refused403 (T5/X2): a
// run-bound token holding write:campaigns may not stamp the mark.
func TestStartCampaignItemRun_RunBoundTokenAutoDispatch_Refused403(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := seedOneEligibleItem(crepo)
	w := postStartItemRunAs(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local","auto_dispatch":true}`, runBoundCampaignWriter())
	assertItemStartRefusedRunToken(t, w, crepo, rrepo, c)
}

// TestStartCampaignItemRun_RunBoundTokenUnflagged_Refused403 (X2): the route
// is an operator verb, so an UNFLAGGED run-bound start is refused too.
func TestStartCampaignItemRun_RunBoundTokenUnflagged_Refused403(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := seedOneEligibleItem(crepo)
	w := postStartItemRunAs(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`, runBoundCampaignWriter())
	assertItemStartRefusedRunToken(t, w, crepo, rrepo, c)
}

// TestStartCampaignItemRun_OperatorToken_SameFixture_Starts is the X2 twin:
// the same scoped token identity, operator-owned, starts the same fixture
// (flagged and unflagged), so the run-bound refusal is the only thing in the
// refused path.
func TestStartCampaignItemRun_OperatorToken_SameFixture_Starts(t *testing.T) {
	for _, body := range []string{
		`{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`,
		`{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local","auto_dispatch":true}`,
	} {
		crepo := newFakeCampaignRepo()
		s, rrepo, _ := newCampaignStartServer(t, crepo)
		c := seedOneEligibleItem(crepo)
		w := postStartItemRunAs(t, s, c.ID, body, operatorCampaignWriter())
		if w.Code != http.StatusCreated {
			t.Fatalf("%s = %d %s, want 201", body, w.Code, w.Body.String())
		}
		if n := len(rrepo.runs); n != 1 {
			t.Errorf("%s: runs minted = %d, want 1", body, n)
		}
	}
}

// TestStartCampaignItemRun_LiveClaimHeld_409StartInProgress_MintsNothing pins
// that the handler routes through the claim-before-mint core: a live driver
// claim refuses the operator start with start_in_progress and no run.
func TestStartCampaignItemRun_LiveClaimHeld_409StartInProgress_MintsNothing(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	c := seedOneEligibleItem(crepo)
	it := crepo.itemsByCmp[c.ID][0]
	now := time.Now().UTC()
	crepo.claims = map[uuid.UUID]*campaign.StartClaim{it.ID: {
		ItemID: it.ID, ClaimID: uuid.New(), Starter: campaign.StarterCampaignDriver,
		ClaimedAt: now, ExpiresAt: now.Add(campaign.ItemStartClaimTTL),
	}}

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("start = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "item_not_eligible" || details["start_in_progress"] != true || details["claim_starter"] != campaign.StarterCampaignDriver {
		t.Errorf("code/details = %s/%v, want item_not_eligible with start_in_progress and claim_starter campaign_driver", code, details)
	}
	if n := len(rrepo.runs); n != 0 {
		t.Errorf("runs minted = %d, want 0", n)
	}
	if it.RunID != nil {
		t.Errorf("item linked to %v, want unlinked", *it.RunID)
	}
}

// TestStartCampaignItemRun_AlreadyLinked_409CarriesRunID (X3): the HTTP
// eligibility gate's refusal of an item already linked (running) names the
// linked run in details.run_id so the caller drives it.
func TestStartCampaignItemRun_AlreadyLinked_409CarriesRunID(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, rrepo, _ := newCampaignStartServer(t, crepo)
	linked := uuid.New()
	running := cItem("issue:100", nil, campaign.ItemStateRunning)
	running.RunID = &linked
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{running})
	c.State = campaign.StateRunning

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("start = %d, want 409 (body=%s)", w.Code, w.Body.String())
	}
	code, details := decodeCampaignErrorDetails(t, w)
	if code != "item_not_eligible" || details["run_id"] != linked.String() {
		t.Errorf("code/details = %s/%v, want item_not_eligible with run_id %s", code, details, linked)
	}
	if crepo.claimCalls != 0 || len(rrepo.runs) != 0 {
		t.Errorf("claimCalls/runs = %d/%d, want 0/0", crepo.claimCalls, len(rrepo.runs))
	}
}

// TestStartCampaignItemRun_ClientDisconnectAfterStart_TailLands (X1): the
// request context is cancelled right after the running transition commits;
// the post-start tail runs on the core's detached start context, so the
// campaign_issue_started marker and the pending -> running derive still land.
// The fake repo and the audit recorder both refuse a done context.
func TestStartCampaignItemRun_ClientDisconnectAfterStart_TailLands(t *testing.T) {
	crepo := newFakeCampaignRepo()
	crepo.ctxChecked = true
	s, _, _ := newCampaignStartServer(t, crepo)
	aud := &ctxAuditRecorder{campaignAuditRecorder: &campaignAuditRecorder{}}
	s.cfg.AuditRepo = aud
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	c.State = campaign.StatePending

	reqCtx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	crepo.afterTransItem = disconnect

	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+c.ID.String()+"/runs",
		strings.NewReader(`{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)).WithContext(reqCtx)
	req.SetPathValue("campaign_id", c.ID.String())
	w := httptest.NewRecorder()
	s.handleStartCampaignItemRun(w, withAuth(req))
	s.waitCampaignBoardSweeps()
	if w.Code != http.StatusCreated {
		t.Fatalf("start = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	if reqCtx.Err() == nil {
		t.Fatal("request context was never cancelled; the fixture did not simulate a disconnect")
	}
	if n := aud.count(categoryCampaignIssueStarted); n != 1 {
		t.Errorf("campaign_issue_started = %d, want 1 (emitted on the detached start context)", n)
	}
	if got := crepo.campaigns[c.ID].State; got != campaign.StateRunning {
		t.Errorf("campaign state = %q, want running (derive ran on the detached start context)", got)
	}
	if n := aud.count(categoryCampaignAdvanced); n != 1 {
		t.Errorf("campaign_advanced = %d, want 1", n)
	}
}

const runBoundCreateBody = `{"repo":"kuhlman-labs/fishhawk","epic_ref":"issue:99"}`

// TestCreateCampaign_RunBoundToken_Refused403_CreatesNothing (U2): a
// run-bound token holding write:campaigns, on a driver-run deployment, is
// refused before anything is read, created or opened.
func TestCreateCampaign_RunBoundToken_Refused403_CreatesNothing(t *testing.T) {
	crepo := newFakeCampaignRepo()
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	gh, hits := countingGitHubClient(t)
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, AuditRepo: aud, GitHub: gh, CampaignAutoStartRunnerKind: run.RunnerKindLocal})

	w := postCampaignAs(t, s, runBoundCreateBody, runBoundCampaignWriter())
	if w.Code != http.StatusForbidden || decodeCampaignError(t, w) != "run_token_forbidden" {
		t.Fatalf("create = %d %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if n := len(crepo.campaigns); n != 0 {
		t.Errorf("campaigns = %d, want 0", n)
	}
	if n := aud.count(categoryCampaignAdvanced); n != 0 {
		t.Errorf("campaign_advanced = %d, want 0", n)
	}
	if n := hits.Load(); n != 0 || fp.called {
		t.Errorf("github hits = %d, provider called = %v, want 0/false (nothing read)", n, fp.called)
	}
}

// TestCreateCampaign_OperatorToken_SameFixture_Creates is the U2 twin: the
// same body and scopes under an operator identity create the campaign and
// open it running, so the fixture is valid and the run-bound refusal is the
// only thing in the refused path.
func TestCreateCampaign_OperatorToken_SameFixture_Creates(t *testing.T) {
	crepo := newFakeCampaignRepo()
	fp := &fakeEpicProvider{result: smallDAG()}
	registerEpicProvider(t, fp)
	gh, hits := countingGitHubClient(t)
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, AuditRepo: aud, GitHub: gh, CampaignAutoStartRunnerKind: run.RunnerKindLocal})

	w := postCampaignAs(t, s, runBoundCreateBody, operatorCampaignWriter())
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s, want 201", w.Code, w.Body.String())
	}
	var created campaignResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.State != string(campaign.StateRunning) {
		t.Errorf("state = %q, want running (opened at create)", created.State)
	}
	if len(crepo.campaigns) != 1 || aud.count(categoryCampaignAdvanced) != 1 {
		t.Errorf("campaigns/campaign_advanced = %d/%d, want 1/1", len(crepo.campaigns), aud.count(categoryCampaignAdvanced))
	}
	if hits.Load() == 0 || !fp.called {
		t.Errorf("github hits = %d, provider called = %v, want >0/true (the fixture reaches the forge)", hits.Load(), fp.called)
	}
}

// ---------------------------------------------------------------------------
// replanning: a plan-rejected run settles its item replanning (#5379)
// ---------------------------------------------------------------------------

// stagedFakeRepo adds a working ListStagesForRun to fakeRepo (whose own
// implementation errors), so the on-read settle can classify a failed run.
type stagedFakeRepo struct {
	*fakeRepo
	stages  map[uuid.UUID][]*run.Stage
	listErr error
}

func (r *stagedFakeRepo) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*run.Stage, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.stages[id], nil
}

// seedFailedPlanRun seeds a terminal-failed run whose plan stage failed
// category D with reason.
func seedFailedPlanRun(t *testing.T, rrepo *stagedFakeRepo, reason string) uuid.UUID {
	t.Helper()
	id := seedTerminalRun(t, rrepo.fakeRepo, run.StateFailed)
	catD := run.FailureD
	rrepo.stages[id] = []*run.Stage{{
		ID: uuid.New(), RunID: id, Type: run.StageTypePlan, State: run.StageStateFailed,
		FailureCategory: &catD, FailureReason: &reason,
	}}
	return id
}

func campaignAuditPayloads(t *testing.T, aud *campaignAuditRecorder, category string) []map[string]any {
	t.Helper()
	aud.mu.Lock()
	defer aud.mu.Unlock()
	var out []map[string]any
	for _, e := range aud.entries {
		if e.Category != category {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode %s payload: %v", category, err)
		}
		out = append(out, p)
	}
	return out
}

// TestCampaignStatus_PlanRejectedRun_ReadsReplanning pins the on-read settle
// (#5379): a single-item campaign whose only run failed because its plan was
// rejected reads the item `replanning` (run_id kept), rollup.replanning=[ref]
// with failed/cancelled empty, the campaign running (not failed), and
// next_action start_run on the ref. Deleting the failedRunSettleTarget call in
// pass 1 settles the item failed and the campaign derives terminal failed.
func TestCampaignStatus_PlanRejectedRun_ReadsReplanning(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := &stagedFakeRepo{fakeRepo: newFakeRepo(), stages: map[uuid.UUID][]*run.Stage{}}
	aud := &campaignAuditRecorder{}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud})
	runID := seedFailedPlanRun(t, rrepo, run.FailureReasonGateRejected)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateRunning, runID),
	})
	c.State = campaign.StateRunning

	st := getCampaignStatusBody(t, s, c.ID)

	if len(st.Items) != 1 || st.Items[0].State != string(campaign.ItemStateReplanning) {
		t.Fatalf("items = %+v, want one replanning item", st.Items)
	}
	if st.Items[0].RunID == nil || *st.Items[0].RunID != runID {
		t.Errorf("run_id = %v, want the rejected run %s kept", st.Items[0].RunID, runID)
	}
	if !reflect.DeepEqual(st.Rollup.Replanning, []string{"issue:100"}) {
		t.Errorf("rollup.replanning = %v, want [issue:100]", st.Rollup.Replanning)
	}
	if len(st.Rollup.Failed) != 0 || len(st.Rollup.Cancelled) != 0 {
		t.Errorf("rollup failed/cancelled = %v/%v, want both empty (replanning is never folded)", st.Rollup.Failed, st.Rollup.Cancelled)
	}
	if st.Campaign.State != string(campaign.StateRunning) {
		t.Errorf("campaign state = %q, want running (a rejected plan is not a failure)", st.Campaign.State)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:100" || st.NextAction.Detail != replanningDetail {
		t.Errorf("next_action = %+v, want start_run issue:100 with the replanning detail", st.NextAction)
	}
	settled := campaignAuditPayloads(t, aud, categoryCampaignIssueSettled)
	if len(settled) != 1 || settled[0]["outcome"] != string(campaign.ItemStateReplanning) {
		t.Errorf("campaign_issue_settled = %v, want one with outcome replanning", settled)
	}
}

// TestCampaignStatus_FailedRunSettle_FallsBackToFailed pins the non-replanning
// arms of the on-read classifier: a plan failed by an SLA timeout and a
// stage-read error both settle the item failed, exactly as before #5379.
func TestCampaignStatus_FailedRunSettle_FallsBackToFailed(t *testing.T) {
	cases := []struct {
		name    string
		reason  string
		listErr error
	}{
		{"sla timeout plan", "sla_timeout: 4h0m0s elapsed (deadline 4h)", nil},
		{"stage read error", run.FailureReasonGateRejected, errors.New("db down")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			rrepo := &stagedFakeRepo{fakeRepo: newFakeRepo(), stages: map[uuid.UUID][]*run.Stage{}}
			s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: &campaignAuditRecorder{}})
			runID := seedFailedPlanRun(t, rrepo, tc.reason)
			rrepo.listErr = tc.listErr
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
				cItemWithRun("issue:100", nil, campaign.ItemStateRunning, runID),
			})
			c.State = campaign.StateRunning

			st := getCampaignStatusBody(t, s, c.ID)
			if len(st.Items) != 1 || st.Items[0].State != string(campaign.ItemStateFailed) {
				t.Fatalf("items = %+v, want one failed item", st.Items)
			}
			if len(st.Rollup.Replanning) != 0 {
				t.Errorf("rollup.replanning = %v, want empty", st.Rollup.Replanning)
			}
		})
	}
}

// TestCampaignStatus_RollupReplanning_SerializesEmptyArray pins the wire shape
// (R3): a campaign with no replanning item serializes `"replanning":[]`, never
// null or absent.
func TestCampaignStatus_RollupReplanning_SerializesEmptyArray(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s := New(Config{CampaignRepo: crepo, AuditRepo: &campaignAuditRecorder{}})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItem("issue:100", nil, campaign.ItemStatePending),
	})
	req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String()+"/status", nil)
	req.SetPathValue("campaign_id", c.ID.String())
	w := httptest.NewRecorder()
	s.handleGetCampaignStatus(w, withAuth(req))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", w.Code, w.Body.String())
	}
	var raw struct {
		Rollup map[string]json.RawMessage `json:"rollup"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, ok := raw.Rollup["replanning"]; !ok || string(got) != "[]" {
		t.Errorf("rollup.replanning = %s (present=%v), want []", got, ok)
	}
}

// TestCampaignStatus_ReplanningIssueClosed settles a replanning item off its
// issue closure (#5379, R4b): completed -> succeeded and not_planned ->
// cancelled, each through SettleCampaignItemForClosedIssue with
// resolved_by=issue_closed, the rejected run_id retained, and the
// campaign_issue_settled entry ALREADY appended when the state change runs
// (audit-first). Deleting the replanning class leaves the item replanning.
func TestCampaignStatus_ReplanningIssueClosed(t *testing.T) {
	cases := []struct {
		reason string
		want   campaign.ItemState
	}{
		{"completed", campaign.ItemStateSucceeded},
		{"not_planned", campaign.ItemStateCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			crepo := newFakeCampaignRepo()
			rrepo := newFakeRepo()
			aud := &campaignAuditRecorder{}
			ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
				100: {state: "closed", stateReason: tc.reason},
			}}
			s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
			runID := seedTerminalRun(t, rrepo, run.StateFailed)
			item := cItemWithRun("issue:100", nil, campaign.ItemStateReplanning, runID)
			c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
			c.State = campaign.StateRunning
			auditedBeforeSettle := -1
			crepo.onSettleClosedIssue = func() { auditedBeforeSettle = aud.count(categoryCampaignIssueSettled) }

			st := getCampaignStatusBody(t, s, c.ID)

			// Re-read the committed item, not only the response.
			if item.State != tc.want || item.ResolvedBy != campaign.ResolvedByIssueClosed {
				t.Fatalf("item = %s resolved_by=%q, want %s resolved_by=%q", item.State, item.ResolvedBy, tc.want, campaign.ResolvedByIssueClosed)
			}
			if item.RunID == nil || *item.RunID != runID {
				t.Errorf("item run_id = %v, want the rejected run %s retained", item.RunID, runID)
			}
			if len(st.Items) != 1 || st.Items[0].State != string(tc.want) {
				t.Errorf("status items = %+v, want %s", st.Items, tc.want)
			}
			if crepo.settleClosedIssueCalls != 1 || crepo.settleOOBCalls != 0 {
				t.Errorf("settleClosedIssue/OOB calls = %d/%d, want 1/0", crepo.settleClosedIssueCalls, crepo.settleOOBCalls)
			}
			if auditedBeforeSettle != 1 {
				t.Errorf("campaign_issue_settled entries at the state change = %d, want 1 (audit-first)", auditedBeforeSettle)
			}
			p := settledAuditPayload(t, aud)
			if p["outcome"] != string(tc.want) || p["resolved_by"] != campaign.ResolvedByIssueClosed ||
				p["run_id"] != runID.String() || p["prior_state"] != string(campaign.ItemStateReplanning) {
				t.Errorf("settled payload = %v", p)
			}
		})
	}
}

// failingSettleAudit refuses every campaign_issue_settled append so the
// audit-first guard on the replanning issue-closed settle is observable.
type failingSettleAudit struct{ *campaignAuditRecorder }

func (a failingSettleAudit) AppendGlobalChained(ctx context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	if p.Category == categoryCampaignIssueSettled {
		return nil, errInjected
	}
	return a.campaignAuditRecorder.AppendGlobalChained(ctx, p)
}

// TestCampaignStatus_ReplanningIssueClosed_AuditFailLeavesItem pins the
// audit-first refusal: when the campaign_issue_settled append fails, the
// replanning item is NOT settled (no unaudited state change). Deleting the
// append-error guard settles it succeeded.
func TestCampaignStatus_ReplanningIssueClosed_AuditFailLeavesItem(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := newFakeRepo()
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo,
		AuditRepo: failingSettleAudit{&campaignAuditRecorder{}}, GitHub: newRunlessGitHubClient(t, ghState)})
	runID := seedTerminalRun(t, rrepo, run.StateFailed)
	item := cItemWithRun("issue:100", nil, campaign.ItemStateReplanning, runID)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StateRunning

	_ = getCampaignStatusBody(t, s, c.ID)

	if item.State != campaign.ItemStateReplanning {
		t.Errorf("item state = %s, want replanning (audit append failed, settle withheld)", item.State)
	}
	if crepo.settleClosedIssueCalls != 0 {
		t.Errorf("settleClosedIssueCalls = %d, want 0", crepo.settleClosedIssueCalls)
	}
}

// TestCampaignStatus_ReplanningIssueClosed_SettleFailAfterAppend pins the
// accepted AT-LEAST-ONCE semantics of the audit-first replanning settle
// (#5379): when the campaign_issue_settled append lands but the
// SettleCampaignItemForClosedIssue write then fails, the entry is NOT rolled
// back, the item stays replanning with no resolved_by marker, and every later
// read appends another entry until the write lands. Once it lands, the item is
// succeeded and no further entry is appended. The item row, not the entry
// count, is authoritative (docs/issue-comment-surfaces.md). Moving the append
// after the settle (settle-first) records zero entries on the failing reads.
func TestCampaignStatus_ReplanningIssueClosed_SettleFailAfterAppend(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := newFakeRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	runID := seedTerminalRun(t, rrepo, run.StateFailed)
	item := cItemWithRun("issue:100", nil, campaign.ItemStateReplanning, runID)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StateRunning
	crepo.settleClosedIssueErr = errInjected

	for read := 1; read <= 2; read++ {
		_ = getCampaignStatusBody(t, s, c.ID)
		if item.State != campaign.ItemStateReplanning || item.ResolvedBy != "" {
			t.Fatalf("read %d: item = %s resolved_by=%q, want replanning with no marker (state write failed)", read, item.State, item.ResolvedBy)
		}
		if got := aud.count(categoryCampaignIssueSettled); got != read {
			t.Fatalf("read %d: campaign_issue_settled entries = %d, want %d (audit-first, one per attempt)", read, got, read)
		}
	}

	crepo.settleClosedIssueErr = nil
	_ = getCampaignStatusBody(t, s, c.ID)
	if item.State != campaign.ItemStateSucceeded || item.ResolvedBy != campaign.ResolvedByIssueClosed {
		t.Fatalf("after recovery: item = %s resolved_by=%q, want succeeded resolved_by=%q", item.State, item.ResolvedBy, campaign.ResolvedByIssueClosed)
	}
	_ = getCampaignStatusBody(t, s, c.ID)
	if got := aud.count(categoryCampaignIssueSettled); got != 3 {
		t.Errorf("campaign_issue_settled entries after the write landed = %d, want 3 (two failed attempts + the landed one; none after)", got)
	}
	if crepo.settleClosedIssueCalls != 3 {
		t.Errorf("settleClosedIssueCalls = %d, want 3", crepo.settleClosedIssueCalls)
	}
}

// TestCampaignStatus_ReplanningIssueClosed_RacedSettleRefused pins the other
// at-least-once path (#5379): a concurrent write moves the item off replanning
// between the audit-first append and the settle (an operator cancel, or a
// second reader's settle landing first). The repository's from-guard refuses
// the settle, the concurrent state stands untouched, and the appended entry
// stays on the chain describing a settle that did not land.
func TestCampaignStatus_ReplanningIssueClosed_RacedSettleRefused(t *testing.T) {
	crepo := newFakeCampaignRepo()
	rrepo := newFakeRepo()
	aud := &campaignAuditRecorder{}
	ghState := &runlessGitHub{installID: 4242, issues: map[int]runlessIssue{
		100: {state: "closed", stateReason: "completed"},
	}}
	s := New(Config{CampaignRepo: crepo, RunRepo: rrepo, AuditRepo: aud, GitHub: newRunlessGitHubClient(t, ghState)})
	runID := seedTerminalRun(t, rrepo, run.StateFailed)
	item := cItemWithRun("issue:100", nil, campaign.ItemStateReplanning, runID)
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{item})
	c.State = campaign.StateRunning
	// The operator cancel lands after this reader's snapshot and append.
	crepo.onSettleClosedIssue = func() { item.State = campaign.ItemStateCancelled }

	_ = getCampaignStatusBody(t, s, c.ID)

	if crepo.settleClosedIssueCalls != 1 {
		t.Fatalf("settleClosedIssueCalls = %d, want 1", crepo.settleClosedIssueCalls)
	}
	if item.State != campaign.ItemStateCancelled || item.ResolvedBy != "" {
		t.Errorf("item = %s resolved_by=%q, want the concurrent cancel to stand unmarked", item.State, item.ResolvedBy)
	}
	p := settledAuditPayload(t, aud)
	if p["outcome"] != string(campaign.ItemStateSucceeded) || p["prior_state"] != string(campaign.ItemStateReplanning) {
		t.Errorf("settled payload = %v, want the attempted replanning -> succeeded entry retained", p)
	}
}

// TestStartCampaignItemRun_RestartsReplanningItem pins the start-verb admission
// (#5379): POST /runs on a replanning item returns 201, restarts it through
// RestartCampaignItem onto a NEW run, and campaign_issue_restarted records
// prior_state=replanning. Deleting the Replanning membership check refuses it
// 409 item_not_eligible.
func TestStartCampaignItemRun_RestartsReplanningItem(t *testing.T) {
	crepo := newFakeCampaignRepo()
	s, _, aud := newCampaignStartServer(t, crepo)
	rejected := uuid.New()
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateReplanning, rejected),
	})

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Item.State != string(campaign.ItemStateRunning) || body.Item.RunID == nil || *body.Item.RunID == rejected {
		t.Errorf("item = %+v, want running linked to a fresh run (not %s)", body.Item, rejected)
	}
	if crepo.restartCalls != 1 || crepo.reopenCalls != 0 {
		t.Errorf("restart/reopen calls = %d/%d, want 1/0", crepo.restartCalls, crepo.reopenCalls)
	}
	restarted := campaignAuditPayloads(t, aud, "campaign_issue_restarted")
	if len(restarted) != 1 || restarted[0]["prior_state"] != string(campaign.ItemStateReplanning) ||
		restarted[0]["prior_run_id"] != rejected.String() {
		t.Errorf("campaign_issue_restarted = %v, want one with prior_state replanning, prior_run_id %s", restarted, rejected)
	}
}

// TestComputeCampaignNextAction_ReplanningPrecedence pins R2: the replanning
// arm ranks BELOW Eligible (and Paused) and directly ABOVE Restartable, so a
// rejected item never pre-empts fresh DAG-independent work. Deleting the arm
// reports the restartable ref in the second row; moving it above Eligible
// reports the replanning ref in the first.
func TestComputeCampaignNextAction_ReplanningPrecedence(t *testing.T) {
	cases := []struct {
		name    string
		e       campaign.Eligibility
		wantRef string
	}{
		{"eligible outranks replanning", campaign.Eligibility{Eligible: []string{"issue:1"}, Replanning: []string{"issue:2"}}, "issue:1"},
		{"replanning outranks restartable", campaign.Eligibility{Replanning: []string{"issue:2"}, Restartable: []string{"issue:3"}}, "issue:2"},
		{"replanning outranks human-led", campaign.Eligibility{Replanning: []string{"issue:2"}, HumanLed: []string{"issue:4"}}, "issue:2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := computeCampaignNextAction(campaign.StateRunning, tc.e)
			if got.Action != "start_run" || got.IssueRef != tc.wantRef {
				t.Errorf("next_action = %+v, want start_run %s", got, tc.wantRef)
			}
		})
	}
	// Paused outranks replanning.
	if got := computeCampaignNextAction(campaign.StateRunning, campaign.Eligibility{Paused: []string{"issue:5"}, Replanning: []string{"issue:2"}}); got.Action != "resume" {
		t.Errorf("paused + replanning next_action = %+v, want resume", got)
	}
	// A terminal campaign never advertises start_run on a replanning item (the
	// reopen admits only a restartable one); the closed detail counts it.
	got := computeCampaignNextAction(campaign.StateFailed, campaign.Eligibility{Replanning: []string{"issue:2"}})
	if got.Action != "closed" || !strings.Contains(got.Detail, "1 replanning") {
		t.Errorf("terminal replanning next_action = %+v, want closed counting 1 replanning", got)
	}
}

// TestSubmitApproval_RejectPlan_SettlesCampaignItemReplanning is the R5a seam:
// an approver rejects the campaign item's plan stage through the REAL approvals
// handler (with the orchestrator walking the run to failed), run.PlanRejected
// holds over the resulting stages, and the next campaign status read settles
// the item replanning — no hand-written FailStage.
func TestSubmitApproval_RejectPlan_SettlesCampaignItemReplanning(t *testing.T) {
	rr := newOrchestratorRepo()
	r := rr.seedRun()
	plan := rr.seedStage(r.ID, 0, run.StageStateAwaitingApproval) // Type plan
	rr.seedStage(r.ID, 1, run.StageStatePending)
	crepo := newFakeCampaignRepo()
	aud := &campaignAuditRecorder{}
	s := New(Config{
		Addr: "127.0.0.1:0", ApprovalRepo: newFakeApprovalRepo(), RunRepo: rr,
		AuditRepo: aud, CampaignRepo: crepo, Orchestrator: &orchestrator.Orchestrator{Runs: rr},
	})
	c := crepo.seedCampaignWithItems("kuhlman-labs/fishhawk", "issue:99", []*campaign.Item{
		cItemWithRun("issue:100", nil, campaign.ItemStateRunning, r.ID),
	})
	c.State = campaign.StateRunning

	if w := submitApproval(t, s, plan.ID, `{"decision":"reject","comment":"re-scope the issue first"}`); w.Code != http.StatusOK {
		t.Fatalf("reject = %d (body=%s)", w.Code, w.Body.String())
	}
	got, err := rr.GetRun(t.Context(), r.ID)
	if err != nil || got.State != run.StateFailed {
		t.Fatalf("run after reject = %+v (err=%v), want failed", got, err)
	}
	stages, err := rr.ListStagesForRun(t.Context(), r.ID)
	if err != nil {
		t.Fatalf("list stages: %v", err)
	}
	if !run.PlanRejected(stages) {
		t.Fatalf("run.PlanRejected = false over the rejected run's stages %+v", stages)
	}

	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Items) != 1 || st.Items[0].State != string(campaign.ItemStateReplanning) {
		t.Fatalf("items = %+v, want the item replanning after its plan was rejected", st.Items)
	}
	if st.Campaign.State != string(campaign.StateRunning) {
		t.Errorf("campaign state = %q, want running", st.Campaign.State)
	}
}

// TestCampaignItem_PlanRejected_ReplanningThenRestart_E2E is the #5379
// cross-boundary done-means over REAL Postgres (campaign + run repos): one
// driver tick mints and links the item's run; the plan stage is then failed
// with run.FailureReasonGateRejected and the run failed (what the reject
// handler + orchestrator write); the status read shows the SHIPPED wire values
// (state `replanning`, rollup key `replanning`, campaign running, next_action
// start_run); a second tick mints NO run; and POST /runs restarts the item onto
// a different run. It crosses run stage persistence -> run.PlanRejected ->
// the widened campaign_items CHECK -> NextEligible/DeriveState -> HTTP -> the
// driver START pass -> the restart verb.
func TestCampaignItem_PlanRejected_ReplanningThenRestart_E2E(t *testing.T) {
	ctx := context.Background()
	s, crepo, rrepo, aud := newCampaignStartServerPG(t)
	c, err := crepo.CreateCampaign(ctx, campaign.CreateCampaignParams{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99", WorkingDir: seededCampaignWorkingDir,
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	if _, err := crepo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:100"}); err != nil {
		t.Fatalf("create item: %v", err)
	}
	if _, err := crepo.TransitionCampaign(ctx, c.ID, campaign.StateRunning); err != nil {
		t.Fatalf("campaign->running: %v", err)
	}

	tk := &campaigndriver.Ticker{Campaigns: crepo, Runs: rrepo, Starter: e2eDriverStarter{s: s}, Audit: aud}
	tk.Tick(ctx)
	st := getCampaignStatusBody(t, s, c.ID)
	if len(st.Items) != 1 || st.Items[0].RunID == nil || st.Items[0].State != string(campaign.ItemStateRunning) {
		t.Fatalf("after tick 1 items = %+v, want one running item with a linked run", st.Items)
	}
	rejectedRun := *st.Items[0].RunID

	stages, err := rrepo.ListStagesForRun(ctx, rejectedRun)
	if err != nil {
		t.Fatalf("list stages: %v", err)
	}
	var planID uuid.UUID
	for _, sg := range stages {
		if sg.Type == run.StageTypePlan {
			planID = sg.ID
		}
	}
	if planID == uuid.Nil {
		t.Fatalf("no plan stage among %+v", stages)
	}
	if _, err := run.FailStage(ctx, rrepo, planID, run.FailureD, run.FailureReasonGateRejected); err != nil {
		t.Fatalf("fail plan stage: %v", err)
	}
	if cur, _ := rrepo.GetRun(ctx, rejectedRun); cur != nil && cur.State == run.StatePending {
		if _, err := rrepo.TransitionRun(ctx, rejectedRun, run.StateRunning); err != nil {
			t.Fatalf("run->running: %v", err)
		}
	}
	if _, err := rrepo.TransitionRun(ctx, rejectedRun, run.StateFailed); err != nil {
		t.Fatalf("run->failed: %v", err)
	}

	st = getCampaignStatusBody(t, s, c.ID)
	if st.Items[0].State != "replanning" || st.Items[0].RunID == nil || *st.Items[0].RunID != rejectedRun {
		t.Fatalf("item = %+v, want state replanning with run_id %s", st.Items[0], rejectedRun)
	}
	if !containsRef(st.Rollup.Replanning, "issue:100") || containsRef(st.Rollup.Failed, "issue:100") || containsRef(st.Rollup.Cancelled, "issue:100") {
		t.Errorf("rollup = %+v, want issue:100 only in replanning", st.Rollup)
	}
	if st.Campaign.State != string(campaign.StateRunning) {
		t.Errorf("campaign state = %q, want running (not failed)", st.Campaign.State)
	}
	if st.NextAction.Action != "start_run" || st.NextAction.IssueRef != "issue:100" {
		t.Errorf("next_action = %+v, want start_run issue:100", st.NextAction)
	}

	tk.Tick(ctx)
	st = getCampaignStatusBody(t, s, c.ID)
	if st.Items[0].State != "replanning" || *st.Items[0].RunID != rejectedRun {
		t.Fatalf("after tick 2 item = %+v, want still replanning on %s (the driver never dispatches it)", st.Items[0], rejectedRun)
	}
	if n := aud.count("campaign_issue_started"); n != 1 {
		t.Errorf("campaign_issue_started = %d, want 1 (only tick 1 minted)", n)
	}

	w := postStartItemRun(t, s, c.ID, `{"issue_ref":"issue:100","workflow_id":"feature_change","runner_kind":"local"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("restart = %d, want 201 (body=%s)", w.Code, w.Body.String())
	}
	var body startItemRunBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Item.State != string(campaign.ItemStateRunning) || body.Item.RunID == nil || *body.Item.RunID == rejectedRun {
		t.Errorf("restarted item = %+v, want running on a run other than %s", body.Item, rejectedRun)
	}
}
