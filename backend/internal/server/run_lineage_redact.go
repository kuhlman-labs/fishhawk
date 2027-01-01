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
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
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
	s   *Server
	ctx context.Context
	// pred is the direct-GET predicate; a non-nil error is a visibility
	// FAULT (a store or role-filter error), which reads unverifiable.
	pred  func(*run.Run) (bool, error)
	probe func(uuid.UUID)

	mu   sync.Mutex
	memo map[uuid.UUID]lineageLoad
	// textLoads counts the memo-miss loads free text has spent
	// (lineageTextMaxLoads bounds them per response).
	textLoads int
	// limitLogged keeps the lookup-limit warning to one per response.
	limitLogged bool
	// hiddenText keeps projectRunIDs' answer per id, so that a failing
	// visibility check runs once per response and the text reads the same.
	hiddenText map[uuid.UUID]bool
}

// lineageVerdict is resolveLineage's answer for one lineage id.
type lineageVerdict int

const (
	// lineageVisible: the run loaded and the caller could GET it directly.
	lineageVisible lineageVerdict = iota
	// lineageHidden: the run loaded and the predicate rejects it.
	lineageHidden
	// lineageDeleted: the run does not exist (run.ErrNotFound); a deleted
	// link is a terminal, hidden link.
	lineageDeleted
	// lineageUnverifiable: the read failed (any error but ErrNotFound), the
	// visibility predicate faulted (a repository-visibility store or role
	// error, D108 F2), or the per-response text lookup bound was reached.
	// Fail closed.
	lineageUnverifiable
)

// lineageTextMaxIDs caps the distinct foreign uuids projectText resolves in
// ONE text; a text naming more redacts every foreign uuid unread.
// lineageTextMaxLoads caps the memo-miss loads free text spends per response
// (per viewer); past it an unmemoized id is unverifiable. Together they bound
// the GetRun work agent-supplied text (a scope-amendment reason) can induce.
const (
	lineageTextMaxIDs   = 8
	lineageTextMaxLoads = 32
)

// newRunLineageViewer builds the request's lineage viewer on
// requestRunViewer, with its own warn line for a visibility fault.
func (s *Server) newRunLineageViewer(ctx context.Context) *runLineageViewer {
	probe, _ := ctx.Value(lineageViewerProbeKey{}).(func(uuid.UUID))
	return &runLineageViewer{
		s:     s,
		ctx:   ctx,
		pred:  s.requestRunViewerErr(ctx, s.logLineageViewerFault),
		probe: probe,
		memo:  make(map[uuid.UUID]lineageLoad),

		hiddenText: make(map[uuid.UUID]bool),
	}
}

// newRunLineageViewerWith builds a lineage viewer on pred instead of
// requestRunViewer: a surface with its own row predicate (the watch
// composer's runRowVisible) decides lineage ids with the SAME predicate it
// decides rows with.
func (s *Server) newRunLineageViewerWith(ctx context.Context, pred func(*run.Run) (bool, error)) *runLineageViewer {
	v := s.newRunLineageViewer(ctx)
	v.pred = pred
	return v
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

// resolveLineage is THE lineage visibility helper (E116.48 / #6201, D108
// R2): every projection site (GET run links, hold setters, amendment text,
// the audit feeds' ancestor walk, lineage keys and prose) decides an id
// through it. One memoized load per distinct id per viewer.
func (v *runLineageViewer) resolveLineage(id uuid.UUID) lineageVerdict {
	r, err := v.load(id)
	switch {
	case err == nil && r != nil:
		ok, perr := v.pred(r)
		switch {
		case perr != nil:
			return lineageUnverifiable
		case ok:
			return lineageVisible
		default:
			return lineageHidden
		}
	case errors.Is(err, run.ErrNotFound):
		return lineageDeleted
	default:
		return lineageUnverifiable
	}
}

// resolveLineageText is resolveLineage for an id found in free text: a memo
// hit is free; a miss spends one of the response's lineageTextMaxLoads, and
// past that bound the id is unverifiable (fail closed).
func (v *runLineageViewer) resolveLineageText(id uuid.UUID) lineageVerdict {
	v.mu.Lock()
	_, hit := v.memo[id]
	if !hit {
		if v.textLoads >= lineageTextMaxLoads {
			if !v.limitLogged && v.s.cfg.Logger != nil {
				v.limitLogged = true
				v.s.cfg.Logger.LogAttrs(v.ctx, slog.LevelWarn,
					"run lineage: the text lookup limit was reached; the remaining ids read redacted",
					slog.Int("limit", lineageTextMaxLoads))
			}
			v.mu.Unlock()
			return lineageUnverifiable
		}
		v.textLoads++
	}
	v.mu.Unlock()
	return v.resolveLineage(id)
}

// admits reports whether the caller could GET run id directly: the run loads
// AND the predicate admits it. A missing or unreadable run is not admitted
// (fail closed).
func (v *runLineageViewer) admits(id uuid.UUID) bool {
	return v.resolveLineage(id) == lineageVisible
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
// is always kept and is never looked up. The work is BOUNDED (D108 R3): a
// text naming more than lineageTextMaxIDs distinct foreign ids, and a text
// any of whose foreign ids is unverifiable (a read error, or the response's
// lineageTextMaxLoads spent), redacts EVERY foreign id, so a partial store
// failure never leaves one foreign id standing beside an unreadable one.
func (v *runLineageViewer) projectText(text string, self uuid.UUID) string {
	out, _ := v.projectTextChanged(text, self)
	return out
}

// projectTextChanged is projectText reporting whether anything changed.
func (v *runLineageViewer) projectTextChanged(text string, self uuid.UUID) (string, bool) {
	if text == "" || !runIDPattern.MatchString(text) {
		return text, false
	}
	var foreign []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, m := range runIDPattern.FindAllString(text, -1) {
		if id, err := uuid.Parse(m); err == nil && id != self && !seen[id] {
			seen[id] = true
			foreign = append(foreign, id)
		}
	}
	if len(foreign) == 0 {
		return text, false
	}
	keep := map[uuid.UUID]bool{}
	if len(foreign) <= lineageTextMaxIDs {
		for _, id := range foreign {
			verdict := v.resolveLineageText(id)
			if verdict == lineageUnverifiable {
				keep = map[uuid.UUID]bool{}
				break
			}
			keep[id] = verdict == lineageVisible
		}
	}
	changed := false
	out := runIDPattern.ReplaceAllStringFunc(text, func(m string) string {
		id, err := uuid.Parse(m)
		if err == nil && (id == self || keep[id]) {
			return m
		}
		changed = true
		return redactedRunToken
	})
	return out, changed
}

// projectRunIDs is projectText for text in which people need the other ids: a
// review point or an agent's question names stages and other review points. An
// id is replaced only when a run with it exists and the viewer rejects it, or
// when that can't be decided (a read error, or lineageTextMaxLoads spent). An
// id with no run is kept. That rests on two things: the product never deletes a
// run (one with audit entries can't be, audit_entries.run_id is ON DELETE
// RESTRICT), and GetRun sees the runs of every account. The second needs a
// database role that bypasses the row-level security of runs: under any other
// role a hidden run would read as missing here, and its id would stay. Only the
// usual form of an id, with hyphens, is recognized, also where it overlaps
// another one. A nil viewer returns the text as it is.
func (v *runLineageViewer) projectRunIDs(text string, self uuid.UUID) string {
	if v == nil || !runIDPattern.MatchString(text) {
		return text
	}
	var out strings.Builder
	shown := 0 // text[:shown] is in out, or hidden
	for at := 0; ; {
		m := runIDPattern.FindStringIndex(text[at:])
		if m == nil {
			out.WriteString(text[shown:])
			return out.String()
		}
		start, end := at+m[0], at+m[1]
		// The last digits of one id can be the first of the next.
		at = start + 1
		if id, err := uuid.Parse(text[start:end]); err != nil || id == self || !v.hidesInText(id) {
			continue
		}
		if start >= shown {
			out.WriteString(text[shown:start])
			out.WriteString(redactedRunToken)
		}
		shown = end
	}
}

// hidesInText reports whether projectRunIDs replaces id, with one answer for the
// whole response.
func (v *runLineageViewer) hidesInText(id uuid.UUID) bool {
	v.mu.Lock()
	hides, known := v.hiddenText[id]
	v.mu.Unlock()
	if known {
		return hides
	}
	verdict := v.resolveLineageText(id)
	hides = verdict != lineageVisible && verdict != lineageDeleted
	v.mu.Lock()
	defer v.mu.Unlock()
	v.hiddenText[id] = hides
	return hides
}

// projectConcerns returns copies of rows with their free text through
// projectRunIDs, for a read that shortens the text before showing it. What that
// read leaves out costs no lookup: the settled rows with openOnly, and the
// tradeoff cost without tradeoff.
func (v *runLineageViewer) projectConcerns(self uuid.UUID, rows []*concern.Concern, openOnly, tradeoff bool) []*concern.Concern {
	out := make([]*concern.Concern, len(rows))
	for i, c := range rows {
		if openOnly && !c.State.IsOpen() {
			out[i] = c
			continue
		}
		p := *c
		for _, t := range []*string{&p.Severity, &p.Category, &p.Note} {
			*t = v.projectRunIDs(*t, self)
		}
		if tradeoff {
			p.TradeoffCost = v.projectRunIDs(p.TradeoffCost, self)
		}
		out[i] = &p
	}
	return out
}

// projectWaiveProposal projects a proposal's agent-written text in place, and
// the severity and category of its review point.
func (v *runLineageViewer) projectWaiveProposal(p *waiveProposalView, self uuid.UUID) {
	if p == nil {
		return
	}
	for _, t := range []*string{&p.Severity, &p.Category, &p.Reason, &p.Evidence, &p.TradeoffCost} {
		*t = v.projectRunIDs(*t, self)
	}
}

// projectGateView projects resp's review points in place: every string that a
// reviewer, an agent or an operator writes, also the short ones such as the
// category, whose values nothing restricts. The open points come first, and
// each one's own text before the history and the proposals of any.
func (v *runLineageViewer) projectGateView(resp *gateViewResponse) {
	do := func(texts ...*string) {
		for _, t := range texts {
			*t = v.projectRunIDs(*t, resp.RunID)
		}
	}
	for i := range resp.Open {
		c := &resp.Open[i]
		do(&c.Severity, &c.SeverityClampedFrom, &c.Category, &c.Note, &c.NewEvidence, &c.SettledRef, &c.StateReason, &c.TradeoffCost)
	}
	for i := range resp.Open {
		c := &resp.Open[i]
		for j := range c.Fixups {
			do(&c.Fixups[j].Reason)
		}
		for j := range c.Resolutions {
			do(&c.Resolutions[j].Resolution, &c.Resolutions[j].Note)
		}
		for j := range c.Disputes {
			do(&c.Disputes[j].VetoReason, &c.Disputes[j].Resolution, &c.Disputes[j].Note)
		}
	}
	for i := range resp.Open {
		v.projectWaiveProposal(resp.Open[i].WaiveProposal, resp.RunID)
	}
	for i := range resp.Settled {
		c := &resp.Settled[i]
		do(&c.Severity, &c.SeverityClampedFrom, &c.Category, &c.Note, &c.NewEvidence, &c.SettledRef, &c.StateReason, &c.TradeoffCost)
	}
	for i := range resp.SuppressedRelitigations {
		c := &resp.SuppressedRelitigations[i]
		do(&c.SettledRef, &c.Severity, &c.Category, &c.Note)
	}
}

// projectConsults projects the consults' text in place and cuts it. Nothing else
// of the gate view is looked up after them.
func (v *runLineageViewer) projectConsults(consults []gateViewConsult, self uuid.UUID) {
	for i := range consults {
		c := &consults[i]
		c.Question = gateViewExcerpt(v.projectRunIDs(c.Question, self))
		c.AnswerSummary = gateViewExcerpt(v.projectRunIDs(c.AnswerSummary, self))
		for j := range c.CitedEntryRefs {
			c.CitedEntryRefs[j] = v.projectRunIDs(c.CitedEntryRefs[j], self)
		}
	}
}

// projectAttentionPoints projects the reviewers' text of every item, before what
// agents wrote in any of them. A second call costs no lookup.
func (v *runLineageViewer) projectAttentionPoints(items []attentionItem) {
	for i := range items {
		self, err := uuid.Parse(items[i].RunID)
		if err != nil {
			continue
		}
		c := &items[i].Context
		for _, t := range []*string{&c.Severity, &c.Category, &c.Note, &c.NewEvidence, &c.ConfirmationNote} {
			*t = v.projectRunIDs(*t, self)
		}
		for j := range c.DisputeReasons {
			c.DisputeReasons[j] = v.projectRunIDs(c.DisputeReasons[j], self)
		}
	}
}

// projectAttention projects the other free text of a run's attention item in place.
// A question's id stays, because the answer is matched by it.
func (v *runLineageViewer) projectAttention(it *attentionItem) {
	self, err := uuid.Parse(it.RunID)
	if err != nil {
		return
	}
	c := &it.Context
	for i := range c.FailedCriteria {
		c.FailedCriteria[i].Path = v.projectRunIDs(c.FailedCriteria[i].Path, self)
	}
	c.Reason = v.projectRunIDs(c.Reason, self)
	for i := range c.Questions {
		q := &c.Questions[i]
		for _, t := range []*string{&q.Question, &q.RecommendedDefault} {
			*t = v.projectRunIDs(*t, self)
		}
	}
	// The literal can come from an operator's approval. The list is the stage
	// row's own, so it is copied.
	c.UnsatisfiedAssertions = slices.Clone(c.UnsatisfiedAssertions)
	for i := range c.UnsatisfiedAssertions {
		a := &c.UnsatisfiedAssertions[i]
		a.Literal = v.projectRunIDs(a.Literal, self)
	}
	v.projectWaiveProposal(c.WaiveProposal, self)
}

// projectDelegation projects the reasons of unmet conditions in place: one of
// them quotes the severity of the open review point.
func (v *runLineageViewer) projectDelegation(p *runDelegationPayload, self uuid.UUID) {
	if p == nil {
		return
	}
	for i := range p.Actions {
		p.Actions[i].UnmetReason = v.projectRunIDs(p.Actions[i].UnmetReason, self)
	}
}

// projectCaptainRequest returns l with the raiser's text through
// projectRunIDs. It copies the request, whose stored text stays. The references
// in blocks, retire_when and supersedes stay: those to runs, campaigns and
// requests were checked against the request's own repository, and the others are
// numbers. Only a session is shown the topic and the detail; for another caller
// they are left out.
func (v *runLineageViewer) projectCaptainRequest(l captainrequest.Listed, session bool) captainrequest.Listed {
	if l.Request == nil {
		return l
	}
	req := *l.Request
	p := &req.Raised
	p.Options = slices.Clone(p.Options)
	if !session {
		p.Topic, p.Detail = "", ""
	}
	texts := []*string{&p.Question, &p.Step, &p.Command, &p.SeatLabel}
	for i := range p.Options {
		texts = append(texts, &p.Options[i].Label)
	}
	texts = append(texts, &p.Topic, &p.Detail)
	for _, t := range texts {
		*t = v.projectRunIDs(*t, uuid.Nil)
	}
	l.Request = &req
	return l
}

// runResponseForViewer renders r through a fresh per-request viewer: the
// single-run write echoes (create, cancel, recover, redrive, revive,
// campaign start-item).
func (s *Server) runResponseForViewer(ctx context.Context, r *run.Run) runResponse {
	return s.newRunLineageViewer(ctx).response(r)
}

// projectHoldSetter returns h with a watch-set setter's delay_key projected
// through admits: ONLY a "lineage:<run id>" key is projected, and its id is
// kept when it is the held run's own or admits(that id); otherwise it is
// replaced by redactedRunToken. A "campaign:<id>" key (and any other form)
// renders verbatim with no lookup. It copies before it changes, so a walked
// hold is never mutated, and leaves a nil, redacted or setter-less hold as
// is. A nil admits redacts every id but the held run's own (fail closed);
// every render site passes the request viewer's admits, so a visible root
// reads the same on every surface.
func (h *runDispatchHoldPayload) projectHoldSetter(admits func(uuid.UUID) bool) *runDispatchHoldPayload {
	if h == nil || h.redacted || h.Setter == nil || h.Setter.DelayKey == "" {
		return h
	}
	key := h.Setter.DelayKey
	// holdDelayKeyLineagePrefix names a RUN (the lineage root); the
	// "campaign:<campaign id>" form names a campaign (D108 R1).
	if !strings.HasPrefix(key, holdDelayKeyLineagePrefix) {
		return h
	}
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

// projectHoldLineage projects every run id a passed-through hold carries
// (D108 R1, D115 H1): the watch-set setter.delay_key (projectHoldSetter, on
// v's admits) and the operator-typed reason (v's projectText, keyed to the
// held run's own id, the rule GET scope-amendments applies to amendment
// reasons). A nil v keeps only the held run's own id in either (fail
// closed). It copies before it changes, so a walked hold is never mutated,
// and leaves a nil or redacted hold as is.
func (h *runDispatchHoldPayload) projectHoldLineage(v *runLineageViewer) *runDispatchHoldPayload {
	if h == nil || h.redacted {
		return h
	}
	var admits func(uuid.UUID) bool
	if v != nil {
		admits = v.admits
	}
	out := h.projectHoldSetter(admits)
	self := uuid.Nil
	if h.heldRun != nil {
		self = h.heldRun.ID
	} else if id, err := uuid.Parse(h.HeldRunID); err == nil {
		self = id
	}
	reason := h.Reason
	if v != nil {
		reason = v.projectText(reason, self)
	} else {
		reason = runIDPattern.ReplaceAllStringFunc(reason, func(m string) string {
			if id, err := uuid.Parse(m); err == nil && id == self {
				return m
			}
			return redactedRunToken
		})
	}
	if reason == out.Reason {
		return out
	}
	if out == h {
		cp := *h
		out = &cp
	}
	out.Reason = reason
	return out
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
