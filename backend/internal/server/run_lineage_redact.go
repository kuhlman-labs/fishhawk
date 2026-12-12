package server

// run_lineage_redact.go confines the run's LINEAGE fields to the caller's
// visibility (E116.48 / #6201). A run's parent_run_id and decomposed_from are
// SERIALIZED ONLY WHEN the request's direct-GET predicate (requestRunViewer:
// could this caller GET the target run directly) admits the target run. A
// link whose target the predicate rejects, whose target is missing, or whose
// visibility could not be decided is omitted and flagged with the matching
// *_redacted boolean, and the fields derived from the decomposition parent
// (slice_depends_on, lineage_complete) are withheld with it. Every server
// side decision keeps reading the stored row: the projection changes what a
// response SAYS about lineage, never dispatch, hold inheritance or any walk.
//
// toRunResponse is called from exactly one function, runLineageViewer.response
// (TestRunLineageRedaction_EveryRunResponseProjected pins it), so a new run
// render site cannot skip the projection.

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// redactedRunToken replaces a run id the viewer does not admit inside free
// text (a scope-amendment reason, a watch-set delay_key).
const redactedRunToken = "[redacted run]"

// runIDPattern matches a canonical UUID substring in either case.
var runIDPattern = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// lineageViewerProbeKey carries an optional test probe on the request
// context: a func(uuid.UUID) the viewer calls once per id it actually LOADS
// (a memo miss). It lets a test observe which ids the projection consulted
// (the self-bound override arm asserts the read run's own id is never
// looked up). Absent in production.
type lineageViewerProbeKey struct{}

// withLineageViewerProbe returns ctx carrying probe (tests only).
func withLineageViewerProbe(ctx context.Context, probe func(uuid.UUID)) context.Context {
	return context.WithValue(ctx, lineageViewerProbeKey{}, probe)
}

// lineageLoad is one memoized viewer lookup: the run, or the error that
// made it unreadable (run.ErrNotFound included).
type lineageLoad struct {
	r   *run.Run
	err error
}

// runLineageViewer is ONE request's lineage projection: the request's
// direct-GET predicate plus a memo of the target runs it loaded, so a
// response pays at most one RunRepo.GetRun per distinct id. Build it once per
// request (newRunLineageViewer) and reuse it across every row the request
// renders. Safe for concurrent use.
type runLineageViewer struct {
	s     *Server
	ctx   context.Context
	pred  func(*run.Run) bool
	probe func(uuid.UUID)

	mu   sync.Mutex
	memo map[uuid.UUID]lineageLoad
}

// newRunLineageViewer builds the request's lineage viewer on
// requestRunViewer, with its own warn line for a visibility fault.
func (s *Server) newRunLineageViewer(ctx context.Context) *runLineageViewer {
	probe, _ := ctx.Value(lineageViewerProbeKey{}).(func(uuid.UUID))
	return &runLineageViewer{
		s:     s,
		ctx:   ctx,
		pred:  s.requestRunViewer(ctx, s.logLineageViewerFault),
		probe: probe,
		memo:  make(map[uuid.UUID]lineageLoad),
	}
}

// seed pre-fills the memo with rows the request already loaded (a list
// page), so a link to an on-page row costs no read. A seeded row is NOT
// thereby visible: admits still asks the predicate.
func (v *runLineageViewer) seed(rows []*run.Run) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, r := range rows {
		if r != nil {
			v.memo[r.ID] = lineageLoad{r: r}
		}
	}
}

// load reads id once per request; a missing run and any read error memoize
// as unreadable.
func (v *runLineageViewer) load(id uuid.UUID) (*run.Run, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if l, ok := v.memo[id]; ok {
		return l.r, l.err
	}
	if v.probe != nil {
		v.probe(id)
	}
	var l lineageLoad
	if v.s.cfg.RunRepo == nil {
		l.err = errLineageRunRepoUnconfigured
	} else {
		l.r, l.err = v.s.cfg.RunRepo.GetRun(v.ctx, id)
		if l.err != nil {
			l.r = nil
			v.s.logLineageViewerFault(v.ctx, &run.Run{ID: id}, l.err)
		}
	}
	v.memo[id] = l
	return l.r, l.err
}

// admits reports whether the caller could GET run id directly: the run loads
// AND the predicate admits it. A missing or unreadable run is not admitted
// (fail closed).
func (v *runLineageViewer) admits(id uuid.UUID) bool {
	r, err := v.load(id)
	if err != nil || r == nil {
		return false
	}
	return v.pred(r)
}

// project redacts resp's lineage links in place: each non-nil link is
// serialized only when admits(target); otherwise the id is cleared and the
// matching *_redacted flag set. A redacted decomposed_from also withholds the
// fields derived from that parent (slice_depends_on, lineage_complete).
func (v *runLineageViewer) project(resp *runResponse) {
	if resp.ParentRunID != nil && !v.admits(*resp.ParentRunID) {
		resp.ParentRunID = nil
		resp.ParentRunIDRedacted = true
	}
	if resp.DecomposedFrom != nil && !v.admits(*resp.DecomposedFrom) {
		resp.DecomposedFrom = nil
		resp.DecomposedFromRedacted = true
	}
	if resp.DecomposedFromRedacted {
		resp.SliceDependsOn = nil
		resp.LineageComplete = nil
	}
}

// response renders r through the projection. It is the ONLY caller of
// toRunResponse.
func (v *runLineageViewer) response(r *run.Run) runResponse {
	resp := toRunResponse(r)
	v.project(&resp)
	return resp
}

// projectText replaces every UUID substring of text (either case) that the
// viewer does not admit with redactedRunToken. self (the read run's own id)
// is always kept and is never looked up. A viewer error redacts (fail
// closed).
func (v *runLineageViewer) projectText(text string, self uuid.UUID) string {
	if text == "" || !runIDPattern.MatchString(text) {
		return text
	}
	return runIDPattern.ReplaceAllStringFunc(text, func(m string) string {
		id, err := uuid.Parse(m)
		if err != nil {
			return redactedRunToken
		}
		if id == self || v.admits(id) {
			return m
		}
		return redactedRunToken
	})
}

// runResponseForViewer renders r through a fresh per-request viewer: the
// single-run write echoes (create, cancel, recover, redrive, revive,
// campaign start-item).
func (s *Server) runResponseForViewer(ctx context.Context, r *run.Run) runResponse {
	return s.newRunLineageViewer(ctx).response(r)
}

// projectHoldSetter returns h with a watch-set setter's delay_key projected
// through admits: a "lineage:<run id>" key naming a run other than the held
// run is kept only when admits(that id); otherwise the id is replaced by
// redactedRunToken. It copies before it changes, so a walked hold is never
// mutated, and leaves a nil, redacted or setter-less hold as is. A nil
// admits redacts every id but the held run's own (fail closed).
func (h *runDispatchHoldPayload) projectHoldSetter(admits func(uuid.UUID) bool) *runDispatchHoldPayload {
	if h == nil || h.redacted || h.Setter == nil || h.Setter.DelayKey == "" {
		return h
	}
	key := h.Setter.DelayKey
	projected := runIDPattern.ReplaceAllStringFunc(key, func(m string) string {
		id, err := uuid.Parse(m)
		if err != nil {
			return redactedRunToken
		}
		if h.heldRun != nil && id == h.heldRun.ID {
			return m
		}
		if admits != nil && admits(id) {
			return m
		}
		return redactedRunToken
	})
	if projected == key {
		return h
	}
	cp := *h
	setter := *h.Setter
	setter.DelayKey = projected
	cp.Setter = &setter
	return &cp
}

// errLineageRunRepoUnconfigured makes a viewer with no run repository read
// every target as unreadable.
var errLineageRunRepoUnconfigured = lineageViewerError("run repository unconfigured")

type lineageViewerError string

func (e lineageViewerError) Error() string { return string(e) }

// logLineageViewerFault warn-logs a lineage target whose visibility could not
// be resolved (a read error, or a role-filter fault), naming only the target
// run id and the error, never the target's fields.
func (s *Server) logLineageViewerFault(ctx context.Context, r *run.Run, err error) {
	if s.cfg.Logger == nil || r == nil {
		return
	}
	if errors.Is(err, run.ErrNotFound) {
		return
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"run lineage: the linked run's visibility could not be resolved; rendering the link redacted",
		slog.String("linked_run_id", r.ID.String()), slog.String("error", err.Error()))
}
