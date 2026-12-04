package campaign

// dropdeps.go holds the pure, handler-independent core of the campaign
// edge-drop verb (#4512): an explicit, audited, operator-only removal of named
// held depends_on edges from a not-yet-started item. It is side-effect-free
// over []*Item so it is unit-testable without a Repository; the Postgres
// adapter re-runs ValidateDropTarget and ClassifyDrop under its row locks,
// over the LOCKED item and target rows, so a check made before the lock
// cannot be raced.
//
// A drop is RECORDED (campaign_item_dropped_dependencies), and the monotone
// dependency refresh skips a recorded edge through FilterDroppedAdditions, so
// a released edge is never re-added while the tracker still reports it.

import (
	"errors"
	"fmt"
	"strings"
)

// The two shapes a droppable edge can take. They are the values of the
// migration's campaign_item_dropped_dependencies.shape CHECK.
const (
	// DropShapeExternal is an edge onto an issue that is not a campaign
	// member: the campaign can never satisfy it, so it holds the item until
	// the tracker edge closes or the operator drops it.
	DropShapeExternal = "external"
	// DropShapeCancelledMember is an edge onto a member that is cancelled or
	// failed: it will never succeed unless restarted, so it holds the item.
	DropShapeCancelledMember = "cancelled_member"
)

// DroppedDependency is one edge a drop removes: its ref, its shape and, for a
// cancelled_member edge, the target member's state when the drop classified it.
type DroppedDependency struct {
	Ref         string    `json:"ref"`
	Shape       string    `json:"shape"`
	TargetState ItemState `json:"target_state,omitempty"`
}

// Sentinel errors returned by the drop validators and
// Repository.DropCampaignItemDependencies.
var (
	// ErrDependencyNotHeld: a ref to drop is not in the item's persisted
	// depends_on. Returned wrapped by *DependencyNotHeldError.
	ErrDependencyNotHeld = errors.New("campaign: dependency is not held by the item")
	// ErrUnsafeDependencyDrop: a ref to drop targets a member that is not
	// cancelled or failed (pending, blocked, running, paused, replanning or
	// succeeded). There is no override. Returned wrapped by
	// *UnsafeDependencyDropError.
	ErrUnsafeDependencyDrop = errors.New("campaign: dependency targets a member that is not cancelled or failed")
	// ErrItemNotDroppable: the item has started (it is not pending or blocked,
	// or it carries a run), so its edges are no longer the gate. Returned
	// wrapped by *ItemNotDroppableError.
	ErrItemNotDroppable = errors.New("campaign: item has started; its dependencies cannot be dropped")
	// ErrDropUnrecorded: the caller's Record callback failed, so the drop
	// transaction was rolled back and NOTHING was written. Wraps the
	// callback's own error.
	ErrDropUnrecorded = errors.New("campaign: dependency drop could not be recorded")
	// ErrDropInvalid: malformed drop params (no refs, a duplicate ref, a nil
	// Record or a zero DroppedAt). Nothing is read or written.
	ErrDropInvalid = errors.New("campaign: invalid dependency drop params")
)

// DependencyNotHeldError names every ref the item does not hold, and the
// item's persisted depends_on. It wraps ErrDependencyNotHeld.
type DependencyNotHeldError struct {
	Refs      []string
	DependsOn []string
}

func (e *DependencyNotHeldError) Error() string {
	return fmt.Sprintf("%s: %s (depends_on: [%s])", ErrDependencyNotHeld.Error(),
		strings.Join(e.Refs, ", "), strings.Join(e.DependsOn, ", "))
}

// Unwrap makes errors.Is(err, ErrDependencyNotHeld) hold.
func (*DependencyNotHeldError) Unwrap() error { return ErrDependencyNotHeld }

// UnsafeDropTarget is one member a drop refused to release, with its state.
type UnsafeDropTarget struct {
	Ref   string    `json:"ref"`
	State ItemState `json:"state"`
}

// UnsafeDependencyDropError lists every live member target. It wraps
// ErrUnsafeDependencyDrop.
type UnsafeDependencyDropError struct {
	Targets []UnsafeDropTarget
}

func (e *UnsafeDependencyDropError) Error() string {
	parts := make([]string, 0, len(e.Targets))
	for _, t := range e.Targets {
		parts = append(parts, t.Ref+" ("+string(t.State)+")")
	}
	return fmt.Sprintf("%s: %s", ErrUnsafeDependencyDrop.Error(), strings.Join(parts, ", "))
}

// Unwrap makes errors.Is(err, ErrUnsafeDependencyDrop) hold.
func (*UnsafeDependencyDropError) Unwrap() error { return ErrUnsafeDependencyDrop }

// ItemNotDroppableError names the started item, its state and whether it
// carries a run. It wraps ErrItemNotDroppable.
type ItemNotDroppableError struct {
	IssueRef string
	State    ItemState
	Linked   bool
}

func (e *ItemNotDroppableError) Error() string {
	return fmt.Sprintf("%s: %s is %s (linked: %t)", ErrItemNotDroppable.Error(), e.IssueRef, e.State, e.Linked)
}

// Unwrap makes errors.Is(err, ErrItemNotDroppable) hold.
func (*ItemNotDroppableError) Unwrap() error { return ErrItemNotDroppable }

// ValidateDropTarget refuses an item whose edges can no longer be dropped: one
// that is not pending or blocked, or that carries a run. A nil item is
// ErrCampaignItemNotFound.
func ValidateDropTarget(it *Item) error {
	if it == nil {
		return ErrCampaignItemNotFound
	}
	if (it.State != ItemStatePending && it.State != ItemStateBlocked) || it.RunID != nil {
		return &ItemNotDroppableError{IssueRef: it.IssueRef, State: it.State, Linked: it.RunID != nil}
	}
	return nil
}

// ClassifyDrop classifies each ref to drop from item against members, ALL OR
// NOTHING, in this order:
//
//  1. every ref must be canonical (ErrInvalidDependencyRef);
//  2. there must be at least one ref and no duplicate (ErrDropInvalid);
//  3. every ref must be held in item.DependsOn (*DependencyNotHeldError,
//     naming every not-held ref at once);
//  4. a non-member ref is external; a member ref is cancelled_member only
//     when the member is cancelled or failed, and any other member state is
//     refused (*UnsafeDependencyDropError, naming every live target).
//
// It classifies whatever member view it is GIVEN. The Postgres adapter passes
// the member list with every LOCKED target row substituted in, so cancelled or
// failed is re-validated from the locked rows, never from a snapshot.
func ClassifyDrop(item *Item, members []*Item, refs []string) ([]DroppedDependency, error) {
	if item == nil {
		return nil, ErrCampaignItemNotFound
	}
	var bad []string
	for _, ref := range refs {
		if !ValidDependencyRef(ref) {
			bad = append(bad, ref)
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrInvalidDependencyRef, strings.Join(bad, ", "))
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("%w: no refs to drop", ErrDropInvalid)
	}
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if seen[ref] {
			return nil, fmt.Errorf("%w: duplicate ref %s", ErrDropInvalid, ref)
		}
		seen[ref] = true
	}

	held := make(map[string]bool, len(item.DependsOn))
	for _, d := range item.DependsOn {
		held[d] = true
	}
	var notHeld []string
	for _, ref := range refs {
		if !held[ref] {
			notHeld = append(notHeld, ref)
		}
	}
	if len(notHeld) > 0 {
		return nil, &DependencyNotHeldError{Refs: notHeld, DependsOn: append([]string{}, item.DependsOn...)}
	}

	byRef := make(map[string]*Item, len(members))
	for _, m := range members {
		if m != nil {
			byRef[m.IssueRef] = m
		}
	}
	out := make([]DroppedDependency, 0, len(refs))
	var unsafe []UnsafeDropTarget
	for _, ref := range refs {
		m, member := byRef[ref]
		if !member {
			out = append(out, DroppedDependency{Ref: ref, Shape: DropShapeExternal})
			continue
		}
		switch m.State {
		case ItemStateCancelled, ItemStateFailed:
			out = append(out, DroppedDependency{Ref: ref, Shape: DropShapeCancelledMember, TargetState: m.State})
		default:
			unsafe = append(unsafe, UnsafeDropTarget{Ref: ref, State: m.State})
		}
	}
	if len(unsafe) > 0 {
		return nil, &UnsafeDependencyDropError{Targets: unsafe}
	}
	return out, nil
}

// RemoveDependsOn returns persisted without any of refs, keeping the persisted
// order (and any persisted duplicate of a kept ref). It never returns nil, so
// the written column is always a well-formed array.
func RemoveDependsOn(persisted, refs []string) []string {
	drop := make(map[string]bool, len(refs))
	for _, r := range refs {
		drop[r] = true
	}
	out := make([]string, 0, len(persisted))
	for _, r := range persisted {
		if drop[r] {
			continue
		}
		out = append(out, r)
	}
	return out
}

// FilterDroppedAdditions returns a NEW slice holding add without any ref in
// dropped, the item's recorded dropped edges, in add's order. The refresh and
// AppendCampaignItems run every depends_on addition through it, so a recorded
// drop is never re-added. It never aliases add.
func FilterDroppedAdditions(add, dropped []string) []string {
	skip := make(map[string]bool, len(dropped))
	for _, r := range dropped {
		skip[r] = true
	}
	out := make([]string, 0, len(add))
	for _, r := range add {
		if skip[r] {
			continue
		}
		out = append(out, r)
	}
	return out
}

// ValidateDropParams refuses DropCampaignItemDependenciesParams that cannot be
// applied, before any read: a nil Record (an unrecordable drop) or a zero
// DroppedAt. The refs themselves are checked by ClassifyDrop.
func ValidateDropParams(p DropCampaignItemDependenciesParams) error {
	if p.Record == nil {
		return fmt.Errorf("%w: nil Record", ErrDropInvalid)
	}
	if p.DroppedAt.IsZero() {
		return fmt.Errorf("%w: zero DroppedAt", ErrDropInvalid)
	}
	return nil
}
