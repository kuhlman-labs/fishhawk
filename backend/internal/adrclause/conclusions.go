package adrclause

import (
	"cmp"
	"maps"
	"slices"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

// Currentness is distinct from whether the cited text exists.
type Currentness string

// Scoped clause outcomes.
const (
	Governing Currentness = "governing"
	Displaced Currentness = "displaced"
	Inactive  Currentness = "inactive"
	Withheld  Currentness = "withheld"
)

// Conclusion describes one matching clause. Changes lists proven effects.
type Conclusion struct {
	Citation     *Citation
	State        Currentness
	Dependencies []string
	Changes      []Relationship
	Deviations   []Departure
	Markers
}

// Departure carries the unresolved check alongside each affected clause.
type Departure struct {
	ID                             string
	OwnerIssue                     int64
	ClosureCheck, ArtifactRevision string
	Resolution                     Markers
}

// The dependency direction follows the question "what must be known for
// this clause?" A change therefore runs against its declared arrow.
func (s scope) dependencies() {
	nodes := s.view.Clauses
	for id, d := range s.positive {
		r := s.Archive.Records[id]
		if inactive(r) {
			continue
		}
		if s.Authority[id].Manual && r.Status == decisionrecord.StatusAccepted {
			s.deviations(d)
		}
		for _, q := range d.Clauses {
			if nodes[q.ID] == nil {
				continue
			}
			for _, target := range q.Qualifies {
				if c := nodes[target]; c != nil && s.Report.Clauses[target].Kind == "rule" {
					c.Dependencies = append(c.Dependencies, q.ID)
				}
			}
		}
		for _, e := range d.Relationships {
			state := s.Report.EdgeState[e.ID]
			if state == Refuted {
				continue
			}
			owner, need := e.To, e.From
			if e.Kind == "incorporates" {
				owner, need = e.From, e.To
			}
			c := nodes[owner]
			if c == nil || c.State == Inactive {
				continue
			}
			if state != Supported {
				c.merge(s.claims[e.ID])
				continue
			}
			dep := nodes[need]
			if dep == nil || dep.State == Inactive {
				if e.Kind == "incorporates" {
					c.gap("unavailable_dependency", need)
				}
				continue
			}
			c.Dependencies = append(c.Dependencies, need)
			if e.Kind != "incorporates" {
				c.Changes = append(c.Changes, e)
			}
		}
	}
}

// Record leads cannot create clause links. An approved matching change can
// bound the possible targets even if the changing clause is itself uncertain.
func (s scope) incoming() {
	for from, leads := range s.Report.LeadsFrom {
		r := s.Archive.Records[from]
		if inactive(r) || s.view.Accounts[from] == Residual {
			continue
		}
		for _, l := range leads {
			if l.State == Refuted {
				continue
			}
			if len(l.Matches) > 0 {
				for _, e := range l.Matches {
					source := s.view.Clauses[e.From]
					// Only an approved declaration can establish non-applicability.
					applicable := source != nil
					supported := r.Status == decisionrecord.StatusAccepted && !s.Report.Invalid[e.From]
					if s.positive[from] != nil && s.Authority[from].Manual && l.State == Supported && (!applicable || supported) {
						continue
					}
					s.block(l, e.To)
				}
				continue
			}
			for id := range s.view.Clauses {
				if (l.To == "" || clauseOwner(id) == l.To) && s.Report.Clauses[id].Kind == "rule" {
					s.block(l, id)
				}
			}
		}
	}
}

func (s scope) block(l *Lead, id string) {
	c := s.view.Clauses[id]
	if c == nil || c.State == Inactive {
		return
	}
	c.gap("unexplained_"+l.Kind, l.From)
	c.merge(l.Markers)
	c.merge(s.Authority[l.From].Markers)
}

// Seed back edges before propagation. Visit in stable order so the same
// cycle always names the same cause, regardless of declaration order.
func (p *Projection) resolve() {
	ids := slices.Sorted(maps.Keys(p.Clauses))
	dependents := map[string][]string{}
	for _, id := range ids {
		c := p.Clauses[id]
		slices.Sort(c.Dependencies)
		c.Dependencies = slices.Compact(c.Dependencies)
		for _, need := range c.Dependencies {
			dependents[need] = append(dependents[need], id)
		}
	}
	seen := map[string]bool{}
	active := map[string]int{}
	var stack []string
	var visit func(string)
	visit = func(id string) {
		if start, ok := active[id]; ok {
			p.Clauses[id].gap("dependency_cycle", slices.Min(stack[start:]))
		}
		if seen[id] {
			return
		}
		seen[id] = true
		active[id] = len(stack)
		stack = append(stack, id)
		for _, need := range p.Clauses[id].Dependencies {
			visit(need)
		}
		stack = stack[:len(stack)-1]
		delete(active, id)
	}
	for _, id := range ids {
		visit(id)
	}
	p.propagate(ids, dependents)
	for _, c := range p.Clauses {
		slices.SortFunc(c.Deviations, func(a, b Departure) int { return cmp.Compare(a.ID, b.ID) })
		slices.SortFunc(c.Changes, func(a, b Relationship) int { return cmp.Compare(a.ID, b.ID) })
		if c.blocked() {
			c.State = Withheld
			c.Changes = nil
			p.merge(c.Markers)
		} else if slices.ContainsFunc(c.Changes, func(e Relationship) bool { return e.Kind == "supersedes" }) {
			c.State = Displaced
		}
	}
}

// Queue each (clause, marker, original cause) once. A previously blocked
// clause still forwards later causes, including those arriving around a cycle.
func (p *Projection) propagate(ids []string, dependents map[string][]string) int {
	type event struct {
		id       string
		cause    Reason
		conflict bool
	}
	var queue []event
	for _, id := range ids {
		c := p.Clauses[id]
		for k := range c.Incomplete {
			queue = append(queue, event{id, k, false})
		}
		for k := range c.Conflict {
			queue = append(queue, event{id, k, true})
		}
	}
	for i := 0; i < len(queue); i++ {
		e := queue[i]
		for _, id := range dependents[e.id] {
			c := p.Clauses[id]
			dst := &c.Incomplete
			if e.conflict {
				dst = &c.Conflict
			}
			if _, ok := (*dst)[e.cause]; ok {
				continue
			}
			if *dst == nil {
				*dst = ReasonSet{}
			}
			(*dst)[e.cause] = struct{}{}
			queue = append(queue, event{id, e.cause, e.conflict})
		}
	}
	return len(queue)
}
