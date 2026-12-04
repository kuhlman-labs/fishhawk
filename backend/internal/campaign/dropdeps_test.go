package campaign_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
)

// noopDropRecord is a Record callback that always succeeds.
func noopDropRecord(context.Context, campaign.DropOutcome) error { return nil }

func dropItem(ref string, state campaign.ItemState, deps ...string) *campaign.Item {
	return &campaign.Item{ID: uuid.New(), IssueRef: ref, State: state, DependsOn: deps}
}

// TestValidateDropTarget_StartedOrLinkedRefused pins that only a pending or
// blocked item with no run can have its edges dropped. The running and the
// linked-pending fixtures are what the item guard alone refuses.
func TestValidateDropTarget_StartedOrLinkedRefused(t *testing.T) {
	runID := uuid.New()
	linked := dropItem("issue:1", campaign.ItemStatePending, "issue:9")
	linked.RunID = &runID
	for name, it := range map[string]*campaign.Item{
		"running":        dropItem("issue:1", campaign.ItemStateRunning),
		"paused":         dropItem("issue:1", campaign.ItemStatePaused),
		"replanning":     dropItem("issue:1", campaign.ItemStateReplanning),
		"succeeded":      dropItem("issue:1", campaign.ItemStateSucceeded),
		"failed":         dropItem("issue:1", campaign.ItemStateFailed),
		"cancelled":      dropItem("issue:1", campaign.ItemStateCancelled),
		"linked pending": linked,
	} {
		err := campaign.ValidateDropTarget(it)
		var nd *campaign.ItemNotDroppableError
		if !errors.As(err, &nd) || !errors.Is(err, campaign.ErrItemNotDroppable) {
			t.Errorf("%s: err = %v, want *ItemNotDroppableError", name, err)
			continue
		}
		if nd.IssueRef != "issue:1" || nd.State != it.State || nd.Linked != (it.RunID != nil) {
			t.Errorf("%s: error = %+v, want ref issue:1, state %s, linked %t", name, nd, it.State, it.RunID != nil)
		}
	}
	for _, st := range []campaign.ItemState{campaign.ItemStatePending, campaign.ItemStateBlocked} {
		if err := campaign.ValidateDropTarget(dropItem("issue:1", st)); err != nil {
			t.Errorf("%s with no run: err = %v, want nil", st, err)
		}
	}
	if err := campaign.ValidateDropTarget(nil); !errors.Is(err, campaign.ErrCampaignItemNotFound) {
		t.Errorf("nil item: err = %v, want ErrCampaignItemNotFound", err)
	}
}

func TestClassifyDrop_ExternalShape(t *testing.T) {
	item := dropItem("issue:1", campaign.ItemStateBlocked, "issue:2", "issue:900")
	members := []*campaign.Item{item, dropItem("issue:2", campaign.ItemStateRunning)}
	got, err := campaign.ClassifyDrop(item, members, []string{"issue:900"})
	if err != nil {
		t.Fatalf("ClassifyDrop: %v", err)
	}
	want := []campaign.DroppedDependency{{Ref: "issue:900", Shape: campaign.DropShapeExternal}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestClassifyDrop_CancelledMemberShape(t *testing.T) {
	for _, st := range []campaign.ItemState{campaign.ItemStateCancelled, campaign.ItemStateFailed} {
		item := dropItem("issue:1", campaign.ItemStatePending, "issue:2")
		members := []*campaign.Item{item, dropItem("issue:2", st)}
		got, err := campaign.ClassifyDrop(item, members, []string{"issue:2"})
		if err != nil {
			t.Fatalf("%s: ClassifyDrop: %v", st, err)
		}
		want := []campaign.DroppedDependency{{Ref: "issue:2", Shape: campaign.DropShapeCancelledMember, TargetState: st}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", st, got, want)
		}
	}
}

// TestClassifyDrop_LiveMemberUnsafe pins that an edge onto a member in any
// state but cancelled or failed is refused, naming the target and its state.
func TestClassifyDrop_LiveMemberUnsafe(t *testing.T) {
	for _, st := range []campaign.ItemState{
		campaign.ItemStatePending, campaign.ItemStateBlocked, campaign.ItemStateRunning,
		campaign.ItemStatePaused, campaign.ItemStateReplanning, campaign.ItemStateSucceeded,
	} {
		item := dropItem("issue:1", campaign.ItemStatePending, "issue:2")
		members := []*campaign.Item{item, dropItem("issue:2", st)}
		got, err := campaign.ClassifyDrop(item, members, []string{"issue:2"})
		var ue *campaign.UnsafeDependencyDropError
		if !errors.As(err, &ue) || !errors.Is(err, campaign.ErrUnsafeDependencyDrop) {
			t.Errorf("%s: got %+v, err = %v; want *UnsafeDependencyDropError", st, got, err)
			continue
		}
		if want := []campaign.UnsafeDropTarget{{Ref: "issue:2", State: st}}; !reflect.DeepEqual(ue.Targets, want) {
			t.Errorf("%s: targets = %+v, want %+v", st, ue.Targets, want)
		}
	}
}

// TestClassifyDrop_RefNotHeldRefused uses a NON-member ref the item does not
// hold, so only the held check can refuse it (it would otherwise classify
// external). Every not-held ref is named at once.
func TestClassifyDrop_RefNotHeldRefused(t *testing.T) {
	item := dropItem("issue:1", campaign.ItemStatePending, "issue:900")
	members := []*campaign.Item{item}
	got, err := campaign.ClassifyDrop(item, members, []string{"issue:901", "issue:900", "issue:902"})
	var nh *campaign.DependencyNotHeldError
	if !errors.As(err, &nh) || !errors.Is(err, campaign.ErrDependencyNotHeld) {
		t.Fatalf("got %+v, err = %v; want *DependencyNotHeldError", got, err)
	}
	if want := []string{"issue:901", "issue:902"}; !reflect.DeepEqual(nh.Refs, want) {
		t.Errorf("not-held refs = %v, want %v", nh.Refs, want)
	}
	if want := []string{"issue:900"}; !reflect.DeepEqual(nh.DependsOn, want) {
		t.Errorf("depends_on = %v, want %v", nh.DependsOn, want)
	}
}

func TestClassifyDrop_InvalidAndDuplicateRefs(t *testing.T) {
	item := dropItem("issue:1", campaign.ItemStatePending, "issue:900")
	members := []*campaign.Item{item}
	for name, tc := range map[string]struct {
		refs []string
		want error
	}{
		"#N":          {[]string{"#900"}, campaign.ErrInvalidDependencyRef},
		"issue:0":     {[]string{"issue:0"}, campaign.ErrInvalidDependencyRef},
		"unparsable":  {[]string{"issue:900", "unparsable:abc"}, campaign.ErrInvalidDependencyRef},
		"empty":       {nil, campaign.ErrDropInvalid},
		"duplicate":   {[]string{"issue:900", "issue:900"}, campaign.ErrDropInvalid},
		"leading pad": {[]string{"issue:0900"}, campaign.ErrInvalidDependencyRef},
	} {
		if got, err := campaign.ClassifyDrop(item, members, tc.refs); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %+v, err = %v; want %v", name, got, err, tc.want)
		}
	}
	if _, err := campaign.ClassifyDrop(nil, members, []string{"issue:900"}); !errors.Is(err, campaign.ErrCampaignItemNotFound) {
		t.Errorf("nil item: err = %v, want ErrCampaignItemNotFound", err)
	}
}

// TestClassifyDrop_AllOrNothing pins that one unsafe ref refuses the whole
// drop (no partial classification is returned), naming every live target.
func TestClassifyDrop_AllOrNothing(t *testing.T) {
	item := dropItem("issue:1", campaign.ItemStatePending, "issue:900", "issue:2", "issue:3", "issue:4")
	members := []*campaign.Item{
		item,
		dropItem("issue:2", campaign.ItemStateCancelled),
		dropItem("issue:3", campaign.ItemStateRunning),
		dropItem("issue:4", campaign.ItemStateSucceeded),
	}
	got, err := campaign.ClassifyDrop(item, members, []string{"issue:900", "issue:2", "issue:3", "issue:4"})
	var ue *campaign.UnsafeDependencyDropError
	if got != nil || !errors.As(err, &ue) {
		t.Fatalf("got %+v, err = %v; want nil and *UnsafeDependencyDropError", got, err)
	}
	want := []campaign.UnsafeDropTarget{{Ref: "issue:3", State: campaign.ItemStateRunning}, {Ref: "issue:4", State: campaign.ItemStateSucceeded}}
	if !reflect.DeepEqual(ue.Targets, want) {
		t.Errorf("targets = %+v, want %+v", ue.Targets, want)
	}
	if msg := err.Error(); msg == "" {
		t.Error("empty error message")
	}
}

func TestRemoveDependsOn(t *testing.T) {
	for name, tc := range map[string]struct {
		persisted, refs, want []string
	}{
		"keeps order":         {[]string{"issue:3", "issue:1", "issue:2"}, []string{"issue:1"}, []string{"issue:3", "issue:2"}},
		"removes every copy":  {[]string{"issue:1", "issue:2", "issue:1"}, []string{"issue:1"}, []string{"issue:2"}},
		"removes all to none": {[]string{"issue:1"}, []string{"issue:1"}, []string{}},
		"nil persisted":       {nil, []string{"issue:1"}, []string{}},
		"absent ref is no-op": {[]string{"issue:2"}, []string{"issue:9"}, []string{"issue:2"}},
	} {
		got := campaign.RemoveDependsOn(tc.persisted, tc.refs)
		if got == nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %#v, want %#v (non-nil)", name, got, tc.want)
		}
	}
}

func TestFilterDroppedAdditions(t *testing.T) {
	add := []string{"issue:5", "issue:6", "issue:7"}
	got := campaign.FilterDroppedAdditions(add, []string{"issue:6", "issue:99"})
	if want := []string{"issue:5", "issue:7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("filtered = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(add, []string{"issue:5", "issue:6", "issue:7"}) {
		t.Errorf("input mutated: %v", add)
	}
	if got := campaign.FilterDroppedAdditions([]string{"issue:6"}, []string{"issue:6"}); got == nil || len(got) != 0 {
		t.Errorf("all-dropped = %#v, want an empty non-nil slice", got)
	}
	// No dropped set returns a NEW slice equal to add, never add itself.
	none := campaign.FilterDroppedAdditions(add, nil)
	if !reflect.DeepEqual(none, add) {
		t.Errorf("no drops = %v, want %v", none, add)
	}
	if len(none) > 0 && &none[0] == &add[0] {
		t.Error("FilterDroppedAdditions aliased its input")
	}
}

func TestValidateDropParams(t *testing.T) {
	ok := campaign.DropCampaignItemDependenciesParams{
		Refs:      []string{"issue:1"},
		DroppedAt: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		Record:    noopDropRecord,
	}
	if err := campaign.ValidateDropParams(ok); err != nil {
		t.Errorf("valid params: %v", err)
	}
	noRecord := ok
	noRecord.Record = nil
	if err := campaign.ValidateDropParams(noRecord); !errors.Is(err, campaign.ErrDropInvalid) {
		t.Errorf("nil Record: err = %v, want ErrDropInvalid", err)
	}
	zero := ok
	zero.DroppedAt = time.Time{}
	if err := campaign.ValidateDropParams(zero); !errors.Is(err, campaign.ErrDropInvalid) {
		t.Errorf("zero DroppedAt: err = %v, want ErrDropInvalid", err)
	}
}

func TestDropErrors_Messages(t *testing.T) {
	for _, err := range []error{
		&campaign.DependencyNotHeldError{Refs: []string{"issue:2"}, DependsOn: []string{"issue:3"}},
		&campaign.UnsafeDependencyDropError{Targets: []campaign.UnsafeDropTarget{{Ref: "issue:2", State: campaign.ItemStateRunning}}},
		&campaign.ItemNotDroppableError{IssueRef: "issue:1", State: campaign.ItemStateRunning, Linked: true},
	} {
		if err.Error() == "" {
			t.Errorf("%T has an empty message", err)
		}
	}
}
