package adrclause

import (
	"fmt"
	"maps"
	"slices"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

func (m *Markers) gap(code, id string) {
	if m.Incomplete == nil {
		m.Incomplete = ReasonSet{}
	}
	m.Incomplete[Reason{code, id}] = struct{}{}
}

func (m *Markers) merge(other Markers) {
	for k := range other.Incomplete {
		m.gap(k.Code, k.CauseID)
	}
	if len(other.Conflict) != 0 {
		if m.Conflict == nil {
			m.Conflict = ReasonSet{}
		}
		maps.Copy(m.Conflict, other.Conflict)
	}
}

// LeadState describes agreement, independently of authority.
type LeadState string

// Possible conclusions for a record lead or clause link.
const (
	Supported LeadState = "supported"
	Disputed  LeadState = "disputed"
	Refuted   LeadState = "refuted"
)

// Origin identifies a particular assertion in a copy or record body.
type Origin struct {
	RecordID, Copy, Field string
	Span                  Span
	Values                []string
}

// Lead is an oriented record change. An empty To is an unbounded target.
type Lead struct {
	Kind, From, To string
	Origins        []Origin
	State          LeadState
	Detail         string
	Matches        []Relationship
	Markers
}

// The record format omits amendments already represented by supersession.
// Suppress only an exact match after that projection, never a partial match.
func encodedBySupersession(r *Record, f Finding) bool {
	if len(r.Entries) != 1 || (f.Field != "front.amends" && f.Field != "index.amends") {
		return false
	}
	copyRecord := r.Index
	if f.Field == "front.amends" {
		copyRecord = r.Front
	}
	fields := r.Entries[0].Fields
	if fields["amends"].Uncertain || fields["supersedes"].Uncertain {
		return false
	}
	var want []string
	for _, id := range fields["amends"].Values {
		if !slices.Contains(fields["supersedes"].Values, id) || !slices.Contains(copyRecord.Supersedes, id) {
			want = append(want, id)
		}
	}
	return slices.Equal(want, copyRecord.Amends)
}

// Group before comparing. A reciprocal field is evidence about the same
// directed change, even when the changing record itself could not be read.
type leadIndex struct {
	byKey map[triple]*Lead
	order []*Lead
}

func (idx *leadIndex) add(key triple, origin Origin) {
	l := idx.byKey[key]
	if l == nil {
		l = &Lead{Kind: key.kind, From: key.from, To: key.to}
		idx.byKey[key] = l
		idx.order = append(idx.order, l)
	}
	l.Origins = append(l.Origins, origin)
}

func (idx *leadIndex) collect(id string, r *Record) {
	for _, c := range []struct {
		name   string
		record decisionrecord.Record
	}{{"front", r.Front}, {"index", r.Index}} {
		for _, link := range []struct {
			kind, field string
			reverse     bool
		}{
			{"amends", "amends", false}, {"amends", "amended_by", true},
			{"supersedes", "supersedes", false}, {"supersedes", "superseded_by", true},
		} {
			values := *listField(&c.record, link.field)
			for _, other := range values {
				from, to := id, other
				if link.reverse {
					from, to = to, from
				}
				idx.add(triple{link.kind, from, to}, Origin{RecordID: id, Copy: c.name, Field: link.field, Values: values})
			}
		}
	}
	for _, entry := range r.Entries {
		for _, kind := range []string{"amends", "supersedes"} {
			f := entry.Fields[kind]
			o := Origin{RecordID: id, Copy: "body", Field: kind, Values: f.Values, Span: entry.Span}
			for _, other := range f.Values {
				idx.add(triple{kind, id, other}, o)
			}
			if f.Unknown {
				idx.add(triple{kind, id, ""}, o)
			}
		}
	}
}

// A body states only outgoing facts. Historical forms supply positives but
// never negatives. Keep uncertainty local to the affected field and targets.
func bodyEvidence(r *Record, key triple) (LeadState, string, Markers) {
	if r == nil {
		return "", "", Markers{}
	}
	for _, entry := range r.Entries {
		f := entry.Fields[key.kind]
		contains := slices.Contains(f.Values, key.to)
		// Origins share the full list. Keep per-target details local even
		// when copied into conflict and relationship findings.
		detail := fmt.Sprintf("%s:%d %s %s %q (listed=%t)", r.Index.Path, entry.Span.Start, key.from, key.kind, key.to, contains)
		if f.Uncertain && (contains || f.Unknown) {
			m := Markers{Incomplete: ReasonSet{{"metadata_uncertain", key.from}: {}}}
			if f.Conflict {
				m.Conflict = ReasonSet{{"metadata_conflict", key.from}: {}}
			}
			return Disputed, detail, m
		}
		if contains {
			return Supported, detail, Markers{}
		}
		if r.Metadata == Strict {
			return Refuted, detail, Markers{}
		}
	}
	return "", "", Markers{}
}

func (idx *leadIndex) classify(a Archive, key triple, invalid bool) (LeadState, string, Markers) {
	state, detail, markers := bodyEvidence(a.Records[key.from], key)
	if key.to == "" { // Unknown targets in different fields need not coincide.
		return state, detail, markers
	}
	// Compare against the original evidence, never another iteration's result.
	otherKind := "amends"
	if key.kind == "amends" {
		otherKind = "supersedes"
	}
	var contrary string
	uncertain := state == Disputed
	for _, alt := range []triple{{otherKind, key.from, key.to}, {"amends", key.to, key.from}, {"supersedes", key.to, key.from}} {
		l := idx.byKey[alt]
		if l == nil || alt == key {
			continue
		}
		other, why, _ := bodyEvidence(a.Records[alt.from], alt)
		if other == Refuted {
			continue
		}
		if other == Supported {
			// Both changes can be stated together. A clear member of one
			// field cannot settle an ambiguous member of the other.
			if key.from == alt.from && (state == Supported || state == Disputed) {
				continue
			}
			markers.merge(Markers{Conflict: ReasonSet{{"lead_conflict", key.from}: {}}})
			if state == Supported || state == Disputed {
				return Disputed, detail + " vs " + why, markers
			}
			return Refuted, why, markers
		}
		uncertain = uncertain || other == Disputed
		contrary = fmt.Sprintf("%s %s %s (%s.%s)", alt.from, alt.kind, alt.to, l.Origins[0].Copy, l.Origins[0].Field)
	}
	switch {
	case state == Refuted:
		markers.Conflict = ReasonSet{{"lead_conflict", key.from}: {}}
	case state != Supported && contrary != "":
		markers.merge(Markers{Conflict: ReasonSet{{"lead_conflict", key.from}: {}}})
		// Ambiguity cannot refute a change. For an invalid claim
		// only contrary body evidence can rule it out.
		if invalid || idx.byKey[key] != nil || uncertain {
			return Disputed, contrary, markers
		}
		return Refuted, contrary, markers
	case state == "":
		state = Supported
	}
	return state, detail, markers
}

func (p *Report) reconcile(a Archive, ids []string, edges []changeClaim) {
	idx := leadIndex{byKey: make(map[triple]*Lead)}
	for _, id := range ids {
		idx.collect(id, a.Records[id])
	}
	p.LeadsFrom = make(map[string][]*Lead)
	p.LeadsTo = make(map[string][]*Lead)
	p.EdgeState = make(map[string]LeadState)
	for _, l := range idx.order {
		key := triple{l.Kind, l.From, l.To}
		l.State, l.Detail, l.Markers = idx.classify(a, key, false)
		p.LeadsFrom[l.From] = append(p.LeadsFrom[l.From], l)
		p.LeadsTo[l.To] = append(p.LeadsTo[l.To], l)
		if len(l.Conflict) > 0 {
			for _, o := range l.Origins {
				p.Findings = append(p.Findings, Finding{RecordID: o.RecordID, Field: o.Copy + "." + o.Field,
					Detail: fmt.Sprintf("%s %s %s vs %s", l.From, l.Kind, l.To, l.Detail), Markers: l.Markers})
			}
		}
	}
	// Resolve both kinds before evaluating the supersedes-only encoding.
	for _, claim := range edges {
		e, key := claim.edge, claim.key
		if l := idx.byKey[key]; key.from != key.to && l != nil && !p.Invalid[e.ID] {
			l.Matches = append(l.Matches, e)
		}
	}
	for _, claim := range edges {
		e := claim.edge
		state, detail, markers := idx.checkEdge(a, claim, p.Invalid[e.ID])
		// A structural failure does not hide a definitive source conflict.
		// Otherwise leave the claim unresolved for incoming coverage.
		if p.Invalid[e.ID] && state != Refuted {
			continue
		}
		p.EdgeState[e.ID] = state
		if state == Supported {
			p.Outgoing[e.From] = append(p.Outgoing[e.From], e)
			p.Incoming[e.To] = append(p.Incoming[e.To], e)
			continue
		}
		var reasons Markers
		if len(markers.Conflict) > 0 {
			reasons.Conflict = ReasonSet{{"relationship_conflict", e.ID}: {}}
		}
		if len(markers.Incomplete) > 0 {
			reasons.Incomplete = ReasonSet{{"relationship_uncertain", e.ID}: {}}
		}
		p.Findings = append(p.Findings, Finding{RecordID: claim.key.from, ClaimID: e.ID, Field: "relationships",
			Detail: fmt.Sprintf("%s %s %s vs %s", e.From, e.Kind, e.To, detail), Markers: reasons})
	}
	for _, l := range idx.order {
		if l.State == Disputed || l.State == Supported && len(l.Matches) == 0 {
			p.Unexplained = append(p.Unexplained, l)
		}
	}
}

func recordChange(e Relationship) triple {
	return triple{e.Kind, clauseOwner(e.From), clauseOwner(e.To)}
}

func (idx *leadIndex) checkEdge(a Archive, claim changeClaim, invalid bool) (LeadState, string, Markers) {
	e, key := claim.edge, claim.key
	if e.Kind == "incorporates" || key.from == key.to {
		// Neither incorporation nor a local clause link has a record counterpart.
		return Supported, "", Markers{}
	}
	if l := idx.byKey[key]; l != nil {
		return l.State, l.Detail, l.Markers
	}
	// A supersedes-only record link can also encode an amendment, but
	// only to a clause outside all declared supersession targets.
	l := idx.byKey[triple{"supersedes", key.from, key.to}]
	if e.Kind == "amends" && l != nil && l.State == Supported && len(l.Matches) > 0 &&
		!slices.ContainsFunc(l.Matches, func(other Relationship) bool { return other.To == e.To }) {
		// Mixed encoding explains silence, never an unknown amendment target.
		if state, detail, markers := bodyEvidence(a.Records[key.from], key); state == Disputed {
			return state, detail, markers
		}
		return Supported, "", Markers{}
	}
	return idx.classify(a, key, invalid)
}
