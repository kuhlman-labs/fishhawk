package adrclause

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Only the sealed snapshot supplies these independent offline facts.
type rulingInventory struct {
	Bodies     []bodyObservation
	Placements []placementProof
	Captains   []captainHistory
	Grants     []grantHistory
	Claims     []claimFact
	Questions  []questionEvidence
}

// Issue is already bound to Repo at At, or Gaps explains why it isn't.
type rulingInput struct {
	Issue     string
	Repo      Repository
	At        time.Time
	Inventory rulingInventory
	Gaps      []string
}

// RulingCitation identifies an issue-body occurrence, separately from any
// ADR citation. Start and End delimit the original half-open byte range.
type RulingCitation struct {
	rulingPassage
	Issue, Revision, Event string
	Decision, Date, Option string
	Actor                  forgeUser
	At                     time.Time
	Basis                  string
	Grant                  *Citation
	Restrictions           []Citation
}

// RulingClaim keeps stated limits, applicability and effect distinct.
// An in-scope claim can still lose to a governing ADR or remain disputed.
type RulingClaim struct {
	Passage            rulingPassage
	BlockScope, Scope  scopeFact
	Question, Answer   string
	InScope, Effective bool
	ADRs               []Citation
	Peers              []RulingCitation
	Markers
}

// Ruling is one verified occurrence or a request to verify the current
// placement. Its markers summarize local causes only, never rule coverage.
type Ruling struct {
	Path, Issue, Decision string
	Citation              *RulingCitation
	VerifyPlacement       bool
	Claims                []RulingClaim
	Markers
}

type rulingOccurrence struct {
	decision string
	pin      pinnedPlacement
	Markers
}

// Reconcile current versions before considering decisions. A disagreement
// about last change affects only that occurrence, unlike rival body bytes.
func currentRulingBody(in rulingInput) ([]rulingOccurrence, Markers) {
	var gaps Markers
	for _, reason := range in.Gaps {
		gaps.gap(reason, in.Issue)
	}
	if gaps.blocked() {
		return nil, gaps
	}
	var body bodyObservation
	events := map[rulingPassage]string{}
	disputed := map[rulingPassage]bool{}
	missing := "missing_body"
	for _, b := range in.Inventory.Bodies {
		if b.Issue != in.Issue || b.Repo != in.Repo {
			continue
		}
		if !b.Verified {
			missing = "unverified_body"
			continue
		}
		if !b.Complete {
			gaps.gap("incomplete_body", in.Issue)
			continue
		}
		if body.Verified && (body.Revision != b.Revision || body.Body != b.Body) {
			gaps.gap("body_mismatch", in.Issue)
		}
		body = b
		for block, event := range b.LastChange {
			if prior, ok := events[block]; ok && prior != event {
				disputed[block] = true
			}
			events[block] = event
		}
	}
	if gaps.blocked() {
		return nil, gaps
	}
	if !body.Verified {
		gaps.gap(missing, in.Issue)
		return nil, gaps
	}
	body.LastChange = events
	blocks := scanRulingBlocks(body.Body)
	slices.SortFunc(blocks, func(a, b rulingBlock) int { return cmp.Compare(a.Start, b.Start) })
	var all []rulingOccurrence
	for _, block := range blocks {
		o := rulingOccurrence{decision: block.Decision}
		if disputed[block.rulingPassage] {
			o.gap("event_mismatch", block.Decision)
		} else {
			o.reconcile(body, block, in)
		}
		all = append(all, o)
	}
	return all, gaps
}

// Compare attestations by occurrence, independently of whether each
// delivery can by itself pin the placement. In particular, a complete
// inventory that excludes the heading's option is evidence of a dispute.
func (o *rulingOccurrence) reconcile(body bodyObservation, block rulingBlock, in rulingInput) {
	var rejected Markers
	var choice *rulingChoice
	var event *placementEvent
	observed := body.LastChange[block.rulingPassage]
	histories := map[string][]map[string]int{}
	var fragments []placementEdit
	var candidate pinnedPlacement
	for _, p := range in.Inventory.Placements {
		if p.Passage.Start != block.Start {
			continue
		}
		p.Event.At = p.Event.At.Round(0).UTC()
		pin, reason := pinPlacement(body, p, in.At)
		if reason != "" {
			rejected.gap(reason, block.Decision)
		} else {
			candidate = pin
		}
		if !p.Verified || p.Repo != body.Repo || p.Issue != body.Issue || p.Revision != body.Revision ||
			p.Passage != block.rulingPassage || strings.TrimSpace(observed) == "" || p.Event.ID != observed {
			continue
		}
		if event != nil && (event.Revision != p.Event.Revision || event.Actor != p.Event.Actor ||
			event.TimeProven && p.Event.TimeProven && event.At != p.Event.At) {
			o.gap("attribution_mismatch", block.Decision)
		}
		if event == nil || p.Event.TimeProven {
			event = &p.Event
		}
		// Continuity can be established independently of a choice or
		// author. Never extend a chain with another delivery's edits.
		if continuity := p.continuity(); continuity == "" {
			origin := p.Event.Revision
			positions := map[string]int{origin: 0}
			for i, edit := range p.Edits {
				positions[edit.To] = i + 1
			}
			histories[origin] = append(histories[origin], positions)
		} else {
			// A broken prefix does not invalidate later attestations.
			fragments = append(fragments, p.Edits...)
			if continuity == "placement_changed" {
				rejected.gap(continuity, block.Decision)
			}
		}
		if p.Choice.Complete {
			options := slices.Compact(slices.Sorted(slices.Values(p.Choice.Options)))
			if choice != nil && (!slices.Equal(choice.Options, options) || !slices.Equal(choice.Selections, p.Choice.Selections)) {
				o.gap("choice_mismatch", block.Decision)
			}
			choice = &rulingChoice{Options: options, Selections: p.Choice.Selections}
			if _, gap := rulingSelection(block, p.Choice); gap != "" {
				o.gap(gap, block.Decision)
			}
		}
	}
	// Compare complete histories as units. Distinct origins already
	// dispute attribution. Only fragments assert individual links against
	// every proven interval, regardless of the fragment's stated origin.
	for _, chains := range histories {
		for _, positions := range chains {
			if !maps.Equal(chains[0], positions) {
				o.gap("history_mismatch", block.Decision)
			}
			for _, edit := range fragments {
				if gap := fragmentGap(positions, edit); gap != "" {
					o.gap(gap, block.Decision)
				}
			}
		}
	}
	if candidate.Event.ID == "" {
		o.merge(rejected)
		if !o.blocked() {
			o.gap("missing_placement", block.Decision)
		}
	}
	o.pin = candidate
}

// A change across any forward interval disproves preservation. An
// affirmative edit must attest the exact next revision. An outside edit
// into the act itself precedes the interval, even for a current act.
func fragmentGap(positions map[string]int, edit placementEdit) string {
	i, from := positions[edit.From]
	j, to := positions[edit.To]
	switch {
	case !from && !to:
		return ""
	case strings.TrimSpace(edit.From) == "" || strings.TrimSpace(edit.To) == "" || edit.From == edit.To:
		return "broken_history"
	case !from && j == 0:
		return ""
	case !from || !to || j < i:
		return "history_mismatch"
	case !edit.Unchanged:
		return "placement_changed"
	case j != i+1:
		return "history_mismatch"
	default:
		return ""
	}
}

// projectRulings consumes only settled projections. Resolve all occurrences
// on a path before selecting rows so a narrow request cannot hide a peer.
func projectRulings(in rulingInput, decisions []string, r Result) []Ruling {
	all, bodyGaps := currentRulingBody(in)
	selected := slices.Compact(slices.Sorted(slices.Values(decisions)))
	var out []Ruling
	for _, path := range slices.Sorted(maps.Keys(r.Paths)) {
		rows := map[string][]*Ruling{}
		questions := rulingQuestions{}
		for _, o := range all {
			row := &Ruling{Path: path, Issue: in.Issue, Decision: o.decision}
			row.merge(o.Markers)
			if !o.blocked() {
				row.verify(o.pin, in.Inventory, r, questions)
			}
			row.VerifyPlacement = row.Citation == nil
			rows[o.decision] = append(rows[o.decision], row)
		}
		questions.reconcileRestrictions()
		for _, q := range questions {
			resolveRulingClaims(q, r.Report.Clauses)
		}
		for _, decision := range selected {
			if len(rows[decision]) == 0 {
				lead := Ruling{Path: path, Issue: in.Issue, Decision: decision, VerifyPlacement: true}
				lead.merge(bodyGaps)
				if len(lead.Incomplete) == 0 {
					lead.gap("missing_ruling", decision)
				}
				out = append(out, lead)
			}
			for _, row := range rows[decision] {
				for _, c := range row.Claims {
					row.merge(c.Markers)
				}
				out = append(out, *row)
			}
		}
	}
	return out
}

func (row *Ruling) verify(pin pinnedPlacement, inv rulingInventory, r Result, questions rulingQuestions) {
	proof := verifyRulingAuthor(pin, row.Path, r, inv.Captains, inv.Grants)
	if proof.Basis == "" {
		row.merge(proof.Markers)
		return
	}
	row.Citation = &RulingCitation{
		rulingPassage: pin.Block.rulingPassage, Issue: pin.Issue, Revision: pin.Revision, Event: pin.Event.ID,
		Decision: pin.Block.Decision, Date: pin.Block.Date, Option: pin.Option,
		Actor: pin.Event.Actor, At: pin.Event.At, Basis: proof.Basis, Grant: proof.Grant, Restrictions: proof.Restrictions,
	}
	facts := map[rulingPassage][]claimFact{}
	scopes := map[rulingPassage]scopeFact{}
	disputed := map[rulingPassage]bool{}
	for _, f := range inv.Claims {
		if f.Placement == pin.location() {
			// Compare and return ordered copies. Keep duplicates so invalid
			// alternative inventories cannot become valid by sorting.
			f.Meaning.Alternatives = slices.Sorted(slices.Values(f.Meaning.Alternatives))
			f.BlockScope.Globs = slices.Sorted(slices.Values(f.BlockScope.Globs))
			f.Scope.Globs = slices.Sorted(slices.Values(f.Scope.Globs))
			facts[f.Passage] = append(facts[f.Passage], f)
			// A literal has one meaning across both fields, including
			// readings that would miss this path.
			for _, s := range []scopeFact{f.BlockScope, f.Scope} {
				if prior, ok := scopes[s.Passage]; ok && !reflect.DeepEqual(prior, s) {
					disputed[s.Passage] = true
				}
				scopes[s.Passage] = s
			}
		}
	}
	if len(facts) == 0 {
		row.gap("missing_claim", pin.Event.ID)
		return
	}
	// Allocate once so peers keep pointers to the exact claims returned.
	row.Claims = make([]RulingClaim, len(facts))
	for i, p := range slices.SortedFunc(maps.Keys(facts), comparePassages) {
		c := &row.Claims[i]
		c.Passage = p
		group := facts[p]
		f := group[0]
		if slices.ContainsFunc(group[1:], func(other claimFact) bool { return !reflect.DeepEqual(f, other) }) {
			c.gap("ambiguous_claim", pin.Event.ID)
			continue
		}
		b := bindRulingClaim(pin, row.Issue, row.Path, f)
		c.BlockScope, c.Scope = b.BlockScope, b.Scope
		c.Question, c.Answer = b.Meaning.Question, b.Meaning.Answer
		c.InScope, c.Markers = b.InScope, b.Markers
		if disputed[b.BlockScope.Passage] || disputed[b.Scope.Passage] {
			c.gap("ambiguous_scope", row.Decision)
			c.InScope = false
			continue
		}
		if b.InScope {
			compareClaim(b, c, row.Citation, inv.Questions, r, questions)
		}
	}
}

func comparePassages(a, b rulingPassage) int {
	return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End), cmp.Compare(a.Span.Start, b.Span.Start),
		cmp.Compare(a.Span.End, b.Span.End), cmp.Compare(a.Quote, b.Quote))
}

type rulingPeer struct {
	claim  *RulingClaim
	source *RulingCitation
}

// Each path has its own set of questions. A clause always cites the same
// projected source, even when several comparisons reference it.
type rulingQuestions map[string][]*rulingQuestion

type rulingQuestion struct {
	peers        []rulingPeer
	alternatives []string
	citations    map[string]Citation
	exact        map[string]string
	answers      map[string]string
	readings     []restrictionFact
	Markers
}

// verify already sorted the bound claim's alternatives without removing duplicates.
func (questions rulingQuestions) group(a rulingAnswer) *rulingQuestion {
	for _, prior := range questions[a.Question] {
		if slices.Equal(prior.alternatives, a.Alternatives) {
			return prior
		}
	}
	group := &rulingQuestion{
		alternatives: a.Alternatives, citations: map[string]Citation{},
		exact: map[string]string{}, answers: map[string]string{},
	}
	questions[a.Question] = append(questions[a.Question], group)
	return group
}

func compareClaim(b boundClaim, c *RulingClaim, source *RulingCitation, facts []questionEvidence, r Result, questions rulingQuestions) {
	var group *rulingQuestion
	for _, q := range facts {
		if q.Placement != b.Placement || q.Claim != b.Passage || q.Path != b.Path {
			continue
		}
		result := collectRulingAnswers(b, q, r)
		c.merge(result.Markers)
		if result.Answers != nil {
			group = questions.group(b.Meaning)
			group.add(result)
		}
	}
	if group == nil {
		if !c.blocked() {
			c.gap("missing_comparison", source.Event)
		}
		// A bound peer can oppose even when its ADR comparison cannot vote.
		a := b.Meaning
		if questionGap(a.Question, a.Alternatives) != "" || !slices.Contains(a.Alternatives, a.Answer) {
			return
		}
		group = questions.group(a)
	}
	group.peers = append(group.peers, rulingPeer{c, source})
}

func (q *rulingQuestion) add(result rulingComparison) {
	for _, cite := range result.Citations {
		q.citations[cite.ClauseID] = cite
	}
	for reason := range result.Incomplete {
		if reason.Code == "ambiguous_answer" {
			q.gap(reason.Code, reason.CauseID)
		}
	}
	q.readings = append(q.readings, result.readings...)
	// Compare all exact readings, but never assemble a vote from separate deliveries.
	for id, answer := range result.exact {
		if prior, ok := q.exact[id]; ok && prior != answer {
			q.gap("ambiguous_answer", id)
		}
		q.exact[id] = answer
	}
	maps.Copy(q.answers, result.Answers)
}

// A qualifier has one reading on this path, even across unrelated questions
// and incompatible alternative sets. Mark every group that relied on it.
func (questions rulingQuestions) reconcileRestrictions() {
	readings := map[string]scopeFact{}
	disputed := map[string]bool{}
	for _, groups := range questions {
		for _, q := range groups {
			for _, f := range q.readings {
				id := f.Citation.ClauseID
				if prior, ok := readings[id]; ok && !prior.equal(f.Scope) {
					disputed[id] = true
				}
				readings[id] = f.Scope
			}
		}
	}
	for _, groups := range questions {
		for _, q := range groups {
			for _, f := range q.readings {
				if id := f.Citation.ClauseID; disputed[id] {
					q.gap("ambiguous_restriction", id)
				}
			}
		}
	}
}

// Only a unique governing answer settles priority. With no such evidence,
// retain opposing peer sources even when just one decision was requested.
func resolveRulingClaims(groups []*rulingQuestion, clauses map[string]Clause) {
	for _, q := range groups {
		if len(groups) > 1 {
			// Withhold effect across sets without suppressing a
			// proven disagreement within any one comparable set.
			for _, peer := range q.peers {
				peer.claim.gap("ambiguous_question", peer.claim.Question)
			}
		}
		q.resolve(clauses)
	}
}

func (q *rulingQuestion) resolve(clauses map[string]Clause) {
	var citations []Citation
	for _, id := range slices.Sorted(maps.Keys(q.citations)) {
		citations = append(citations, q.citations[id])
	}
	// Disputed readings cannot establish opposition. Independent clauses
	// can still conflict even while the question remains incomplete.
	for reason := range q.Incomplete {
		switch reason.Code {
		case "ambiguous_answer":
			delete(q.answers, reason.CauseID)
		case "ambiguous_restriction":
			for _, id := range clauses[reason.CauseID].Qualifies {
				delete(q.answers, id)
			}
		}
	}
	for _, peer := range q.peers {
		c := peer.claim
		c.ADRs = citations
		c.merge(q.Markers)
		if len(q.answers) != 0 {
			result := rulingComparison{Answers: q.answers}
			result.decide(c.Question, c.Answer)
			c.merge(result.Markers)
		} else if !q.blocked() {
			for _, other := range q.peers {
				if other.claim.Answer != c.Answer {
					c.Peers = append(c.Peers, *other.source)
					c.merge(Markers{Conflict: ReasonSet{{"peer_opposition", other.source.Event}: {}}})
				}
			}
		}
		c.Effective = !c.blocked()
	}
}
