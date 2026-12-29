package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// The governing host-capacity read (#5615, ADR-094 A5 item 3):
// fishhawk_doctor's host_capacity rung reads GET
// /v0/host-dispatchers/{host}/capacity, the server's own marker ladder for
// the caller's account, and makes it primary over this process's local
// FISHHAWK_HOST_CAPACITY value.

// governingReadTimeout bounds the doctor's governing read, so a slow or hung
// backend degrades the rung to unverified instead of stalling the tool.
const governingReadTimeout = 10 * time.Second

// The groups[] kinds the doctor reads: governingGroupKindCapacity is
// host:<label>:capacity; governingGroupKindHostGroup is every other host
// group sized by ADR-094 A6 item 2 (verify, preview-target, <n>), carrying
// its host_group_limits name.
const (
	governingGroupKindImplement = "implement"
	governingGroupKindCapacity  = "capacity"
	governingGroupKindHostGroup = "host_group"
)

// governingHostGroupVerify is local-verify:<label>'s host_group_limits name.
const governingHostGroupVerify = "verify"

// hostGoverningLimits mirrors the server's HostGoverningLimits.
type hostGoverningLimits struct {
	ImplementCeilingConfigured *bool                `json:"implement_ceiling_configured"`
	IgnoredImplementLimit      int                  `json:"ignored_implement_limit,omitempty"`
	HostLabel                  string               `json:"host_label"`
	Groups                     []hostGoverningGroup `json:"groups"`
	HostImplementLimit         *int                 `json:"host_implement_limit,omitempty"`
	Heartbeat                  string               `json:"heartbeat"`
	LastHeartbeatAt            *time.Time           `json:"last_heartbeat_at,omitempty"`
	DroppedDeclaration         string               `json:"dropped_declaration,omitempty"`
	DroppedDeclarationReason   string               `json:"dropped_declaration_reason,omitempty"`
}

// hostGoverningGroup mirrors the server's HostGoverningGroup. Name is a
// kind=host_group entry's host_group_limits name.
type hostGoverningGroup struct {
	IgnoredDeclaration *concurrencyIgnoredDeclaration `json:"ignored_declaration,omitempty"`
	Kind               string                         `json:"kind"`
	Name               string                         `json:"name,omitempty"`
	Group              string                         `json:"group"`
	Limit              int                            `json:"limit"`
	Source             string                         `json:"source"`
	DeclaringTokenID   string                         `json:"declaring_token_id,omitempty"`
}

// capacityGroup returns the kind=capacity entry. Unknown kinds are ignored.
func (g *hostGoverningLimits) capacityGroup() (hostGoverningGroup, bool) {
	if g == nil {
		return hostGoverningGroup{}, false
	}
	for _, e := range g.Groups {
		if e.Kind == governingGroupKindCapacity {
			return e, true
		}
	}
	return hostGoverningGroup{}, false
}

// hostGroups returns the kind=host_group entries in the server's order.
// Unknown kinds are ignored, as capacityGroup ignores them.
func (g *hostGoverningLimits) hostGroups() []hostGoverningGroup {
	if g == nil {
		return nil
	}
	var out []hostGoverningGroup
	for _, e := range g.Groups {
		if e.Kind == governingGroupKindHostGroup {
			out = append(out, e)
		}
	}
	return out
}

// hostCapacityGoverning reads the host's governing limits for label (""
// is the marker's unknown host).
func (c *apiClient) hostCapacityGoverning(ctx context.Context, label string) (*hostGoverningLimits, error) {
	if label == "" {
		label = unknownHostLabel
	}
	var out hostGoverningLimits
	if err := c.do(ctx, http.MethodGet, "/v0/host-dispatchers/"+url.PathEscape(label)+"/capacity", nil, &out); err != nil {
		return nil, err
	}
	if out.HostLabel != label {
		return nil, errors.New("governing read returned a different host_label")
	}
	return &out, nil
}

// Compare original keys before bounding text for display. A duplicate makes
// the evidence ambiguous even if only one of the entries looks usable.
func (e hostGoverningGroup) validFor(key string) bool {
	return e.Group == key && e.Limit >= hostdispatcher.MinDeclaredLimit && e.Limit <= hostdispatcher.MaxDeclaredLimit && strings.TrimSpace(hostdispatcher.BoundText(e.Source)) != ""
}

func (g *hostGoverningLimits) implementCeiling() *doctorImplementCeiling {
	if g.ImplementCeilingConfigured == nil {
		return nil
	}
	key := defaultGroupKeyFor(g.HostLabel)
	var entry hostGoverningGroup
	count := 0
	for _, e := range g.Groups {
		if e.Kind == governingGroupKindImplement {
			entry = e
			count++
		}
	}
	if !*g.ImplementCeilingConfigured {
		if count != 0 || g.HostImplementLimit != nil {
			return nil
		}
		out := &doctorImplementCeiling{Group: hostdispatcher.BoundText(key)}
		// A fresh drop clears the whole declaration, including implement.
		if g.Heartbeat == "fresh" && hostdispatcher.ValidDroppedDeclaration(g.DroppedDeclaration) {
			out.IgnoredDeclaration = &concurrencyIgnoredDeclaration{Reason: "dropped"}
		} else if g.Heartbeat == "stale" && g.IgnoredImplementLimit > 0 && g.IgnoredImplementLimit <= maxHostCapacity {
			out.IgnoredDeclaration = &concurrencyIgnoredDeclaration{Reason: "stale", Limit: g.IgnoredImplementLimit}
		}
		return out
	}
	if count != 1 || !entry.validFor(key) || (entry.Source != "declaration" && entry.Source != "fishhawkd_default") {
		return nil
	}
	if legacy := g.HostImplementLimit; legacy != nil && (entry.Source != "declaration" || *legacy != entry.Limit) {
		return nil
	}
	return &doctorImplementCeiling{Configured: true, Group: hostdispatcher.BoundText(entry.Group), Limit: entry.Limit, Source: entry.Source,
		IgnoredDeclaration: entry.ignored()}
}

// namedGroups keeps the bounded server order for comparisons, including
// names with unusable evidence. Only validated entries can power advice.
func (g *hostGoverningLimits) namedGroups() ([]string, []hostGroupGoverningView) {
	var names []string
	entries := make(map[string]hostGoverningGroup)
	for _, e := range g.hostGroups() {
		if !hostdispatcher.ValidHostGroupLimitKey(e.Name) {
			continue
		}
		if _, seen := entries[e.Name]; seen {
			entries[e.Name] = hostGoverningGroup{}
			continue
		}
		if len(names) == maxGoverningHostGroups {
			continue
		}
		names = append(names, e.Name)
		entries[e.Name] = e
	}
	var verified []hostGoverningGroup
	for _, name := range names {
		key := "host:" + g.HostLabel + ":" + name
		if name == governingHostGroupVerify {
			key = "local-verify:" + g.HostLabel
		}
		if e := entries[name]; e.validFor(key) {
			verified = append(verified, e)
		}
	}
	return names, governingHostGroupViews(verified)
}

func (e hostGoverningGroup) ignored() *concurrencyIgnoredDeclaration {
	d := e.IgnoredDeclaration
	if d == nil || e.Source == "declaration" {
		return nil
	}
	switch d.Reason {
	case "dropped":
		return &concurrencyIgnoredDeclaration{Reason: "dropped"}
	case "stale":
		if d.Limit >= 1 && d.Limit <= maxHostCapacity {
			return d
		}
	}
	return nil
}
