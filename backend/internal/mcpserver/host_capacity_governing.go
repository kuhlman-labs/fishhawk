package mcpserver

import (
	"context"
	"net/http"
	"net/url"
	"time"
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
	governingGroupKindCapacity  = "capacity"
	governingGroupKindHostGroup = "host_group"
)

// governingHostGroupVerify is local-verify:<label>'s host_group_limits name.
const governingHostGroupVerify = "verify"

// hostGoverningLimits mirrors the server's HostGoverningLimits.
type hostGoverningLimits struct {
	HostLabel                string               `json:"host_label"`
	Groups                   []hostGoverningGroup `json:"groups"`
	HostImplementLimit       *int                 `json:"host_implement_limit,omitempty"`
	Heartbeat                string               `json:"heartbeat"`
	LastHeartbeatAt          *time.Time           `json:"last_heartbeat_at,omitempty"`
	DroppedDeclaration       string               `json:"dropped_declaration,omitempty"`
	DroppedDeclarationReason string               `json:"dropped_declaration_reason,omitempty"`
}

// hostGoverningGroup mirrors the server's HostGoverningGroup. Name is a
// kind=host_group entry's host_group_limits name.
type hostGoverningGroup struct {
	Kind             string `json:"kind"`
	Name             string `json:"name,omitempty"`
	Group            string `json:"group"`
	Limit            int    `json:"limit"`
	Source           string `json:"source"`
	DeclaringTokenID string `json:"declaring_token_id,omitempty"`
}

// capacityGroup returns the kind=capacity entry. Unknown kinds (#5746's
// later groups) are ignored, so a newer server stays readable.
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
	return &out, nil
}
