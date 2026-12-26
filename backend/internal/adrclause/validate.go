package adrclause

import (
	"maps"
	"slices"
	"strings"
)

// Report separates structural validity from agreement and authority. Invalid
// identifies local failures. A resolved edge can still depend on a failed
// selector at either endpoint, so keep that dependency for the scoped check.
type Report struct {
	Valid       bool
	RecordValid map[string]bool
	Findings    []Finding
	Clauses     map[string]Clause
	Invalid     map[string]bool
	// Only compatible, structurally resolved links enter the clause views.
	// EdgeState also records disputed and refuted links by relationship ID.
	// An invalid claim stays unresolved unless source evidence refutes it.
	Outgoing, Incoming map[string][]Relationship
	EdgeState          map[string]LeadState
	// Both record views include every alternative. Unexplained keeps
	// unresolved leads pending status, scope and approval checks.
	LeadsFrom, LeadsTo map[string][]*Lead
	Unexplained        []*Lead
}

type triple struct{ kind, from, to string }

// A claim identifies a record change even if the clause link cannot resolve.
type changeClaim struct {
	edge Relationship
	key  triple
}

// Validate checks the entire pinned Archive returned by Load, without changing
// it or consulting approvals. Missing sidecars alone are coverage gaps.
func Validate(a Archive) Report {
	p := Report{
		// Load can retain a valid prefix when enumeration is interrupted.
		Valid: a.Index.State == Available && !slices.ContainsFunc(a.Findings, func(f Finding) bool {
			return f.Field == "archive"
		}),
		RecordValid: make(map[string]bool),
		Findings:    slices.Clone(a.Findings),
		Clauses:     make(map[string]Clause),
		Invalid:     make(map[string]bool),
		Outgoing:    make(map[string][]Relationship),
		Incoming:    make(map[string][]Relationship),
	}
	ids := slices.Sorted(maps.Keys(a.Records))
	owners := make(map[string]string)
	ambiguous := make(map[string]bool)
	counts := make(map[triple]int)
	for _, id := range ids {
		r := a.Records[id]
		p.RecordValid[id] = r.Valid
		p.Valid = p.Valid && r.Valid
		for _, f := range r.Findings {
			if encodedBySupersession(r, f) {
				continue
			}
			p.Findings = append(p.Findings, f)
			if f.ClaimID != "" {
				p.Invalid[f.ClaimID] = true
			}
		}
		d := r.Declaration
		if d == nil {
			continue
		}
		register := func(key string) {
			if owner, exists := owners[key]; exists {
				p.reject(id, key, "id", "duplicate_id", key)
				p.RecordValid[owner] = false
				ambiguous[key] = true
				delete(p.Clauses, key)
			}
			owners[key] = id
		}
		for _, c := range d.Clauses {
			p.Clauses[c.ID] = c
			register(c.ID)
		}
		for _, edge := range d.Relationships {
			register(edge.ID)
			counts[triple{edge.Kind, edge.From, edge.To}]++
		}
		for _, v := range d.Deviations {
			register(v.ID)
		}
	}
	var edges []changeClaim
	for _, id := range ids {
		if d := a.Records[id].Declaration; d != nil {
			edges = append(edges, p.resolve(d, counts, ambiguous)...)
		}
	}
	p.reconcile(a, ids, edges)
	return p
}

func (p *Report) reject(id, claim, field, code, target string) {
	p.Valid, p.RecordValid[id], p.Invalid[claim] = false, false, true
	p.Findings = append(p.Findings, Finding{RecordID: id, ClaimID: claim, Field: field, Detail: code + ": " + target,
		Markers: Markers{Incomplete: ReasonSet{{code, claim}: {}}}})
}

func clauseOwner(id string) string {
	owner, _, _ := strings.Cut(id, ".")
	return owner
}

func (p *Report) resolve(d *Declaration, counts map[triple]int, ambiguous map[string]bool) []changeClaim {
	for _, c := range d.Clauses {
		for _, target := range c.Qualifies {
			if clauseOwner(target) != d.ADRID || p.Clauses[target].Kind != "rule" {
				p.reject(d.ADRID, c.ID, "qualifies", "unresolved_qualifier", target)
			}
		}
	}
	for _, v := range d.Deviations {
		for _, target := range v.Affected {
			if _, ok := p.Clauses[target]; !ok {
				p.reject(d.ADRID, v.ID, "affected", "unresolved_deviation", target)
			}
		}
	}
	var edges []changeClaim
	for _, e := range d.Relationships {
		key := recordChange(e)
		local := key.from == d.ADRID
		_, hasTarget := p.Clauses[e.To]
		if _, ok := p.Clauses[e.From]; !ok || !local {
			p.reject(d.ADRID, e.ID, "from", "unresolved_from", e.From)
		}
		if !hasTarget {
			p.reject(d.ADRID, e.ID, "to", "unresolved_to", e.To)
		}
		if e.From == e.To {
			p.reject(d.ADRID, e.ID, "to", "self_link", e.To)
		}
		if counts[triple{e.Kind, e.From, e.To}] > 1 {
			p.reject(d.ADRID, e.ID, "relationships", "duplicate_edge", e.From+" "+e.Kind+" "+e.To)
		}
		// Missing endpoints and duplicate triples still have an attributable
		// record pair. Foreign sources and ID collisions do not.
		if local && !ambiguous[e.ID] && !ambiguous[e.From] && !ambiguous[e.To] {
			edges = append(edges, changeClaim{e, key})
		}
	}
	return edges
}
