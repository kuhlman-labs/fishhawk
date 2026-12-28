package server

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dberr"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// GET /v0/host-dispatchers/{host}/capacity (ADR-094 Amendment A5 item 3,
// #5615): the host's GOVERNING admission limits, computed through the SAME
// ladder the host-dispatch marker uses (readHostLimits), for the CALLER's
// exact account. The marker keys on the RUN's account, so a value read here
// is not a guarantee for runs in another account partition. Since ADR-094
// Amendment A6 (#5661) groups[] also carries every other host group's
// governing limit and source (kind host_group), and dropped_declaration may
// name host_group_limits or host_group_limits.<key>.

// Heartbeat states the read reports.
const (
	hostGoverningHeartbeatFresh         = "fresh"
	hostGoverningHeartbeatStale         = "stale"
	hostGoverningHeartbeatAbsent        = "absent"
	hostGoverningHeartbeatNotConfigured = "not_configured"
)

// The groups[] kinds. hostGoverningGroupKindCapacity is the host capacity
// group; hostGoverningGroupKindHostGroup is every other host group sized by
// ADR-094 A6 item 2 (verify, preview-target and any other declared or
// defaulted name), carrying its host_group_limits name. kind and source are
// open strings. The optional trailing implement entry is a host ceiling
// independent of any stage spec (ADR-154 D3).
const (
	hostGoverningGroupKindImplement = "implement"
	hostGoverningGroupKindCapacity  = "capacity"
	hostGoverningGroupKindHostGroup = "host_group"
)

// hostGoverningGroup is one governed host group. Name is the
// host_group_limits name of a kind=host_group entry (verify,
// preview-target, <n>); it is omitted on capacity and implement.
type hostGoverningGroup struct {
	IgnoredDeclaration *concurrencyIgnoredDeclaration `json:"ignored_declaration,omitempty"`
	Kind               string                         `json:"kind"`
	Name               string                         `json:"name,omitempty"`
	Group              string                         `json:"group"`
	Limit              int                            `json:"limit"`
	Source             string                         `json:"source"`
	DeclaringTokenID   string                         `json:"declaring_token_id,omitempty"`
}

// hostGoverningLimitsResponse is the read's 200 body (HostGoverningLimits).
type hostGoverningLimitsResponse struct {
	ImplementCeilingConfigured bool                 `json:"implement_ceiling_configured"`
	IgnoredImplementLimit      int                  `json:"ignored_implement_limit,omitempty"`
	HostLabel                  string               `json:"host_label"`
	Groups                     []hostGoverningGroup `json:"groups"`
	HostImplementLimit         *int                 `json:"host_implement_limit,omitempty"`
	Heartbeat                  string               `json:"heartbeat"`
	LastHeartbeatAt            *time.Time           `json:"last_heartbeat_at,omitempty"`
	DroppedDeclaration         string               `json:"dropped_declaration,omitempty"`
	DroppedDeclarationReason   string               `json:"dropped_declaration_reason,omitempty"`
}

// handleGetHostCapacity implements GET /v0/host-dispatchers/{host}/capacity.
//
// Read authorization is campaignAmendmentsReadable's ladder: the limits
// describe other runs' admission, so a run-bound mcp:run:<uuid> token is
// refused 403 run_token_forbidden; every other caller must clear
// scopeGateViewRead (read:audit) via requireWriteScope (401 anonymous, 403 a
// token without the scope); a cookie session passes. A host-dispatcher/<host>
// token never reaches here: the route is not in hostdispatcher.Routes(). The
// read writes no audit row.
func (s *Server) handleGetHostCapacity(w http.ResponseWriter, r *http.Request) {
	if isRunBoundSubject(IdentityFrom(r.Context()).Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not read a host's governing limits; they describe other runs' admission", nil)
		return
	}
	if !s.requireWriteScope(w, r, scopeGateViewRead) {
		return
	}
	host := r.PathValue("host")
	if !validHostLabel(host) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"host must be 1-253 characters of A-Z, a-z, 0-9, '.', '_' or '-'",
			map[string]any{"field": "host"})
		return
	}
	account := IdentityFrom(r.Context()).AccountID
	limits, read := s.readHostLimits(r.Context(), account, host)
	if read.err != nil {
		if dberr.IsUnavailable(read.err) {
			s.writeDBUnavailable(w, r)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"failed to read the host dispatcher heartbeat", map[string]any{internalCauseKey: read.err.Error()})
		return
	}
	s.writeJSON(w, r, http.StatusOK, hostGoverningLimitsBody(host, limits, read))
}

// hostGoverningLimitsBody renders a successful read. Pure so the shape is
// pinned without a repository.
func hostGoverningLimitsBody(host string, limits hostLimits, read hostLimitsRead) hostGoverningLimitsResponse {
	capGroup := hostGoverningGroup{
		Kind: hostGoverningGroupKindCapacity, Group: concurrency.CapacityGroupKey(host),
		Limit: limits.capacity, Source: limits.source,
	}
	capGroup.IgnoredDeclaration = toConcurrencyIgnoredDeclaration(limits.ignoredDeclaration(hostdispatcher.HostGroupLimitKeyCapacity))
	if limits.source == hostCapacitySourceDeclaration {
		capGroup.DeclaringTokenID = read.rec.TokenID
	}
	out := hostGoverningLimitsResponse{HostLabel: host, Groups: append([]hostGoverningGroup{capGroup}, hostGroupEntries(host, limits, read)...)}
	ceiling := limits.implementCeiling()
	out.ImplementCeilingConfigured = ceiling > 0
	ignored, previous := limits.ignoredDeclaration(hostdispatcher.HostGroupLimitKeyImplement)
	if out.ImplementCeilingConfigured {
		e := hostGoverningGroup{
			Kind: hostGoverningGroupKindImplement, Group: concurrency.DefaultGroupKey(host),
			Limit: ceiling, Source: limits.implementCeilingSource(),
			IgnoredDeclaration: toConcurrencyIgnoredDeclaration(ignored, previous),
		}
		if e.Source == hostCapacitySourceDeclaration {
			e.DeclaringTokenID = read.rec.TokenID
		}
		out.Groups = append(out.Groups, e)
	} else {
		// A stale value still matters when there is no positive group to carry it.
		out.IgnoredImplementLimit = previous
	}
	if limits.implementLimit > 0 {
		n := limits.implementLimit
		out.HostImplementLimit = &n
	}
	switch {
	case !read.configured:
		out.Heartbeat = hostGoverningHeartbeatNotConfigured
		return out
	case !read.found:
		out.Heartbeat = hostGoverningHeartbeatAbsent
		return out
	case read.fresh:
		out.Heartbeat = hostGoverningHeartbeatFresh
	default:
		out.Heartbeat = hostGoverningHeartbeatStale
	}
	at := read.rec.ReceivedAt.UTC()
	out.LastHeartbeatAt = &at
	if field, ok := renderableDroppedDeclaration(read.rec.DroppedDeclaration); ok {
		out.DroppedDeclaration = field
		out.DroppedDeclarationReason = droppedDeclarationReason(field, read.rec.DroppedDeclarationCause, at)
	}
	return out
}

// hostGroupEntries is groups[]'s kind=host_group entries (ADR-094 A6 item 5):
// verify (local-verify:<host>) and preview-target first, then every other
// name in the fresh declaration or the fishhawkd default, sorted. Each limit
// and source is limits.groupLimit, the marker's own ladder; a declaration
// entry carries the declaring heartbeat's token id. limits.declaredGroups is
// empty unless the exact-account row is fresh (readHostLimits), so a stale,
// absent or other-account row contributes no name and no declaration source.
func hostGroupEntries(host string, limits hostLimits, read hostLimitsRead) []hostGoverningGroup {
	names := []string{hostGroupNameVerify, concurrency.PreviewTargetGroupName}
	seen := map[string]bool{hostGroupNameVerify: true, concurrency.PreviewTargetGroupName: true}
	var extra []string
	for _, m := range []map[string]int{limits.declaredGroups, limits.defaultGroups} {
		for name := range m {
			if !seen[name] {
				seen[name] = true
				extra = append(extra, name)
			}
		}
	}
	sort.Strings(extra)
	names = append(names, extra...)
	out := make([]hostGoverningGroup, 0, len(names))
	for _, name := range names {
		key, err := concurrency.ScopedGroupKey(concurrency.ScopeHost, host, name)
		if err != nil {
			continue
		}
		limit, source := limits.groupLimit(name)
		e := hostGoverningGroup{Kind: hostGoverningGroupKindHostGroup, Name: name, Group: key, Limit: limit, Source: source}
		e.IgnoredDeclaration = toConcurrencyIgnoredDeclaration(limits.ignoredDeclaration(name))
		if source == hostCapacitySourceDeclaration {
			e.DeclaringTokenID = read.rec.TokenID
		}
		out = append(out, e)
	}
	return out
}

// renderableDroppedDeclaration re-validates a stored dropped_declaration
// before it is rendered, with the ECHO-SAFE grammar
// (hostdispatcher.ValidDroppedDeclaration), never ValidHostGroupLimitKey, so
// host_group_limits.capacity and host_group_limits.Verify render in full. A
// host_group_limits.<key> whose key is not echo-safe renders bare
// host_group_limits; any other value (a row written around ingest) is not
// rendered.
func renderableDroppedDeclaration(field string) (string, bool) {
	if hostdispatcher.ValidDroppedDeclaration(field) {
		return field, true
	}
	if strings.HasPrefix(field, hostdispatcher.DeclarationFieldHostGroupLimits+".") {
		return hostdispatcher.DeclarationFieldHostGroupLimits, true
	}
	return "", false
}

// droppedDeclarationReason is the server-authored sentence for a dropped
// declaration, built only from the re-validated field name, the closed
// stored cause, the receive time and the hostdispatcher constants (the row
// stores no offending value). It states the actual cause (approval condition
// F3). host_capacity and host_implement_limit always read as out of range,
// their only cause. A host_group_limits cause outside the closed set, or
// absent on a row written before the cause was recorded, reads as a generic
// invalid entry, so no stored cause text is ever echoed.
func droppedDeclarationReason(field string, cause hostdispatcher.DeclarationDropCause, receivedAt time.Time) string {
	if field == hostdispatcher.DeclarationFieldHostCapacity || field == hostdispatcher.DeclarationFieldHostImplementLimit {
		cause = hostdispatcher.DropCauseOutOfRange
	}
	var what string
	switch cause {
	case hostdispatcher.DropCauseOutOfRange:
		what = fmt.Sprintf("was outside %d..%d", hostdispatcher.MinDeclaredLimit, hostdispatcher.MaxDeclaredLimit)
	case hostdispatcher.DropCauseReservedKey:
		what = fmt.Sprintf("names a reserved key (%s and %s are declared by host_capacity and host_implement_limit)",
			hostdispatcher.HostGroupLimitKeyCapacity, hostdispatcher.HostGroupLimitKeyImplement)
	case hostdispatcher.DropCauseInvalidKey:
		what = "has an invalid key (a key matches ^[a-z0-9][a-z0-9._-]{0,62}$ exactly)"
	case hostdispatcher.DropCauseDuplicateKey:
		what = "has a duplicate key"
	case hostdispatcher.DropCauseTooManyEntries:
		what = fmt.Sprintf("held more than %d entries", hostdispatcher.MaxHostGroupLimits)
	default:
		what = fmt.Sprintf("was invalid (a reserved, invalid or duplicate key, a value outside %d..%d, or more than %d entries)",
			hostdispatcher.MinDeclaredLimit, hostdispatcher.MaxDeclaredLimit, hostdispatcher.MaxHostGroupLimits)
	}
	return fmt.Sprintf("%s in the last heartbeat (received %s) %s, so fishhawkd dropped the whole declaration (host_capacity, host_implement_limit and host_group_limits); no declared limit governs until a heartbeat declares a valid one",
		field, receivedAt.Format(time.RFC3339), what)
}
