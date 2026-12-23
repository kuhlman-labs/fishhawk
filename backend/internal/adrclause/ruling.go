package adrclause

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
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

// Reconcile authenticated changes and rival pins before author lookup.
func (o *rulingOccurrence) reconcile(body bodyObservation, block rulingBlock, in rulingInput) {
	var rejected Markers
	pins := map[pinnedPlacement]struct{}{}
	for _, p := range in.Inventory.Placements {
		if p.Passage.Start != block.Start {
			continue
		}
		pin, reason := pinPlacement(body, p, in.At)
		if reason != "" {
			// Only a verified history bound to this occurrence and event
			// can attest a change. A surviving pin cannot undo it.
			if reason == "placement_changed" {
				o.gap(reason, block.Decision)
			}
			rejected.gap(reason, block.Decision)
			continue
		}
		pin.Event.At = pin.Event.At.Round(0).UTC()
		pins[pin] = struct{}{}
	}
	switch len(pins) {
	case 0:
		o.merge(rejected)
		if !o.blocked() {
			o.gap("missing_placement", block.Decision)
		}
	case 1:
		for pin := range pins {
			o.pin = pin
		}
	default:
		o.gap("attribution_mismatch", block.Decision)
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
		failures := map[string]Markers{}
		questions := map[string]*rulingQuestion{}
		for _, o := range all {
			row := &Ruling{Path: path, Issue: in.Issue, Decision: o.decision}
			row.merge(o.Markers)
			if !o.blocked() {
				row.verify(o.pin, in.Inventory, r, questions)
			}
			if row.Citation == nil {
				m := failures[o.decision]
				m.merge(row.Markers)
				failures[o.decision] = m
				continue
			}
			rows[o.decision] = append(rows[o.decision], row)
		}
		for _, q := range questions {
			resolveRulingClaims(q, r.Report.Clauses)
		}
		for _, decision := range selected {
			if len(rows[decision]) == 0 {
				lead := Ruling{Path: path, Issue: in.Issue, Decision: decision, VerifyPlacement: true}
				lead.merge(bodyGaps)
				lead.merge(failures[decision])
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

func (row *Ruling) verify(pin pinnedPlacement, inv rulingInventory, r Result, questions map[string]*rulingQuestion) {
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
			facts[f.Passage] = append(facts[f.Passage], f)
			// A block restriction is shared even by claims that would
			// miss this path under one of its readings.
			s := f.BlockScope
			if prior, ok := scopes[s.Passage]; ok && !reflect.DeepEqual(prior, s) {
				disputed[s.Passage] = true
			}
			scopes[s.Passage] = s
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
		c.BlockScope.Globs = slices.Clone(b.BlockScope.Globs)
		c.Scope.Globs = slices.Clone(b.Scope.Globs)
		c.Question, c.Answer = b.Meaning.Question, b.Meaning.Answer
		c.InScope, c.Markers = b.InScope, b.Markers
		if disputed[b.BlockScope.Passage] {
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
type rulingQuestion struct {
	peers        []rulingPeer
	alternatives []string
	citations    map[string]Citation
	answers      map[string]string
	restrictions map[string]scopeFact
	Markers
}

func compareClaim(b boundClaim, c *RulingClaim, source *RulingCitation, facts []questionEvidence, r Result, questions map[string]*rulingQuestion) {
	var group *rulingQuestion
	for _, q := range facts {
		if q.Placement != b.Placement || q.Claim != b.Passage || q.Path != b.Path {
			continue
		}
		result := collectRulingAnswers(b, q, r)
		c.merge(result.Markers)
		if result.Answers == nil {
			continue
		}
		group = questions[c.Question]
		alts := slices.Sorted(slices.Values(q.Alternatives))
		if group == nil {
			group = &rulingQuestion{alternatives: alts, citations: map[string]Citation{},
				answers: map[string]string{}, restrictions: map[string]scopeFact{}}
			questions[c.Question] = group
		}
		if !slices.Equal(group.alternatives, alts) {
			group.gap("ambiguous_question", c.Question)
		}
		group.add(result)
	}
	if group != nil {
		group.peers = append(group.peers, rulingPeer{c, source})
	} else if !c.blocked() {
		c.gap("missing_comparison", source.Event)
	}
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
	for _, f := range result.readings {
		id := f.Citation.ClauseID
		if prior, ok := q.restrictions[id]; ok && !reflect.DeepEqual(prior, f.Scope) {
			q.gap("ambiguous_restriction", id)
		}
		q.restrictions[id] = f.Scope
	}
	for id, answer := range result.Answers {
		if prior, ok := q.answers[id]; ok && prior != answer {
			q.gap("ambiguous_answer", id)
		}
		q.answers[id] = answer
	}
}

// Only a unique governing answer settles priority. With no such evidence,
// retain opposing peer sources even when just one decision was requested.
func resolveRulingClaims(q *rulingQuestion, clauses map[string]Clause) {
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
