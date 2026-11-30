package mergequeue

import (
	"reflect"
	"slices"
	"testing"
)

func TestResolveDepth_EachClampNamesItsReason(t *testing.T) {
	for _, tc := range []struct {
		name        string
		in          DepthInputs
		wantDepth   int
		wantReasons []DepthReason
	}{
		{"no clamp", DepthInputs{Declared: 3}, 3, nil},
		{"merge method rebase", DepthInputs{Declared: 3, MergeMethodRebase: true}, 1, []DepthReason{DepthReasonMergeMethodRebase}},
		{"forge unsupported", DepthInputs{Declared: 3, ForgeUnsupported: true}, 1, []DepthReason{DepthReasonForgeUnsupported}},
		{"classic strict", DepthInputs{Declared: 3, ClassicStrict: true}, 1, []DepthReason{DepthReasonBaseRequiresUpToDate}},
		{"ruleset strict", DepthInputs{Declared: 3, RulesetStrict: true}, 1, []DepthReason{DepthReasonBaseRequiresUpToDate}},
		{"merge queue rule", DepthInputs{Declared: 3, MergeQueueRule: true}, 1, []DepthReason{DepthReasonBaseRequiresUpToDate}},
		{"protection unreadable", DepthInputs{Declared: 3, ProtectionUnreadable: true}, 1, []DepthReason{DepthReasonProtectionUnreadable}},
		{"capability absent", DepthInputs{Declared: 3, CapabilityAbsent: true}, 1, []DepthReason{DepthReasonCapabilityAbsent}},
		{"base stopped", DepthInputs{Declared: 3, Stopped: true}, 1, []DepthReason{DepthReasonBaseStopped}},
		{"train state unreadable", DepthInputs{Declared: 3, TrainStateUnreadable: true}, 1, []DepthReason{DepthReasonTrainStateUnreadable}},
		{"declaration unreadable", DepthInputs{Declared: 3, DeclarationUnreadable: true}, 1, []DepthReason{DepthReasonDeclarationUnreadable}},
		{"declaration unreadable at declared 1", DepthInputs{Declared: 1, DeclarationUnreadable: true, Stopped: true}, 1, []DepthReason{DepthReasonDeclarationUnreadable}},
		{"declared 1 with clamps set carries no reason", DepthInputs{Declared: 1, MergeMethodRebase: true, ProtectionUnreadable: true, Stopped: true}, 1, nil},
		{"declared 0 is treated as 1", DepthInputs{Declared: 0, Stopped: true}, 1, nil},
		{"several clamps in canonical order", DepthInputs{
			Declared: 4, TrainStateUnreadable: true, Stopped: true, CapabilityAbsent: true, ProtectionUnreadable: true,
			MergeQueueRule: true, ForgeUnsupported: true, MergeMethodRebase: true,
		}, 1, []DepthReason{
			DepthReasonMergeMethodRebase, DepthReasonForgeUnsupported, DepthReasonBaseRequiresUpToDate,
			DepthReasonProtectionUnreadable, DepthReasonCapabilityAbsent, DepthReasonBaseStopped,
			DepthReasonTrainStateUnreadable,
		}},
		{"three up-to-date sources name the reason once", DepthInputs{Declared: 2, ClassicStrict: true, RulesetStrict: true, MergeQueueRule: true}, 1,
			[]DepthReason{DepthReasonBaseRequiresUpToDate}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveDepth(tc.in)
			if got.Depth != tc.wantDepth {
				t.Errorf("Depth = %d, want %d", got.Depth, tc.wantDepth)
			}
			if !reflect.DeepEqual(got.Reasons, tc.wantReasons) {
				t.Errorf("Reasons = %#v, want %#v", got.Reasons, tc.wantReasons)
			}
			if got.Inputs != tc.in {
				t.Errorf("Inputs = %+v, want the inputs passed", got.Inputs)
			}
			wantDeclared := max(tc.in.Declared, 1)
			if got.Declared != wantDeclared {
				t.Errorf("Declared = %d, want %d", got.Declared, wantDeclared)
			}
		})
	}
}

func TestResolveDepth_ReasonsClosedSet(t *testing.T) {
	want := []DepthReason{
		"merge_method_rebase", "forge_unsupported", "base_requires_up_to_date", "protection_unreadable",
		"capability_absent", "base_stopped", "declaration_unreadable", "train_state_unreadable",
	}
	if got := DepthReasons(); !slices.Equal(got, want) {
		t.Fatalf("DepthReasons() = %v, want %v", got, want)
	}
	consts := []DepthReason{
		DepthReasonMergeMethodRebase, DepthReasonForgeUnsupported, DepthReasonBaseRequiresUpToDate,
		DepthReasonProtectionUnreadable, DepthReasonCapabilityAbsent, DepthReasonBaseStopped,
		DepthReasonDeclarationUnreadable, DepthReasonTrainStateUnreadable,
	}
	if !slices.Equal(consts, want) {
		t.Fatalf("constants = %v, want %v", consts, want)
	}
}

func TestDepthSignal_ChangesOnEveryInput(t *testing.T) {
	base := DepthInputs{Declared: 3}
	baseSignal := ResolveDepth(base).Signal()
	if again := ResolveDepth(base).Signal(); again != baseSignal {
		t.Fatalf("identical inputs gave %+v and %+v, want ==", baseSignal, again)
	}
	flips := map[string]func(*DepthInputs){
		"Declared":              func(in *DepthInputs) { in.Declared = 4 },
		"DeclarationUnreadable": func(in *DepthInputs) { in.DeclarationUnreadable = true },
		"MergeMethodRebase":     func(in *DepthInputs) { in.MergeMethodRebase = true },
		"ForgeUnsupported":      func(in *DepthInputs) { in.ForgeUnsupported = true },
		"ProtectionUnreadable":  func(in *DepthInputs) { in.ProtectionUnreadable = true },
		"ClassicStrict":         func(in *DepthInputs) { in.ClassicStrict = true },
		"RulesetStrict":         func(in *DepthInputs) { in.RulesetStrict = true },
		"MergeQueueRule":        func(in *DepthInputs) { in.MergeQueueRule = true },
		"CapabilityAbsent":      func(in *DepthInputs) { in.CapabilityAbsent = true },
		"Stopped":               func(in *DepthInputs) { in.Stopped = true },
		"TrainStateUnreadable":  func(in *DepthInputs) { in.TrainStateUnreadable = true },
	}
	// Every DepthInputs field must have a flip, so a new input cannot be
	// added without proving it reaches the signal.
	if n := reflect.TypeOf(DepthInputs{}).NumField(); n != len(flips) {
		t.Fatalf("DepthInputs has %d fields, flips cover %d", n, len(flips))
	}
	for name, flip := range flips {
		in := base
		flip(&in)
		if got := ResolveDepth(in).Signal(); got == baseSignal {
			t.Errorf("flipping %s left the signal unchanged (%+v)", name, got)
		}
	}
}
