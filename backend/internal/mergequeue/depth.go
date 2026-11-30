package mergequeue

// depth.go is ADR-150 D1's effective-depth evaluator (#5645): a PURE function
// of the inputs a caller already read. It performs no I/O; the forge read, its
// cache and the train-state read live in the caller (server's
// trainDepthResolver). README.md § "Effective depth (D1)" is the contract.

// DepthReason names one D1 clamp: why a base's effective depth is 1 when its
// declared depth is greater.
type DepthReason string

// The closed D1 reason vocabulary, in canonical order. ResolveDepth lists the
// reasons that fire in exactly this order.
const (
	// DepthReasonMergeMethodRebase: the repository declares merge_method
	// rebase, whose landing rewrites commits a candidate did not verify.
	DepthReasonMergeMethodRebase DepthReason = "merge_method_rebase"
	// DepthReasonForgeUnsupported: the run's forge family is not GitHub.
	DepthReasonForgeUnsupported DepthReason = "forge_unsupported"
	// DepthReasonBaseRequiresUpToDate: classic protection's strict
	// required-status-checks, an active ruleset's strict policy, or an
	// active merge-queue rule requires a head to be up to date with the base.
	DepthReasonBaseRequiresUpToDate DepthReason = "base_requires_up_to_date"
	// DepthReasonProtectionUnreadable: the base's protection could not be
	// read (fail closed).
	DepthReasonProtectionUnreadable DepthReason = "protection_unreadable"
	// DepthReasonCapabilityAbsent: the base's newest candidate pass came from
	// a runner without ADR-150 D3's capability.
	DepthReasonCapabilityAbsent DepthReason = "capability_absent"
	// DepthReasonBaseStopped: the base's train is stopped (D6).
	DepthReasonBaseStopped DepthReason = "base_stopped"
	// DepthReasonDeclarationUnreadable: the admission spec carrying the
	// declaration does not parse (fail closed; an extension beyond D1's list).
	DepthReasonDeclarationUnreadable DepthReason = "declaration_unreadable"
	// DepthReasonTrainStateUnreadable: the train-state read (stop, capability)
	// failed (fail closed; an extension beyond D1's list).
	DepthReasonTrainStateUnreadable DepthReason = "train_state_unreadable"
)

// DepthReasons returns the closed reason vocabulary in canonical order.
func DepthReasons() []DepthReason {
	return []DepthReason{
		DepthReasonMergeMethodRebase,
		DepthReasonForgeUnsupported,
		DepthReasonBaseRequiresUpToDate,
		DepthReasonProtectionUnreadable,
		DepthReasonCapabilityAbsent,
		DepthReasonBaseStopped,
		DepthReasonDeclarationUnreadable,
		DepthReasonTrainStateUnreadable,
	}
}

// DepthInputs is every D1 input, as the caller read it. Comparable scalars
// only: DepthSignal compares it with ==, so a non-comparable field breaks the
// build.
type DepthInputs struct {
	// Declared is the declared depth (spec.DeclaredMergeQueueDepth); below 1
	// is treated as 1.
	Declared int
	// DeclarationUnreadable: the admission spec did not parse.
	DeclarationUnreadable bool
	// MergeMethodRebase: the declared merge_method is rebase.
	MergeMethodRebase bool
	// ForgeUnsupported: the forge family is not GitHub.
	ForgeUnsupported bool
	// ProtectionUnreadable: the protection read failed or was impossible.
	ProtectionUnreadable bool
	// ClassicStrict, RulesetStrict, MergeQueueRule: the base's up-to-date
	// requirement sources.
	ClassicStrict  bool
	RulesetStrict  bool
	MergeQueueRule bool
	// CapabilityAbsent: the newest recorded capability outcome is absent.
	CapabilityAbsent bool
	// Stopped: the base's train is stopped.
	Stopped bool
	// TrainStateUnreadable: the train-state read failed.
	TrainStateUnreadable bool
}

// EffectiveDepth is ResolveDepth's verdict.
type EffectiveDepth struct {
	// Declared is the declared depth after the below-1 floor.
	Declared int
	// Depth is the effective depth: 1 when any reason fired, else Declared.
	Depth int
	// Reasons is every clamp that fired, in canonical order; nil when none.
	// A declared depth of 1 carries no reason.
	Reasons []DepthReason
	// Inputs is the inputs the verdict was computed from.
	Inputs DepthInputs
}

// DepthSignal is the comparable rebuild signal: a caller compares the signal
// it built against with the current one using ==, and a change is the
// caller's Rebuild(depth_changed).
type DepthSignal struct {
	Depth  int
	Inputs DepthInputs
}

// Signal returns e's rebuild signal.
func (e EffectiveDepth) Signal() DepthSignal {
	return DepthSignal{Depth: e.Depth, Inputs: e.Inputs}
}

// ResolveDepth evaluates ADR-150 D1 over in. It is pure.
func ResolveDepth(in DepthInputs) EffectiveDepth {
	declared := in.Declared
	if declared < 1 {
		declared = 1
	}
	out := EffectiveDepth{Declared: declared, Depth: declared, Inputs: in}
	if in.DeclarationUnreadable {
		out.Depth = 1
		out.Reasons = []DepthReason{DepthReasonDeclarationUnreadable}
		return out
	}
	if declared == 1 {
		return out
	}
	var reasons []DepthReason
	if in.MergeMethodRebase {
		reasons = append(reasons, DepthReasonMergeMethodRebase)
	}
	if in.ForgeUnsupported {
		reasons = append(reasons, DepthReasonForgeUnsupported)
	}
	if in.ClassicStrict || in.RulesetStrict || in.MergeQueueRule {
		reasons = append(reasons, DepthReasonBaseRequiresUpToDate)
	}
	if in.ProtectionUnreadable {
		reasons = append(reasons, DepthReasonProtectionUnreadable)
	}
	if in.CapabilityAbsent {
		reasons = append(reasons, DepthReasonCapabilityAbsent)
	}
	if in.Stopped {
		reasons = append(reasons, DepthReasonBaseStopped)
	}
	if in.TrainStateUnreadable {
		reasons = append(reasons, DepthReasonTrainStateUnreadable)
	}
	if len(reasons) > 0 {
		out.Depth = 1
		out.Reasons = reasons
	}
	return out
}
