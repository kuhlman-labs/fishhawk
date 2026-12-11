package server

// run_dispatch_hold_redact.go confines the dispatch-hold PROJECTION to the
// caller's visibility (E116.46 / #6198). The ancestry walk
// (walkRunDispatchHold) still reads every DecomposedFrom / ParentRunID
// ancestor and still applies the hold: redaction changes what a response
// SAYS about an inherited hold, never whether the run is held. Every render
// site passes the walked hold through forViewer with a visibility predicate;
// an INHERITED hold whose held run the caller could not GET directly (or
// whose held run is unknown) renders as exactly {"held":true,"inherited":true}.
// An own hold, and an inherited hold from a visible ancestor, render
// byte-for-byte as before.

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// redactedInheritedDispatchHold is the redacted shape of an inherited hold:
// held and inherited, and nothing that names the ancestor, its reason or its
// holder.
func redactedInheritedDispatchHold() *runDispatchHoldPayload {
	return &runDispatchHoldPayload{Inherited: true, redacted: true}
}

// MarshalJSON renders a redacted hold as exactly {"held":true,"inherited":true},
// whatever its other fields hold, and every other hold through the plain
// field tags, so the visible shape is unchanged.
func (h runDispatchHoldPayload) MarshalJSON() ([]byte, error) {
	if h.redacted {
		return json.Marshal(struct {
			Held      bool `json:"held"`
			Inherited bool `json:"inherited"`
		}{Held: true, Inherited: true})
	}
	type wire runDispatchHoldPayload
	return json.Marshal(wire(h))
}

// forViewer returns the hold as visible renders it: h itself when h is nil,
// is the run's own hold, or names a held run visible reports true for;
// otherwise the redacted inherited shape. It never returns nil for a non-nil
// hold, so redaction never drops the hold (fail closed: the caller still
// learns the run is held). A nil visible, or an unknown held run, redacts.
func (h *runDispatchHoldPayload) forViewer(visible func(*run.Run) bool) *runDispatchHoldPayload {
	if h == nil || !h.Inherited {
		return h
	}
	if h.heldRun != nil && visible != nil && visible(h.heldRun) {
		return h
	}
	return redactedInheritedDispatchHold()
}

// requestHoldViewer is the request's dispatch-hold visibility predicate: could
// this caller GET the run directly. It mirrors the run-read fences:
//
//   - A WATCH SEAT (watchseat.IsSubject) sees a run iff its account EXACTLY
//     equals the seat's (an untenanted run is not the seat's) and its
//     repository byte-equals the seat's, as fenceWatchRun and
//     watchComposer.accountVisible decide. A watch subject with no seat on
//     the context sees nothing (fail closed).
//   - Every other caller sees a run iff enforceAccount's ownership predicate
//     admits it (watchRowVisible: untenanted, or the caller's account) AND the
//     request's repository filter allows its repository (requireRunAccount
//     readAccess). The filter is resolved LAZILY, once per predicate, on the
//     first run that passes ownership, so a read that renders no inherited
//     hold pays no role lookup. A resolution or evaluation error reads hidden.
//
// A nil run is hidden. The predicate is safe for concurrent use. Build it once
// per request and reuse it across every hold the request renders.
func (s *Server) requestHoldViewer(ctx context.Context) func(*run.Run) bool {
	id := IdentityFrom(ctx)
	if watchseat.IsSubject(id.Subject) {
		seat, ok := watchSeatFrom(ctx)
		return func(r *run.Run) bool {
			if r == nil || !ok {
				return false
			}
			return r.AccountID == seat.AccountID && r.Repo == seat.Repository
		}
	}
	var (
		mu       sync.Mutex
		resolved bool
		filter   *repoFilter
		ferr     error
	)
	return func(r *run.Run) bool {
		if r == nil || !watchRowVisible(id.AccountID, r.AccountID) {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		if !resolved {
			filter, ferr = s.repoFilterFor(ctx)
			resolved = true
		}
		if ferr != nil {
			s.logHoldViewerFault(ctx, r, ferr)
			return false
		}
		ok, err := filter.allows(ctx, r.Repo)
		if err != nil {
			s.logHoldViewerFault(ctx, r, err)
			return false
		}
		return ok
	}
}

// logHoldViewerFault warn-logs a visibility fault that redacted an inherited
// hold, so a redacted render is diagnosable server-side.
func (s *Server) logHoldViewerFault(ctx context.Context, r *run.Run, err error) {
	if s.cfg.Logger == nil {
		return
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"dispatch hold: the held ancestor's visibility could not be resolved; rendering the inherited hold redacted",
		slog.String("held_run_id", r.ID.String()), slog.String("error", err.Error()))
}
