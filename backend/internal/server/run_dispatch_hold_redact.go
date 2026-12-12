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
//
// A hold it passes through (own, or inherited from a visible ancestor) then
// has its run ids projected through the optional viewer (the request's
// runLineageViewer, projectHoldLineage): the watch-set setter.delay_key
// (#6201 C1; outside a campaign the key is "lineage:<topmost ancestor run
// id>", so an OWN hold of a visible child can name a hidden root) and the
// operator-typed reason (D115 H1; an operator can name an ancestor run in
// it). An id is kept only when it is the held run's own id or the viewer
// admits it; otherwise it renders as "[redacted run]". A render site that
// passes no viewer keeps only the held run's own id (fail closed); every
// production render site passes the request's viewer (D108 R1). Only the
// "lineage:" delay_key form is projected; "campaign:<campaign id>" is
// verbatim.
func (h *runDispatchHoldPayload) forViewer(visible func(*run.Run) bool, viewers ...*runLineageViewer) *runDispatchHoldPayload {
	if h == nil {
		return h
	}
	var viewer *runLineageViewer
	if len(viewers) > 0 {
		viewer = viewers[0]
	}
	if !h.Inherited {
		return h.projectHoldLineage(viewer)
	}
	if h.heldRun != nil && visible != nil && visible(h.heldRun) {
		return h.projectHoldLineage(viewer)
	}
	return redactedInheritedDispatchHold()
}

// requestHoldViewer is the request's dispatch-hold visibility predicate:
// requestRunViewer with the dispatch-hold fault log line.
func (s *Server) requestHoldViewer(ctx context.Context) func(*run.Run) bool {
	return s.requestRunViewer(ctx, s.logHoldViewerFault)
}

// requestRunViewer is the request's DIRECT-GET predicate: could this caller
// GET the run directly (the watch-seat rule for seat callers). It drives both
// the dispatch-hold projection (requestHoldViewer, forViewer) and the lineage
// projection (runLineageViewer, #6201), so the two cannot drift; only the
// fault log line (onFault) differs per surface. It mirrors the run-read
// fences:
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
// per request and reuse it across every hold or link the request renders.
func (s *Server) requestRunViewer(ctx context.Context, onFault func(context.Context, *run.Run, error)) func(*run.Run) bool {
	pred := s.requestRunViewerErr(ctx, onFault)
	return func(r *run.Run) bool {
		ok, err := pred(r)
		return ok && err == nil
	}
}

// requestRunViewerErr is requestRunViewer reporting a visibility FAULT (a
// role-filter resolution error or a repository-visibility store error) as
// an error instead of collapsing it to hidden, so the lineage viewer can
// classify it unverifiable (E116.48 / #6201, D108 F2). onFault still sees
// every fault.
func (s *Server) requestRunViewerErr(ctx context.Context, onFault func(context.Context, *run.Run, error)) func(*run.Run) (bool, error) {
	id := IdentityFrom(ctx)
	if watchseat.IsSubject(id.Subject) {
		seat, ok := watchSeatFrom(ctx)
		return func(r *run.Run) (bool, error) {
			if r == nil || !ok {
				return false, nil
			}
			return r.AccountID == seat.AccountID && r.Repo == seat.Repository, nil
		}
	}
	var (
		mu       sync.Mutex
		resolved bool
		filter   *repoFilter
		ferr     error
	)
	return func(r *run.Run) (bool, error) {
		if r == nil || !watchRowVisible(id.AccountID, r.AccountID) {
			return false, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if !resolved {
			filter, ferr = s.repoFilterFor(ctx)
			resolved = true
		}
		if ferr != nil {
			onFault(ctx, r, ferr)
			return false, ferr
		}
		ok, err := filter.allows(ctx, r.Repo)
		if err != nil {
			onFault(ctx, r, err)
			return false, err
		}
		return ok, nil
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
