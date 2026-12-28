package mcpserver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

type doctorImplementCeiling struct {
	Configured         bool                           `json:"configured" jsonschema:"false means no host ceiling configured"`
	Group              string                         `json:"group" jsonschema:"local-implement:<label>"`
	Limit              int                            `json:"limit,omitempty" jsonschema:"host ceiling before taking the minimum with a stage spec"`
	Source             string                         `json:"source,omitempty" jsonschema:"declaration or fishhawkd_default when configured"`
	IgnoredDeclaration *concurrencyIgnoredDeclaration `json:"ignored_declaration,omitempty" jsonschema:"stale or dropped declaration"`
}

type doctorHostGroupCheck struct {
	Name        string `json:"name" jsonschema:"implement or the host_group_limits name"`
	Variable    string `json:"variable" jsonschema:"dispatcher input compared locally"`
	LocalSource string `json:"local_source,omitempty" jsonschema:"env, unset or invalid in this MCP process only, omitted when local reads are disabled"`
	LocalLimit  int    `json:"local_limit,omitempty" jsonschema:"valid local value for this group only"`
	Check       string `json:"check" jsonschema:"match, mismatch, not_set, invalid, not_applicable or unverified (server evidence missing)"`
}

const (
	implementName   = hostdispatcher.HostGroupLimitKeyImplement
	previewName     = "preview-target"
	localGroupScope = "Local values are those of this MCP process only. The shim does not read FISHHAWK_HOST_IMPLEMENT_LIMIT or FISHHAWK_HOST_GROUP_LIMITS from a checkout .env. The dispatcher may still declare them."
)

func ignoredClause(d *concurrencyIgnoredDeclaration) string {
	if d == nil {
		return ""
	}
	if d.Reason == "stale" {
		return fmt.Sprintf(" (ignored stale declaration %d)", d.Limit)
	}
	return " (declaration dropped)"
}

type doctorLocalLimits struct {
	implement                       int
	groups                          map[string]int
	invalidImplement, invalidGroups bool
}

func localDoctorLimits(lookup func(string) (string, bool), reason string) doctorLocalLimits {
	if reason != "" || lookup == nil {
		return doctorLocalLimits{}
	}
	implement, _, implErr := resolveHostImplementLimit(lookup)
	groups, groupErr := resolveHostGroupLimits(lookup)
	return doctorLocalLimits{implement: implement, groups: groups, invalidImplement: implErr != nil, invalidGroups: groupErr != nil}
}

func (local doctorLocalLimits) compare(name string, limit int, verified bool, reason string) doctorHostGroupCheck {
	row := doctorHostGroupCheck{Name: name, Variable: hostGroupLimitsEnv}
	value, invalid := local.groups[name], local.invalidGroups
	if name == implementName {
		row.Variable = hostImplementLimitEnv
		value, invalid = local.implement, local.invalidImplement
	}
	switch {
	case reason != "":
		row.Check = "not_applicable"
	case invalid:
		row.LocalSource, row.Check = "invalid", "invalid"
	case value == 0:
		row.LocalSource, row.Check = "unset", "not_set"
	default:
		row.LocalSource, row.LocalLimit, row.Check = "env", value, governingCheckMismatch
		if value == limit {
			row.Check = governingCheckMatch
		}
	}
	if !verified {
		row.Check = governingCheckUnverified
	}
	return row
}

// Join by name, independent of the server's ordering. Zero only represents
// explicit absence when the server verified the implement decision.
func (v *hostCapacityGoverningView) groupEvidence(name string) (int, string, bool) {
	if v != nil {
		if c := v.ImplementCeiling; name == implementName && c != nil {
			text := c.Group + " has no host ceiling configured"
			if c.Configured {
				text = fmt.Sprintf("%s host ceiling %d (source %s), each stage uses min(spec, ceiling)", c.Group, c.Limit, c.Source)
			}
			return c.Limit, text + ignoredClause(c.IgnoredDeclaration), true
		}
		for _, g := range v.HostGroups {
			if g.Name == name {
				return g.Limit, fmt.Sprintf("%s at %d (source %s)", g.Group, g.Limit, g.Source) + ignoredClause(g.IgnoredDeclaration), true
			}
		}
	}
	return 0, name + " unverified", false
}

func (rung *hostCapacityRung) compareHostGroups(lookup func(string) (string, bool), reason string) {
	local := localDoctorLimits(lookup, reason)
	names := []string{implementName, governingHostGroupVerify, previewName}
	v := rung.Governing
	if v != nil {
		for _, name := range append(v.names, slices.Sorted(maps.Keys(local.groups))...) {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	notes := []string{rung.Note}
	warnings := []string{rung.Warning}
	if reason != "" {
		notes = append(notes, "Local implement and group settings were not read ("+reason+").")
	} else {
		notes = append(notes, localGroupScope)
		if local.invalidImplement {
			warnings = append(warnings, "Invalid "+hostImplementLimitEnv+" here. Use an integer in 1..64 or unset it.")
		}
		if local.invalidGroups {
			warnings = append(warnings, "Invalid "+hostGroupLimitsEnv+" here. Use up to 16 comma-separated name=limit pairs in 1..64, excluding capacity and implement, or unset it.")
		}
	}
	for _, name := range names {
		limit, served, verified := v.groupEvidence(name)
		row := local.compare(name, limit, verified, reason)
		rung.GroupChecks = append(rung.GroupChecks, row)
		detail := served
		if reason == "" {
			here := row.LocalSource
			if row.LocalLimit > 0 {
				here = fmt.Sprint(row.LocalLimit)
			}
			detail += fmt.Sprintf(", %s=%s here (%s)", row.Variable, here, row.Check)
		}
		notes = append(notes, detail+".")
		switch {
		case row.Check == governingCheckMismatch:
			warnings = append(warnings, detail+". Align or unset "+row.Variable+" here, or check the dispatcher's declaration and fishhawkd defaults.")
		case !verified && v != nil:
			remedy := "Check the dispatcher's " + row.Variable + " and the server response."
			if name == implementName {
				remedy = "Upgrade fishhawkd or check its implement ceiling response."
			}
			warnings = append(warnings, detail+". "+remedy)
		}
	}
	if v != nil && len(warnings) > 1 && !strings.Contains(rung.Warning, accountResidual) {
		warnings = append(warnings, "Note "+accountResidual+".")
	}
	rung.Note = strings.Join(notes, " ")
	rung.Warning = strings.TrimSpace(strings.Join(warnings, " "))
}

type doctorGateContainerBound struct {
	Status          string `json:"status" jsonschema:"suggested or unavailable"`
	Reason          string `json:"reason,omitempty" jsonschema:"why no suggestion is available"`
	Note            string `json:"note" jsonschema:"runtime selection, arithmetic and independent service costs, or reason unavailable"`
	Runtime         string `json:"runtime,omitempty" jsonschema:"runtime reporting the allotment"`
	MemoryBytes     uint64 `json:"memory_bytes,omitempty" jsonschema:"runtime memory allotment in bytes"`
	CPUs            uint64 `json:"cpus,omitempty" jsonschema:"runtime CPU allotment"`
	Verify          int    `json:"verify,omitempty" jsonschema:"governing verify limit"`
	VerifySource    string `json:"verify_source,omitempty" jsonschema:"verify limit source"`
	Implement       int    `json:"implement,omitempty" jsonschema:"host implement ceiling"`
	ImplementSource string `json:"implement_source,omitempty" jsonschema:"implement ceiling source"`
	Slots           uint64 `json:"slots,omitempty" jsonschema:"verify plus implement divisor"`
	Memory          string `json:"suggested_memory,omitempty" jsonschema:"per-container --memory in bytes"`
	CPUShare        string `json:"suggested_cpus,omitempty" jsonschema:"per-container --cpus"`
}

func unavailableGateBound(reason, note string) doctorGateContainerBound {
	return doctorGateContainerBound{Status: "unavailable", Reason: reason, Note: note}
}

func (r *runResolver) doctorGateBound(ctx context.Context, v *hostCapacityGoverningView, reason string) doctorGateContainerBound {
	if v == nil || v.ImplementCeiling == nil {
		return unavailableGateBound("implement_unverified", "The server's implement ceiling could not be verified.")
	}
	c := v.ImplementCeiling
	if !c.Configured {
		return unavailableGateBound("no_host_ceiling", "No host ceiling configured for implement.")
	}
	var verify hostGroupGoverningView
	for _, g := range v.HostGroups {
		if g.Name == governingHostGroupVerify {
			verify = g
			break
		}
	}
	if verify.Limit == 0 {
		return unavailableGateBound("verify_unverified", "The server's verify limit could not be verified.")
	}
	if reason != "" {
		return unavailableGateBound(reason, "Runtime probe skipped ("+reason+"). Only operator stdio can inspect the runtime.")
	}
	if r.gateProbe == nil {
		return unavailableGateBound("runtime_unavailable", "No runtime probe configured.")
	}
	rt := r.gateProbe(ctx)
	if rt.runtime == "" {
		return unavailableGateBound("runtime_unavailable", rt.note())
	}
	bounds := sizeDoctorGate(rt.memoryBytes, rt.cpus, verify.Limit, c.Limit)
	if bounds.reason != "" {
		return unavailableGateBound(bounds.reason, "The share is below the runner minimum (6 MiB or 0.01 CPU). "+rt.note())
	}
	return doctorGateContainerBound{
		Status: "suggested", Runtime: rt.runtime, MemoryBytes: rt.memoryBytes, CPUs: rt.cpus,
		Verify: verify.Limit, VerifySource: verify.Source, Implement: c.Limit, ImplementSource: c.Source, Slots: bounds.slots,
		Memory: bounds.memory, CPUShare: bounds.cpus,
		Note: fmt.Sprintf("%s reports %d bytes and %d CPUs. Dividing by verify %d (%s) + implement %d (%s) = %d gives --memory %s and --cpus %s per container. "+
			"These correspond to the existing FISHHAWK_GATE_MEMORY and FISHHAWK_GATE_CPUS inputs set where the runner runs. "+
			"This suggestion changes nothing. Each Postgres gate service adds another full independent bound. %s",
			rt.runtime, rt.memoryBytes, rt.cpus, verify.Limit, verify.Source, c.Limit, c.Source, bounds.slots, bounds.memory, bounds.cpus, rt.note()),
	}
}
