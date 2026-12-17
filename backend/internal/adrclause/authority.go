package adrclause

import (
	"context"
	"maps"
	"slices"
	"time"
)

// Authority describes manual declaration proof independently of structural
// validity. Live maps surviving current member digests to their classes.
type Authority struct {
	Manual bool
	Live   map[string]UseClass
	Markers
}

// VerifyAuthority evaluates every record against one independent snapshot.
func VerifyAuthority(ctx context.Context, repo Repository, at time.Time, provider EvidenceProvider, archive Archive) map[string]Authority {
	s, gaps := fetchEvidence(ctx, repo, at, provider)
	// Optional fetch identifiers can contradict the independent key, never supply it.
	if ref := archive.repo; len(gaps) == 0 && (ref.ID != "" && ref.ID != repo.RepoID || ref.Host != "" && ref.Host != repo.Host) {
		gaps = append(gaps, "wrong_repository")
	}
	result := make(map[string]Authority, len(archive.Records))
	for id, r := range archive.Records {
		out := Authority{Live: map[string]UseClass{}, Markers: Markers{Conflict: ReasonSet{}, Incomplete: ReasonSet{}}}
		for _, code := range gaps {
			out.Incomplete[Reason{code, id}] = struct{}{}
		}
		if len(gaps) == 0 {
			s.evaluate(r, &out)
		}
		exact := false
		for d, class := range out.Live {
			if len(out.Live) > 1 {
				out.Conflict[Reason{"competing_approval", d}] = struct{}{}
			}
			exact = exact || class == Exact
		}
		if !exact {
			out.Incomplete[Reason{"missing_exact", id}] = struct{}{}
		}
		out.Manual = len(out.Incomplete) == 0 && len(out.Conflict) == 0
		result[id] = out
	}
	return result
}

// An issue with incomplete pagination can still provide positive evidence.
// An unbound issue cannot. Both inventories are required even on a hit.
func (s evidenceSnapshot) evaluate(r *Record, out *Authority) {
	check := func(issue string) {
		if !s.bound(issue) {
			out.Incomplete[Reason{"issue_binding", issue}] = struct{}{}
		} else if !s.Issues[issue].Complete {
			out.Incomplete[Reason{"incomplete_location", issue}] = struct{}{}
		}
	}
	check(r.Issue)
	if !s.designated() {
		out.Incomplete[Reason{"unknown_designation", r.Index.ID}] = struct{}{}
	} else if s.Designation.Issue != "" {
		check(s.Designation.Issue)
	}

	resolved := resolvedUses{}
	var events []event
	for _, a := range s.Acts {
		proof := s.verifyAct(a)
		if proof.ignore {
			continue
		}
		old, next := resolved.lookup(s, r, a.Digest), resolved.lookup(s, r, a.Replacement)
		for issue := range s.locations(r.Issue, a, proof.gaps) {
			left, right := s.placed(issue, old), s.placed(issue, next)
			// A replacement must be possible on this issue as a whole.
			// For an ambiguous action, either named object may matter.
			ambiguous := a.Replacement != "" && proof.action != "replace"
			if !ambiguous && (!left || !right) {
				continue
			}
			// A designated issue alone cannot authorize a wholly foreign
			// batch. Keep uncertain changes for gaps on the other endpoint.
			if len(proof.gaps) == 0 && s.foreignBatch(old) {
				continue
			}
			e := event{
				at: a.Current.At, ordered: proof.ordered && a.Current.At.Equal(a.Attested.At),
				action: proof.action, additive: proof.additive, gaps: maps.Clone(proof.gaps),
				old: vote{issue, a.Digest}, next: vote{issue, a.Replacement},
			}
			for i, uses := range [][]DigestUse{old, next} {
				if i == 0 && !left || i == 1 && !right {
					continue
				}
				if len(uses) == 0 && (i == 0 || a.Action == "replace" || a.Replacement != "") {
					// A malformed digest cannot narrow doubt to a single key.
					maps.Copy(out.Incomplete, e.gaps)
				}
				for _, u := range uses {
					if u.Class == Unknown {
						maps.Copy(out.Incomplete, u.Reasons)
						// Preserve known members of a verified approval. An
						// unresolved change proves neither side of a transfer.
						if a.Action != "approve" {
							maps.Copy(e.gaps, u.Reasons)
						}
						maps.Copy(out.Incomplete, proof.gaps)
					}
				}
			}
			// With no reliable direction either named envelope may
			// itself be the subject. Neither interpretation grants.
			if ambiguous && right {
				other := e
				other.action, other.old, other.next = "", e.next, vote{}
				events = append(events, other)
			}
			if left {
				if !right {
					e.next = vote{}
				}
				events = append(events, e)
			}
		}
	}
	timeline := groupEvents(events)
	h, _ := timeline.fold()
	guaranteed, _ := timeline.guaranteesExact(resolved)
	h.project(resolved, guaranteed, out)
}

// Pin both successful and failed comparisons for one record in this
// snapshot. Every later act and the final member view use these same facts.
type resolvedUses map[string][]DigestUse

func (resolved resolvedUses) lookup(s evidenceSnapshot, r *Record, d string) []DigestUse {
	if !sha256Hex.MatchString(d) {
		return nil
	}
	if _, ok := resolved[d]; !ok {
		resolved[d] = s.Catalog.Uses(d, s.Repo, r)
	}
	return resolved[d]
}

// Only two independently bound copies can narrow the set of locations.
// One missing or unbound copy leaves both admissible issues possible.
func (s evidenceSnapshot) locations(source string, a act, gaps ReasonSet) map[string]bool {
	locations := map[string]bool{}
	for _, issue := range []string{a.Current.Issue, a.Attested.Issue} {
		if !s.bound(issue) {
			gaps[Reason{"issue_binding", issue}] = struct{}{}
			locations[source] = true
			if s.designated() && s.Designation.Issue != "" {
				locations[s.Designation.Issue] = true
			}
		} else if issue == source || issue == s.Designation.Issue || !s.bound(source) || !s.designated() {
			locations[issue] = true
		}
	}
	return locations
}

// Within the possible locations, only a known envelope can narrow placement.
func (s evidenceSnapshot) placed(issue string, uses []DigestUse) bool {
	if len(uses) == 0 {
		return true
	}
	u := uses[0]
	switch u.Version {
	case statementVersion:
		return u.Repository == s.Repo && issue == u.Issue
	case manifestVersion:
		return s.designated() && issue == s.Designation.Issue
	default:
		return true
	}
}

func (s evidenceSnapshot) foreignBatch(uses []DigestUse) bool {
	return len(uses) > 0 && uses[0].Version == manifestVersion && !slices.ContainsFunc(uses, func(u DigestUse) bool {
		return u.Class == Unknown || u.Repository == s.Repo
	})
}

// Reconcile by enclosing object before comparing members. In particular a
// stale approval may be the necessary predecessor of a current replacement.
type vote struct{ issue, digest string }
type event struct {
	id                int
	at                time.Time
	ordered, additive bool
	action            string
	old, next         vote
	gaps              ReasonSet
}

// An entry is a possible vote. Live evidence with doubt may have been
// removed. A possible addition alone has doubt but no live evidence.
// Each route records a sufficient set of spent transfers. At a join,
// needing U or V does not mean that both are available again.
type support struct {
	live   bool
	doubt  ReasonSet
	routes []spent
}

type spent map[int]bool

// A route with fewer prerequisites permits every continuation of a
// superset. Keep only incomparable sets, never the orders producing them.
func (used spent) subset(other spent) bool {
	for id := range used {
		if !other[id] {
			return false
		}
	}
	return true
}

func (v *support) mergeRoute(used spent) bool {
	if slices.ContainsFunc(v.routes, func(r spent) bool { return r.subset(used) }) {
		return false
	}
	v.routes = append(slices.DeleteFunc(v.routes, used.subset), used)
	return true
}

type history map[vote]support

type reconciliation struct {
	votes history
	// Direct gaps are reported even without a predecessor, but an
	// unproven removal cannot itself supply one for a later change.
	pending map[vote]ReasonSet
	// Keep simultaneous verified alternatives distinct from grants.
	alternatives map[vote]map[*consumers]bool
}

func (h reconciliation) project(resolved map[string][]DigestUse, guaranteed bool, out *Authority) {
	competition := map[*consumers]map[string]bool{}
	for k, groups := range h.alternatives {
		for group := range groups {
			if competition[group] == nil {
				competition[group] = map[string]bool{}
			}
			for _, u := range resolved[k.digest] {
				if u.Class == Exact || u.Class == Competitor {
					competition[group][u.MemberDigest] = true
				}
			}
		}
	}
	for k, gaps := range h.pending {
		for _, u := range resolved[k.digest] {
			if u.Class == Exact || u.Class == Competitor {
				maps.Copy(out.Incomplete, gaps)
			}
		}
	}
	for k, v := range h.votes {
		competing := ReasonSet{}
		for group := range h.alternatives[k] {
			if len(competition[group]) > 1 {
				competing[group.order] = struct{}{}
			}
		}
		for _, u := range resolved[k.digest] {
			if u.Class != Exact && u.Class != Competitor {
				continue
			}
			if v.live || len(competing) > 0 || guaranteed && u.Class == Exact {
				out.Live[u.MemberDigest] = u.Class
			}
			for reason := range v.doubt {
				if guaranteed && u.Class == Exact && reason.Code == "unproven_order" {
					continue
				}
				if _, ok := competing[reason]; !ok {
					out.Incomplete[reason] = struct{}{}
				}
			}
		}
	}
}

// Group every possible consumer before transferring the first vote.
// A definite change consumes an existing vote in every order, but can
// guarantee a successor only if every possible consumer agrees.
type consumers struct {
	order    Reason
	edges    []event
	required bool
	gaps     ReasonSet
	distinct map[string]bool // successor digest to verification, empty for withdrawal
}

type changes map[vote]*consumers

func (m changes) include(e event) {
	if e.additive {
		return
	}
	c := m[e.old]
	if c == nil {
		c = &consumers{order: Reason{"unproven_order", e.old.digest}, gaps: ReasonSet{}, distinct: map[string]bool{}}
		m[e.old] = c
	}
	// Equivalent verified consumers have one outcome and one transfer.
	verified := len(e.gaps) == 0
	if verified && c.distinct[e.next.digest] {
		return
	}
	c.distinct[e.next.digest] = c.distinct[e.next.digest] || verified
	c.edges = append(c.edges, e)
	c.required = c.required || verified
	maps.Copy(c.gaps, e.gaps)
	if e.action != "replace" {
		// An ambiguous action might withdraw instead of replacing.
		c.distinct[""] = c.distinct[""] || verified
	}
}

// Merge possible additions without weakening an independent grant.
// Within a group a fact changes only on first arrival, a new original
// cause, or discovery of a new minimal set of prerequisites.
func (h history) add(k vote, v support) bool {
	old, ok := h[k]
	if !ok || len(v.doubt) == 0 && len(old.doubt) != 0 {
		h[k] = v
		return true
	}
	if len(old.doubt) == 0 && len(v.doubt) > 0 {
		return false
	}
	n := len(old.doubt)
	maps.Copy(old.doubt, v.doubt)
	changed := n != len(old.doubt)
	for _, route := range v.routes {
		changed = old.mergeRoute(route) || changed
	}
	h[k] = old
	return changed
}

func (v *support) question(gaps ReasonSet) {
	if v.doubt == nil {
		v.doubt = ReasonSet{}
	}
	maps.Copy(v.doubt, gaps)
}

func (v support) through(e event, gaps ReasonSet, initial bool) (support, bool) {
	if e.next.digest == "" {
		return support{}, false
	}
	next := support{doubt: maps.Clone(gaps)}
	next.question(v.doubt)
	for _, route := range v.routes {
		if route[e.id] {
			continue
		}
		// Keep the initial consumer and every unordered transfer. Within
		// tied closure a repeated edge only retraces a cycle, reaching
		// the same vote with a superset of its existing prerequisites.
		if initial || !e.ordered {
			used := spent{e.id: true}
			maps.Copy(used, route)
			route = used
		}
		next.routes = append(next.routes, route)
	}
	return next, len(next.routes) > 0
}

func (h reconciliation) note(k vote, gaps ReasonSet) {
	if h.pending[k] == nil {
		h.pending[k] = ReasonSet{}
	}
	maps.Copy(h.pending[k], gaps)
}

func (h reconciliation) step(group, unordered []event) int {
	m := changes{}
	add := history{}
	for _, e := range group {
		if e.action != "withdraw" && e.action != "replace" {
			add.add(e.old, support{live: len(e.gaps) == 0, doubt: maps.Clone(e.gaps), routes: []spent{nil}})
		}
		m.include(e)
	}
	// Clear displaced evidence before recording any new alternatives.
	for k, c := range m {
		if c.required {
			delete(h.alternatives, k)
			delete(h.pending, k)
		}
	}
	for k, c := range m {
		v, present := h.votes[k]
		if !present {
			if len(c.gaps) > 0 {
				h.note(k, c.gaps)
				// Without a predecessor only the act naming a target
				// can introduce a direct gap there.
				for _, e := range c.edges {
					h.note(e.next, e.gaps)
				}
			}
			continue
		}
		if c.required {
			delete(h.votes, k)
		} else {
			remaining := v
			remaining.doubt = maps.Clone(v.doubt)
			remaining.question(c.gaps)
			h.votes[k] = remaining
		}
		tie := c.required && len(c.distinct) > 1
		for _, e := range c.edges {
			next, ok := v.through(e, c.gaps, true)
			if !ok {
				continue
			}
			if tie {
				next.doubt[c.order] = struct{}{}
				if len(e.gaps) == 0 && len(v.doubt) == 0 {
					if h.alternatives[e.next] == nil {
						h.alternatives[e.next] = map[*consumers]bool{}
					}
					h.alternatives[e.next][c] = true
				}
			} else if c.required && len(v.doubt) == 0 {
				next.live = true
				next.doubt = nil
			}
			add.add(e.next, next)
		}
	}
	// An unordered change can intervene between two tied transfers.
	for _, e := range unordered {
		m.include(e)
	}
	return h.propagate(add, m)
}

// An arrival may precede or follow any consumer in this group. Transfer
// only new facts. Even a cycle can introduce at most one copy of each
// original cause per vote and interval. Each subset of unordered acts
// per initial consumer can improve a vote at most once.
func (h reconciliation) propagate(initial history, m changes) int {
	add := history{}
	var queue []vote
	push := func(k vote, v support) {
		if c := m[k]; c != nil {
			v.question(c.gaps)
			if slices.ContainsFunc(c.edges, func(e event) bool {
				return len(e.gaps) == 0 && slices.ContainsFunc(v.routes, func(r spent) bool { return !r[e.id] })
			}) {
				v.doubt[c.order] = struct{}{}
			}
		}
		if add.add(k, v) && m[k] != nil {
			queue = append(queue, k)
		}
	}
	for k, v := range initial {
		// Retire earlier dated doubt before applying this group's
		// consumers. Neither tied nor unordered losses are settled.
		if v.live {
			delete(h.votes, k)
			delete(h.pending, k)
		}
		push(k, v)
	}
	for i := 0; i < len(queue); i++ {
		k := queue[i]
		v := add[k]
		for _, e := range m[k].edges {
			if next, ok := v.through(e, e.gaps, false); ok {
				push(e.next, next)
			}
		}
	}
	for k, v := range add {
		// Dated transfers cannot recur outside this group. Retain only
		// the unordered prerequisites across the interval boundary.
		routes := v.routes
		v.routes = nil
		for _, route := range routes {
			maps.DeleteFunc(route, func(id int, _ bool) bool { return id >= 0 })
			v.mergeRoute(route)
		}
		h.votes.add(k, v)
	}
	return len(queue)
}

type timeline struct {
	groups    [][]event
	unordered []event
}

func groupEvents(events []event) timeline {
	var t timeline
	var dated []event
	for i, e := range events {
		e.id = i
		if e.ordered {
			dated = append(dated, e)
		} else {
			e.id = -i - 1
			t.unordered = append(t.unordered, e)
		}
	}
	slices.SortFunc(dated, func(a, b event) int { return a.at.Compare(b.at) })
	for len(dated) > 0 {
		n := 1
		for n < len(dated) && dated[0].at.Equal(dated[n].at) {
			n++
		}
		t.groups = append(t.groups, coalesceTransfers(dated[:n]))
		dated = dated[n:]
	}
	return t
}

// A verified transfer settles an identical optional transfer at the
// same instant. Both passes must see the same set of possible outcomes.
func coalesceTransfers(group []event) []event {
	verified := map[[2]vote]bool{}
	for _, e := range group {
		if e.action == "replace" && len(e.gaps) == 0 {
			verified[[2]vote{e.old, e.next}] = true
		}
	}
	return slices.DeleteFunc(group, func(e event) bool {
		if e.action == "replace" && verified[[2]vote{e.old, e.next}] && len(e.gaps) == 1 {
			for gap := range e.gaps {
				return gap.Code == "seat_interval"
			}
		}
		return false
	})
}

func (t timeline) fold() (reconciliation, int) {
	h := reconciliation{history{}, map[vote]ReasonSet{}, map[vote]map[*consumers]bool{}}
	visits := h.step(t.unordered, nil)
	for _, group := range t.groups {
		visits += h.step(group, t.unordered)
		visits += h.step(t.unordered, nil)
	}
	return h, visits
}

// Follow guaranteed support backwards, independently of the forward
// evidence and causes. Two routes may converge on the same member even
// when neither intermediate envelope is guaranteed. A vote entering a
// group must survive every possible first consumer and every subsequent
// tied transfer. A new approval can also be last, so it must be sufficient
// without any of the group's transfers.
func (t timeline) guaranteesExact(resolved map[string][]DigestUse) (bool, int) {
	visits := 0
	good := map[vote]bool{}
	for _, group := range t.groups {
		for _, e := range group {
			for _, k := range []vote{e.old, e.next} {
				good[k] = slices.ContainsFunc(resolved[k.digest], func(u DigestUse) bool { return u.Class == Exact })
			}
		}
	}
	for _, group := range slices.Backward(t.groups) {
		parents := map[vote][]vote{}
		required := map[vote]bool{}
		bad := map[vote]bool{}
		var queue []vote
		reject := func(k vote) {
			if !bad[k] {
				bad[k] = true
				queue = append(queue, k)
			}
		}
		for _, e := range slices.Concat(group, t.unordered) {
			if e.additive {
				continue
			}
			// Withdrawal has no successor, so it always fails this
			// test. Only proven transfers can establish a route.
			if len(e.gaps) > 0 || !good[e.next] {
				reject(e.old)
				continue
			}
			required[e.old] = true
			parents[e.next] = append(parents[e.next], e.old)
		}
		for i := 0; i < len(queue); i++ {
			for _, k := range parents[queue[i]] {
				reject(k)
			}
		}
		visits += len(queue)
		for _, e := range group {
			if e.additive && len(e.gaps) == 0 && good[e.old] && !bad[e.old] {
				return true, visits
			}
		}
		maps.Copy(good, required)
		for k := range bad {
			delete(good, k)
		}
	}
	return false, visits
}
