package mcpserver

import (
	"fmt"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// The marker's capacity_warning (#5615, ADR-094 A5): the host-dispatch 200
// and the 409 concurrency_slot_queued details carry it when this process sent
// a FISHHAWK_HOST_CAPACITY that differs from the capacity the server governs
// from. Every host-spawn verb surfaces it in warnings, and the host
// dispatcher logs it once per distinct triple and records it in status.json.

// hostCapacityWarning mirrors the server's capacity_warning
// (backend/internal/server/stage_concurrency.go hostCapacityWarning). Each
// json tag MUST byte-match the server or the field decodes to zero.
type hostCapacityWarning struct {
	RequestCapacity   int    `json:"request_capacity"`
	GoverningCapacity int    `json:"governing_capacity"`
	Source            string `json:"source"`
}

// source is the server's source string bounded with hostdispatcher.BoundText
// (control runes dropped, cut at MaxTextLen), the form every surface renders.
func (w *hostCapacityWarning) source() string {
	return hostdispatcher.BoundText(w.Source)
}

// note is the one warnings line the host-spawn verbs append. host is the
// label the request carried ("" is the server's unknown host). The only
// server-authored text is the source, bounded through source().
func (w *hostCapacityWarning) note(host string) string {
	if host == "" {
		host = unknownHostLabel
	}
	return fmt.Sprintf(
		"capacity_warning: this process sent capacity %d via %s, but the server admitted host:%s:capacity against %d (source %s, ADR-094 A5); "+
			"unset %s here or set it to %d and reconnect the MCP server. fishhawk_doctor's host_capacity rung shows the governing value",
		w.RequestCapacity, hostCapacityEnv, host, w.GoverningCapacity, w.source(), hostCapacityEnv, w.GoverningCapacity)
}

// appendCapacityWarning appends w's note to warnings; a nil w (no
// capacity_warning on the answer) returns warnings unchanged.
func appendCapacityWarning(warnings []string, w *hostCapacityWarning, host string) []string {
	if w == nil {
		return warnings
	}
	return append(warnings, w.note(host))
}

// capacityWarningHost is the host label this client's marker requests carry,
// the label a capacity_warning note names.
func (c *apiClient) capacityWarningHost() string {
	return c.hostLabelResolution().Label
}

// hostDispatchCapacityWarning is status.json's last_capacity_warning: the
// latest capacity_warning a capacity-evaluated marker answer carried, with
// the run and stage it came from. The server text is bounded.
type hostDispatchCapacityWarning struct {
	RequestCapacity   int       `json:"request_capacity"`
	GoverningCapacity int       `json:"governing_capacity"`
	Source            string    `json:"source"`
	RunID             string    `json:"run_id"`
	StageID           string    `json:"stage_id"`
	At                time.Time `json:"at"`
}

// noteCapacityWarning records o's capacity_warning in the status (R3). Only
// an answer where the server evaluated capacity (a grouped transitioned:true
// 200 or a queued 409) may change the record: a nil warning on such an
// answer clears it, and a warning sets it. Any other outcome (a
// transitioned:false no-op, an error, a refusal before the marker) leaves it
// unchanged. The record is also the log dedupe key: one line is logged only
// when the triple differs from the recorded one. The caller holds l.mu.
func (l *hostDispatchLoop) noteCapacityWarning(o hostDispatchOutcome) {
	if !o.CapacityEvaluated {
		return
	}
	w := o.CapacityWarning
	if w == nil {
		l.status.LastCapacityWarning = nil
		return
	}
	src := w.source()
	prev := l.status.LastCapacityWarning
	if prev == nil || prev.RequestCapacity != w.RequestCapacity || prev.GoverningCapacity != w.GoverningCapacity || prev.Source != src {
		l.logf("capacity_warning run=%s stage=%s request_capacity=%d governing_capacity=%d source=%s: unset %s for this process or set it to %d (ADR-094 A5)",
			o.RunID, o.StageID, w.RequestCapacity, w.GoverningCapacity, src, hostCapacityEnv, w.GoverningCapacity)
	}
	l.status.LastCapacityWarning = &hostDispatchCapacityWarning{
		RequestCapacity:   w.RequestCapacity,
		GoverningCapacity: w.GoverningCapacity,
		Source:            src,
		RunID:             o.RunID,
		StageID:           o.StageID,
		At:                l.now().UTC(),
	}
}
