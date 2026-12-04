package campaign

import (
	"context"

	"github.com/google/uuid"
)

// BaseFake is a no-op implementation of Repository. Embed it in a test fake
// and override only the methods the test exercises — the same pattern as
// run.BaseFake, so a test author doesn't write interface-completeness stubs
// that break every time Repository gains a method.
//
// Single-entity methods return nil, ErrNotFound. Slice methods return nil, nil.
type BaseFake struct{}

// compile-time check: BaseFake must satisfy Repository.
var _ Repository = BaseFake{}

// CreateCampaign returns nil, ErrNotFound.
func (BaseFake) CreateCampaign(_ context.Context, _ CreateCampaignParams) (*Campaign, error) {
	return nil, ErrNotFound
}

// GetCampaign returns nil, ErrNotFound.
func (BaseFake) GetCampaign(_ context.Context, _ uuid.UUID) (*Campaign, error) {
	return nil, ErrNotFound
}

// GetCampaignAccountID returns "", ErrNotFound. It is what makes BaseFake
// satisfy the REQUIRED AccountGetter portion of Repository (ADR-057 / #1830,
// promoted by E44.11 / #2074) — no longer an optional freebie. Because
// enforceCampaignAccount now calls it unconditionally and fails CLOSED on any
// error, a BaseFake-backed repo yields 503 on the get-campaign ownership gate
// rather than the old untenanted-allow; a fake that wants the gate to pass
// must return a real account.
func (BaseFake) GetCampaignAccountID(_ context.Context, _ uuid.UUID) (string, error) {
	return "", ErrNotFound
}

// GetCampaignByIdempotencyKey returns nil, ErrNotFound.
func (BaseFake) GetCampaignByIdempotencyKey(_ context.Context, _, _ string) (*Campaign, error) {
	return nil, ErrNotFound
}

// ListCampaigns returns nil, nil.
func (BaseFake) ListCampaigns(_ context.Context, _ ListCampaignsFilter) ([]*Campaign, error) {
	return nil, nil
}

// TransitionCampaign returns nil, ErrNotFound.
func (BaseFake) TransitionCampaign(_ context.Context, _ uuid.UUID, _ State) (*Campaign, error) {
	return nil, ErrNotFound
}

// CreateCampaignItem returns nil, ErrNotFound.
func (BaseFake) CreateCampaignItem(_ context.Context, _ CreateCampaignItemParams) (*Item, error) {
	return nil, ErrNotFound
}

// GetCampaignItem returns nil, ErrNotFound.
func (BaseFake) GetCampaignItem(_ context.Context, _ uuid.UUID) (*Item, error) {
	return nil, ErrNotFound
}

// ListCampaignItemsForCampaign returns nil, nil.
func (BaseFake) ListCampaignItemsForCampaign(_ context.Context, _ uuid.UUID) ([]*Item, error) {
	return nil, nil
}

// ListCampaignItemsForRun returns nil, nil.
func (BaseFake) ListCampaignItemsForRun(_ context.Context, _ uuid.UUID) ([]*Item, error) {
	return nil, nil
}

// SetCampaignItemRun returns nil, ErrNotFound.
func (BaseFake) SetCampaignItemRun(_ context.Context, _ uuid.UUID, _ *uuid.UUID) (*Item, error) {
	return nil, ErrNotFound
}

// ClaimCampaignItemStart returns nil, ErrNotFound. A fake that drives an item
// start overrides it (and LinkClaimedCampaignItemRun) with the Postgres
// semantics the test needs.
func (BaseFake) ClaimCampaignItemStart(_ context.Context, _ ClaimCampaignItemStartParams) (*StartClaim, error) {
	return nil, ErrNotFound
}

// LinkClaimedCampaignItemRun returns nil, ErrNotFound.
func (BaseFake) LinkClaimedCampaignItemRun(_ context.Context, _ LinkClaimedCampaignItemRunParams) (*Item, error) {
	return nil, ErrNotFound
}

// ReleaseCampaignItemStart returns nil (nothing to release), matching the
// real adapter's idempotent no-row release.
func (BaseFake) ReleaseCampaignItemStart(_ context.Context, _, _ uuid.UUID) error {
	return nil
}

// SetCampaignItemAutonomy returns nil, ErrNotFound.
func (BaseFake) SetCampaignItemAutonomy(_ context.Context, _ uuid.UUID, _ string) (*Item, error) {
	return nil, ErrNotFound
}

// TransitionCampaignItem returns nil, ErrNotFound.
func (BaseFake) TransitionCampaignItem(_ context.Context, _ uuid.UUID, _ ItemState) (*Item, error) {
	return nil, ErrNotFound
}

// PauseCampaignItem returns nil, ErrNotFound.
func (BaseFake) PauseCampaignItem(_ context.Context, _ uuid.UUID, _ PauseReason) (*Item, error) {
	return nil, ErrNotFound
}

// RestartCampaignItem returns nil, ErrNotFound.
func (BaseFake) RestartCampaignItem(_ context.Context, _ uuid.UUID) (*Item, error) {
	return nil, ErrNotFound
}

// ReopenCampaignForItemRestart returns nil, nil, ErrNotFound.
func (BaseFake) ReopenCampaignForItemRestart(_ context.Context, _, _ uuid.UUID) (*Campaign, *Item, error) {
	return nil, nil, ErrNotFound
}

// SettleCampaignItemOutOfBand returns nil, ErrNotFound.
func (BaseFake) SettleCampaignItemOutOfBand(_ context.Context, _ uuid.UUID) (*Item, error) {
	return nil, ErrNotFound
}

// SettleCampaignItemForClosedIssue returns nil, ErrNotFound.
func (BaseFake) SettleCampaignItemForClosedIssue(_ context.Context, _ uuid.UUID, _ ItemState) (*Item, error) {
	return nil, ErrNotFound
}

// AppendCampaignItems returns nil, ErrNotFound.
func (BaseFake) AppendCampaignItems(_ context.Context, _ AppendCampaignItemsParams) (*AppendOutcome, error) {
	return nil, ErrNotFound
}

// GetDispatchHold returns nil, nil (no hold).
func (BaseFake) GetDispatchHold(_ context.Context, _ uuid.UUID) (*DispatchHold, error) {
	return nil, nil
}

// ListDispatchHolds returns nil, nil (no holds in any scope).
func (BaseFake) ListDispatchHolds(_ context.Context, _ DispatchHoldScope) ([]*DispatchHold, error) {
	return nil, nil
}

// ReleaseDispatchHold returns nil, nil (nothing to release).
func (BaseFake) ReleaseDispatchHold(_ context.Context, _ ReleaseDispatchHoldParams) (*DispatchHold, error) {
	return nil, nil
}

// DropCampaignItemDependencies returns nil, ErrNotFound. A fake that drives a
// drop overrides it with the Postgres semantics the test needs.
func (BaseFake) DropCampaignItemDependencies(_ context.Context, _ DropCampaignItemDependenciesParams) (*DropOutcome, error) {
	return nil, ErrNotFound
}

// ListDroppedDependencies returns an empty map and nil: no recorded drops, so
// a BaseFake-backed refresh re-adds nothing it would not have before #4512.
func (BaseFake) ListDroppedDependencies(_ context.Context, _ uuid.UUID) (map[uuid.UUID][]string, error) {
	return map[uuid.UUID][]string{}, nil
}
