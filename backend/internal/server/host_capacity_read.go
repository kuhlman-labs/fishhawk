package server

import (
	"fmt"
	"net/http"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dberr"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// GET /v0/host-dispatchers/{host}/capacity (ADR-094 Amendment A5 item 3,
// #5615): the host's GOVERNING admission limits, computed through the SAME
// ladder the host-dispatch marker uses (readHostLimits), for the CALLER's
// exact account. The marker keys on the RUN's account, so a value read here
// is not a guarantee for runs in another account partition.

// Heartbeat states the read reports.
const (
	hostGoverningHeartbeatFresh         = "fresh"
	hostGoverningHeartbeatStale         = "stale"
	hostGoverningHeartbeatAbsent        = "absent"
	hostGoverningHeartbeatNotConfigured = "not_configured"
)

// hostGoverningGroupKindCapacity is the groups[] kind of the host capacity
// group. kind and source are open strings so #5746 adds the implement and
// other host groups, and their sources, as new entries.
const hostGoverningGroupKindCapacity = "capacity"

// hostGoverningGroup is one governed host group.
type hostGoverningGroup struct {
	Kind             string `json:"kind"`
	Group            string `json:"group"`
	Limit            int    `json:"limit"`
	Source           string `json:"source"`
	DeclaringTokenID string `json:"declaring_token_id,omitempty"`
}

// hostGoverningLimitsResponse is the read's 200 body (HostGoverningLimits).
type hostGoverningLimitsResponse struct {
	HostLabel                string               `json:"host_label"`
	Groups                   []hostGoverningGroup `json:"groups"`
	HostImplementLimit       *int                 `json:"host_implement_limit,omitempty"`
	Heartbeat                string               `json:"heartbeat"`
	LastHeartbeatAt          *time.Time           `json:"last_heartbeat_at,omitempty"`
	DroppedDeclaration       string               `json:"dropped_declaration,omitempty"`
	DroppedDeclarationReason string               `json:"dropped_declaration_reason,omitempty"`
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
	if limits.source == hostCapacitySourceDeclaration {
		capGroup.DeclaringTokenID = read.rec.TokenID
	}
	out := hostGoverningLimitsResponse{HostLabel: host, Groups: []hostGoverningGroup{capGroup}}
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
	if field := read.rec.DroppedDeclaration; field == hostdispatcher.DeclarationFieldHostCapacity || field == hostdispatcher.DeclarationFieldHostImplementLimit {
		out.DroppedDeclaration = field
		out.DroppedDeclarationReason = droppedDeclarationReason(field, at)
	}
	return out
}

// droppedDeclarationReason is the server-authored sentence for a dropped
// declaration, built only from the closed field name, the receive time and
// the hostdispatcher limit constants (the row stores no out-of-range value).
func droppedDeclarationReason(field string, receivedAt time.Time) string {
	return fmt.Sprintf("%s in the last heartbeat (received %s) was outside %d..%d, so fishhawkd dropped the whole declaration (host_capacity and host_implement_limit); neither declared limit governs until a heartbeat declares in-range values",
		field, receivedAt.Format(time.RFC3339), hostdispatcher.MinDeclaredLimit, hostdispatcher.MaxDeclaredLimit)
}
