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

// DeviationStatus is empty when Resolution reports missing or conflicting evidence.
type DeviationStatus string

// Determinate outcomes require a verified check at the displayed revision.
const (
	Resolved   DeviationStatus = "resolved"
	Unresolved DeviationStatus = "unresolved"
)

// Departure carries a deviation and its own check result alongside a clause.
type Departure struct {
	ID                             string
	OwnerIssue                     int64
	ClosureCheck, ArtifactRevision string
	Status                         DeviationStatus
	Resolution                     Markers
}

// The dependency direction follows the question "what must be known for
// this clause?" A change therefore runs against its declared arrow.
func (s *scope) dependencies() map[triple]Markers {
	s.uses = map[string][]string{}
	dangling := map[triple]Markers{}
	// Unmapped declarations can still identify possible incoming changes.
	for id, r := range s.Archive.Records {
		d := r.Declaration
		if d == nil || s.inactive(id) || !s.Authority[id].Manual || s.view.Accounts[id] == Residual {
			continue
		}
		for _, e := range d.Relationships {
			// Outside positive scope, even a valid change can leave its
			// target unresolved without a record lead of its own.
			if e.Kind == "incorporates" || s.Report.EdgeState[e.ID] == Refuted ||
				(s.positive[id] != nil && !s.Report.Invalid[e.ID]) {
				continue
			}
			// A resolved sibling cannot bound a dangling target in the same
			// record change. Preserve the relationship's original cause.
			if _, ok := s.claims[e.ID].Incomplete[Reason{"unresolved_to", e.ID}]; ok {
				key := recordChange(e)
				m := dangling[key]
				m.merge(s.claims[e.ID])
				dangling[key] = m
			} else {
				// Missing sources and duplicate triples still identify a
				// precise target, even outside the source's positive scope.
				s.block(&Lead{From: id, Kind: e.Kind}, e.To, s.claims[e.ID])
			}
		}
	}
	nodes := s.view.Clauses
	for id, d := range s.positive {
		r := s.Archive.Records[id]
		if s.inactive(id) || !s.Authority[id].Manual {
			continue
		}
		if r.Status == decisionrecord.StatusAccepted {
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
			s.uses[need] = append(s.uses[need], owner)
			if e.Kind != "incorporates" {
				c.Changes = append(c.Changes, e)
			}
		}
	}
	return dangling
}

// Record leads cannot create clause links. An approved matching change can
// bound the possible targets even if the changing clause is itself uncertain.
func (s scope) incoming(dangling map[triple]Markers) {
	for from, leads := range s.Report.LeadsFrom {
		r := s.Archive.Records[from]
		if s.inactive(from) || s.view.Accounts[from] == Residual {
			continue
		}
		for _, l := range leads {
			key := triple{l.Kind, from, l.To}
			missing := dangling[key]
			delete(dangling, key)
			if l.State == Refuted {
				continue
			}
			if len(l.Matches) > 0 && s.Authority[from].Manual {
				for _, e := range l.Matches {
					source := s.view.Clauses[e.From]
					applicable := source != nil
					supported := r.Status == decisionrecord.StatusAccepted && !s.Report.Invalid[e.From]
					if s.positive[from] != nil && l.State == Supported && (!applicable || supported) {
						continue
					}
					s.block(l, e.To, s.claims[e.ID])
				}
				// A dangling sibling widens the gap without erasing named causes.
				if !missing.blocked() {
					continue
				}
			}
			s.blockRules(l, missing)
		}
	}
	// A change need not have its own record lead. For example, an
	// amendment can share the record's supersession encoding.
	for key, missing := range dangling {
		s.blockRules(&Lead{From: key.from, To: key.to, Kind: key.kind}, missing)
	}
}

func (s scope) blockRules(l *Lead, missing Markers) {
	for id := range s.view.Clauses {
		if l.To != "" && clauseOwner(id) != l.To {
			continue
		}
		// A visible rule carries its own gap. Keep its qualifier on
		// display, but block each independent use of that qualifier
		// without adding a reverse dependency on the rule.
		clause := s.Report.Clauses[id]
		if slices.ContainsFunc(clause.Qualifies, func(rule string) bool { return s.view.Clauses[rule] != nil }) {
			for _, user := range s.uses[id] {
				s.block(l, user, missing)
			}
		} else {
			s.block(l, id, missing)
		}
	}
}

func (s scope) block(l *Lead, id string, missing Markers) {
	c := s.view.Clauses[id]
	if c == nil || c.State == Inactive {
		return
	}
	// An unapproved match can identify a possible source only for a rule
	// already blocked by record evidence. It cannot narrow or prove a change.
	if !s.Authority[l.From].Manual {
		for _, e := range l.Matches {
			if e.To == id && s.view.Clauses[e.From] != nil {
				c.Dependencies = append(c.Dependencies, e.From)
			}
		}
	}
	c.gap("unexplained_"+l.Kind, l.From)
	c.merge(missing)
	c.merge(s.claims[l.From])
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
		// Resolve dependencies first. A displaced source cannot change a
		// rule, supply a qualifier or satisfy an incorporation. Do not
		// displace another clause through a dependency already withheld.
		c := p.Clauses[id]
		for _, need := range c.Dependencies {
			visit(need)
			dep := p.Clauses[need]
			if dep.State == Displaced {
				c.gap("displaced_dependency", need)
			}
			if dep.State == Withheld || dep.blocked() {
				c.State = Withheld
			}
		}
		if c.State == Governing && !c.blocked() && slices.ContainsFunc(c.Changes, func(e Relationship) bool { return e.Kind == "supersedes" }) {
			c.State = Displaced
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
		// Inactive clauses retain local diagnostics without blocking rules.
		if c.State != Inactive && c.blocked() {
			c.State = Withheld
			c.Changes = nil
			p.merge(c.Markers)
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
	order := func(a, b Reason) int {
		return cmp.Or(cmp.Compare(a.Code, b.Code), cmp.Compare(a.CauseID, b.CauseID))
	}
	var queue []event
	for _, id := range ids {
		c := p.Clauses[id]
		for _, k := range slices.SortedFunc(maps.Keys(c.Incomplete), order) {
			queue = append(queue, event{id, k, false})
		}
		for _, k := range slices.SortedFunc(maps.Keys(c.Conflict), order) {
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
