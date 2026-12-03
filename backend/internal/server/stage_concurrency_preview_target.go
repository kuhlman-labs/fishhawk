package server

import (
	"context"
	"net/netip"
	"slices"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// acceptanceHoldsPreviewTarget reports whether a host-dispatched acceptance
// stage of runRow takes the host preview-target group by default (ADR-094
// Amendment A8 item 2): it does unless the stage opted into a per-stage
// environment (ADR-115, target.stage_environment), or its served egress
// target list is non-empty and names no host-local entry.
//
// The classifier reads exactly what the server serves the runner: the opt-in
// that builds the prompt response's acceptance_stage_environment and the list
// that builds its egress_target_hosts. Both select the workflow's FIRST
// acceptance stage, as execution does, so an absent or unparseable spec, an
// unknown workflow id or a workflow with no acceptance stage yields no opt-in
// and no list, which classifies local (the stage errs toward the group). No
// provisioner, target.provisioner or deployment input is read (A8 item 3).
func (s *Server) acceptanceHoldsPreviewTarget(ctx context.Context, runRow *run.Run) bool {
	optedIn := acceptanceStageEnvironmentFromSpec(runRow)
	return !optedIn && servedTargetsHostLocal(s.resolveAcceptanceEgressTargetHosts(ctx, runRow))
}

// servedTargetsHostLocal reports whether a served egress target list
// addresses the dispatching host (ADR-094 A8 item 2): an empty list (no
// declared target, or a failed stage selection) does, and so does a list
// holding at least one host-local entry, wherever it sits.
func servedTargetsHostLocal(hosts []string) bool {
	return len(hosts) == 0 || slices.ContainsFunc(hosts, isHostLocalTarget)
}

// isHostLocalTarget reports whether one egress target entry (host, host:port,
// a bare IPv6 literal or a bracketed [v6]:port) names the dispatching host
// (ADR-094 A8 item 2). The entry is trimmed and lower-cased, its port and
// brackets are split off and one terminal dot is removed. An IP literal is
// unmapped and is local when it is loopback (127.0.0.0/8, ::1) or unspecified
// (0.0.0.0, ::). A name is local when it is localhost or under .localhost, one
// of the container host aliases host.docker.internal,
// host.containers.internal and gateway.docker.internal, or a non-IP name whose
// final label starts with a digit: the resolver's shorthand forms of a
// loopback address (127.1, 0x7f.0.0.1, 2130706433), which netip rejects. An
// entry that normalizes to an empty host is local, erring toward the group.
//
// Residuals: a LAN address or a DNS alias of the host is classified off-host.
// A stage targeting one declares {group: preview-target, scope: host} to
// serialize on the host's shared target (ADR-115 A3.2).
func isHostLocalTarget(entry string) bool {
	h := strings.ToLower(strings.TrimSpace(entry))
	if strings.HasPrefix(h, "[") {
		h = h[1:]
		if i := strings.IndexByte(h, ']'); i >= 0 {
			h = h[:i]
		}
	} else if strings.Count(h, ":") == 1 {
		h, _, _ = strings.Cut(h, ":")
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return true
	}
	if a, err := netip.ParseAddr(h); err == nil {
		a = a.Unmap()
		return a.IsLoopback() || a.IsUnspecified()
	}
	switch h {
	case "localhost", "host.docker.internal", "host.containers.internal", "gateway.docker.internal":
		return true
	}
	if strings.HasSuffix(h, ".localhost") {
		return true
	}
	last := h[strings.LastIndexByte(h, '.')+1:]
	return last != "" && last[0] >= '0' && last[0] <= '9'
}
