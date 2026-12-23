package adrclause

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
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
	return verifyWithLimits(ctx, repo, at, provider, archive, productionLimits())
}

func verifyWithLimits(ctx context.Context, repo Repository, at time.Time, provider EvidenceProvider, archive Archive, limits historyLimits) map[string]Authority {
	authority, _, _ := verifySnapshot(ctx, repo, at, provider, archive, limits)
	return authority
}

// Approvals, checks and rulings share one pinned inventory. A failed
// envelope supplies only its causes, independently of per-record gaps.
func verifySnapshot(ctx context.Context, repo Repository, at time.Time, provider EvidenceProvider, archive Archive, limits historyLimits) (map[string]Authority, evidenceSnapshot, []string) {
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
		guaranteed := false
		if len(gaps) == 0 {
			guaranteed = s.evaluate(ctx, r, &out, limits)
		}
		exact := false
		for _, class := range out.Live {
			exact = exact || class == Exact
		}
		if !exact {
			out.Incomplete[Reason{"missing_exact", id}] = struct{}{}
		}
		out.Manual = guaranteed && len(out.Incomplete) == 0 && len(out.Conflict) == 0
		result[id] = out
	}
	if len(gaps) != 0 {
		return result, evidenceSnapshot{}, gaps
	}
	return result, s, nil
}

// An issue with incomplete pagination can still provide positive evidence.
// An unbound issue cannot. Both inventories are required even on a hit.
func (s evidenceSnapshot) evaluate(ctx context.Context, r *Record, out *Authority, limits historyLimits) bool {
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

	resolved, events := s.events(r, out)
	var complete []reconciliation
	guaranteed := false
	for _, part := range components(events) {
		impact := assess(part, resolved, r.Declaration == nil)
		t := groupEvents(part)
		b := historyBudget{ctx: ctx, limits: limits}
		h, grant, ok := t.prove(&b, resolved)
		if !ok {
			if impact != nil {
				out.Incomplete[Reason{"history_limit", r.Index.ID}] = struct{}{}
				maps.Copy(out.Incomplete, impact)
			}
			continue
		}
		complete = append(complete, h)
		guaranteed = guaranteed || grant
	}
	// First collect independent current members. A fork cannot supply
	// its own opposition via a different branch or another possible vote.
	direct := ReasonSet{}
	for _, h := range complete {
		for k, v := range h.votes {
			for _, u := range resolved[k.digest] {
				if currentMember(u) && (v.live || v.transfer != noTransfer || h.certain[u.MemberDigest] || guaranteed && u.Class == Exact) {
					direct[Reason{"competing_approval", u.MemberDigest}] = struct{}{}
				}
			}
		}
	}
	regionVotes := maps.Clone(direct)
	for _, h := range complete {
		h.project(guaranteed, r.Declaration == nil, out, direct, regionVotes)
	}
	if len(regionVotes) > 1 {
		maps.Copy(out.Conflict, regionVotes)
	}
	return guaranteed
}

func (s evidenceSnapshot) events(r *Record, out *Authority) (resolvedUses, []event) {
	resolved := resolvedUses{}
	var events []event
	seen := map[act]bool{}
	for index, a := range s.Acts {
		proof := s.verifyAct(a)
		if proof.ignore {
			continue
		}
		// Redelivery cannot supply a second spend. Compare the entire
		// observation so conflicting evidence under one ID survives.
		ordered := proof.ordered && a.Current.At.Equal(a.Attested.At)
		if !ordered {
			if seen[a] {
				continue
			}
			seen[a] = true
		}
		old, next := resolved.lookup(s, r, a.Digest), resolved.lookup(s, r, a.Replacement)
		locations := s.locations(r.Issue, a, &proof)
		for issue := range locations {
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
				source: index, comment: a.Current.ID, seatOnly: proof.seatOnly,
				at: a.Current.At, ordered: ordered,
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
					// A verified current H is enough to retire a predecessor
					// even when missing declaration bytes prevent an exact match.
					if u.Class == Unknown && !regionOnly(u) {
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
	return resolved, events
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
func (s evidenceSnapshot) locations(source string, a act, proof *actProof) map[string]bool {
	locations := map[string]bool{}
	for _, issue := range []string{a.Current.Issue, a.Attested.Issue} {
		if !s.bound(issue) {
			proof.gaps[Reason{"issue_binding", issue}] = struct{}{}
			proof.seatOnly = false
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
	id, source        int
	comment           string
	seatOnly          bool
	at                time.Time
	ordered, additive bool
	action            string
	old, next         vote
	gaps              ReasonSet
}

// A possible loss leaves a verified competitor visible but cannot prove
// its next successor. Neither state grants an exact member.
type transferProof uint8

const (
	noTransfer transferProof = iota
	contestedTransfer
	confirmedTransfer
)

// An entry is a possible vote. Live evidence with doubt may have been
// removed. A possible addition alone has doubt but no live evidence.
// Each route records a sufficient set of spent transfers. At a join,
// needing U or V does not mean that both are available again.
type support struct {
	live     bool
	transfer transferProof
	doubt    ReasonSet
	routes   []spent
}

func (v *support) contestTransfer(b *historyBudget) {
	if v.transfer == confirmedTransfer {
		b.take(1, 0)
		v.transfer = contestedTransfer
	}
}

func regionOnly(u DigestUse) bool {
	_, ok := u.Reasons[Reason{"unknown_declaration", u.MemberDigest}]
	return ok
}

// compare checks the entire binding key before comparing candidate bytes.
func currentMember(u DigestUse) bool {
	return u.Class == Exact || u.Class == Competitor || regionOnly(u)
}

// Connect the two ends of a transfer and every admissible interpretation
// of the same act. The empty destination of a withdrawal is never a vertex.
func components(events []event) [][]event {
	byVote := map[vote][]int{}
	byAct := map[int][]int{}
	for i, e := range events {
		byAct[e.source] = append(byAct[e.source], i)
		byVote[e.old] = append(byVote[e.old], i)
		if e.next.digest != "" {
			byVote[e.next] = append(byVote[e.next], i)
		}
	}
	var parts [][]event
	seen := make([]bool, len(events))
	for i := range events {
		if seen[i] {
			continue
		}
		var part []event
		queue := []int{i}
		for j := 0; j < len(queue); j++ {
			n := queue[j]
			if seen[n] {
				continue
			}
			seen[n] = true
			e := events[n]
			part = append(part, e)
			queue = append(queue, byAct[e.source]...)
			delete(byAct, e.source)
			for _, k := range []vote{e.old, e.next} {
				if k.digest != "" || k == e.old {
					queue = append(queue, byVote[k]...)
					delete(byVote, k)
				}
			}
		}
		parts = append(parts, part)
	}
	return parts
}

// On exhaustion discard both proofs. This independent, linear reachability
// scan deliberately ignores chronology and consumption. It can only add
// uncertainty. A disconnected stale history cannot contest a current vote.
func assess(events []event, resolved resolvedUses, missing bool) ReasonSet {
	next := map[vote][]vote{}
	seen := map[vote]bool{}
	var queue []vote
	causes := ReasonSet{}
	seed := func(k vote) {
		if !seen[k] {
			seen[k] = true
			queue = append(queue, k)
		}
	}
	for _, e := range events {
		maps.Copy(causes, e.gaps)
		if e.action != "withdraw" && e.action != "replace" {
			seed(e.old)
		}
		if e.next.digest != "" {
			next[e.old] = append(next[e.old], e.next)
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, k := range next[queue[i]] {
			seed(k)
		}
	}
	// Direct, unresolved acts can leave pending causes even when
	// the old vote cannot be reached. They do not seed transfers.
	for _, e := range events {
		if len(e.gaps) > 0 {
			seen[e.old], seen[e.next] = true, true
		}
	}
	relevant := false
	for k := range seen {
		for _, u := range resolved[k.digest] {
			if u.Class == Exact || u.Class == Competitor {
				relevant = true
			}
			if missing && (u.Class == Stale || regionOnly(u)) {
				maps.Copy(causes, u.Reasons)
				relevant = true
			}
		}
	}
	if relevant {
		return causes
	}
	return nil
}

func compareVotes(a, b vote) int {
	return cmp.Or(strings.Compare(a.issue, b.issue), strings.Compare(a.digest, b.digest))
}

func compareEvents(a, b event) int {
	byValue := cmp.Or(a.at.Compare(b.at), compareVotes(a.old, b.old), compareVotes(a.next, b.next),
		strings.Compare(a.action, b.action), strings.Compare(a.comment, b.comment), cmp.Compare(len(a.gaps), len(b.gaps)))
	if byValue != 0 {
		return byValue
	}
	// Same comment ID with different proof defects.
	reasonOrder := func(a, b Reason) int {
		return cmp.Or(strings.Compare(a.Code, b.Code), strings.Compare(a.CauseID, b.CauseID))
	}
	return slices.CompareFunc(slices.SortedFunc(maps.Keys(a.gaps), reasonOrder), slices.SortedFunc(maps.Keys(b.gaps), reasonOrder), reasonOrder)
}

// Input grouping, sorting and the fallback scan are polynomial in the
// supplied events and members. For each connected component all passes
// together get one nonrenewable allowance. Slots count logical entries
// (including temporary maps, slice capacities and spent words), not bytes.
// Cumulative allocation bounds peak retained space even if nothing dies.
// Each slot also costs work, as do reads, comparisons, copies and unions.
type historyLimits struct{ routes, slots, work int }

func productionLimits() historyLimits { return historyLimits{64, 1 << 18, 1 << 22} }

type historyCounts struct {
	work, slots, peakRoutes, attempts, discarded, comparisons, words, copies, unions, queued, reverse int
}
type historyBudget struct {
	ctx    context.Context
	limits historyLimits
	historyCounts
}

// Fail atomically even deep inside a subset scan. Only prove catches this
// particular budget's stop signal. Check each debit before the operation.
func (b *historyBudget) take(work, slots int) {
	if b.ctx.Err() != nil || slots > b.limits.slots-b.slots || work > b.limits.work-b.work-slots {
		panic(b)
	}
	b.work += work + slots
	b.slots += slots
}

func (t timeline) prove(b *historyBudget, resolved resolvedUses) (h reconciliation, grant, complete bool) {
	defer func() {
		if stop := recover(); stop != nil {
			if stop != b {
				panic(stop)
			}
			h, grant, complete = reconciliation{}, false, false
		}
	}()
	h = t.fold(b, resolved)
	grant = t.guaranteesExact(b, resolved)
	if h.certain != nil {
		h.confirmMembers(t)
	}
	return h, grant, true
}

// Explicit growth charges the entire new backing array and the copy,
// including discarded buffers. No implicit reallocations in the search.
func extend[T any](b *historyBudget, s []T, x T) []T {
	b.take(1, 0)
	if len(s) == cap(s) {
		n := len(s) + 1
		b.take(len(s), n)
		b.take(0, len(s))
		dst := make([]T, len(s), n+len(s))
		copy(dst, s)
		s = dst
	}
	return append(s, x)
}

func (b *historyBudget) union(dst, src ReasonSet) ReasonSet {
	if dst == nil {
		b.take(0, 1)
		dst = ReasonSet{}
	}
	b.take(len(src), len(src))
	b.unions += len(src)
	maps.Copy(dst, src)
	return dst
}

type spent []uint64

func (b *historyBudget) has(route spent, id int) bool {
	b.take(1, 0)
	b.words++
	return id/64 < len(route) && route[id/64]&(uint64(1)<<(id%64)) != 0
}

func (b *historyBudget) spend(route spent, id int) spent {
	n := max(len(route), id/64+1)
	b.take(len(route), n)
	b.copies += len(route)
	dst := make(spent, n)
	copy(dst, route)
	dst[id/64] |= uint64(1) << (id % 64)
	return dst
}

// Truncating the dated
// suffix may leave zero words, so compare the actual bits.
func (b *historyBudget) subset(used, other spent) bool {
	b.take(1, 0)
	b.comparisons++
	for i := range used {
		b.take(2, 0)
		b.words += 2
		var available uint64
		if i < len(other) {
			available = other[i]
		}
		if used[i]&^available != 0 {
			return false
		}
	}
	return true
}

// Keep incomparable minimal sets. Never intersect the requirements of
// two paths or select a favorite. Even unsuccessful attempts cost work.
func (v *support) mergeRoute(b *historyBudget, used spent) bool {
	b.take(1, 0)
	b.attempts++
	for _, r := range v.routes {
		if b.subset(r, used) {
			b.discarded++
			return false
		}
	}
	kept := v.routes[:0]
	for _, r := range v.routes {
		if !b.subset(used, r) {
			b.take(1, 0)
			kept = append(kept, r)
		}
	}
	if len(kept) >= b.limits.routes {
		panic(b)
	}
	v.routes = extend(b, kept, used)
	b.peakRoutes = max(b.peakRoutes, len(v.routes))
	return true
}

type history map[vote]support

type reconciliation struct {
	resolved  resolvedUses
	votes     history
	b         *historyBudget
	keys      []vote
	keepWords int
	// Direct gaps are reported even without a predecessor, but an
	// unproven removal cannot itself supply one for a later change.
	pending map[vote]ReasonSet
	// Independent member proof after a fork. Never supplies a grant.
	certain map[string]bool
	// Keep simultaneous verified alternatives distinct from grants.
	forks        []*forkProof
	alternatives map[vote][]*forkProof
}

func (h reconciliation) project(guaranteed, missing bool, out *Authority, direct, regionVotes ReasonSet) {
	resolved := h.resolved
	for k, gaps := range h.pending {
		for _, u := range resolved[k.digest] {
			if u.Class == Exact || u.Class == Competitor || missing && (u.Class == Stale || regionOnly(u)) {
				maps.Copy(out.Incomplete, gaps)
			}
		}
	}
	for k, v := range h.votes {
		competing := ReasonSet{}
		for _, group := range h.alternatives[k] {
			if group.contests(direct) {
				competing[group.order] = struct{}{}
			}
		}
		for _, u := range resolved[k.digest] {
			if missing && u.Class == Stale {
				maps.Copy(out.Incomplete, u.Reasons)
				maps.Copy(out.Incomplete, v.doubt)
			}
			if !currentMember(u) {
				continue
			}
			certain := h.certain[u.MemberDigest] || guaranteed && u.Class == Exact
			if len(competing) > 0 {
				regionVotes[Reason{"competing_approval", u.MemberDigest}] = struct{}{}
			}
			if missing {
				maps.Copy(out.Incomplete, u.Reasons)
			} else if v.live || certain || len(competing) > 0 || v.transfer != noTransfer && u.Class == Competitor {
				out.Live[u.MemberDigest] = u.Class
			}
			for reason := range v.doubt {
				if certain && reason.Code == "unproven_order" {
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

func (m changes) include(b *historyBudget, e event) {
	b.take(1, 0)
	if e.additive {
		return
	}
	c := m[e.old]
	if c == nil {
		b.take(0, 4)
		c = &consumers{order: Reason{"unproven_order", e.old.digest}, gaps: ReasonSet{}, distinct: map[string]bool{}}
		m[e.old] = c
	}
	// Equivalent verified consumers have one outcome and one transfer.
	verified := len(e.gaps) == 0
	if verified && c.distinct[e.next.digest] {
		return
	}
	b.take(1, 1)
	c.distinct[e.next.digest] = c.distinct[e.next.digest] || verified
	c.edges = extend(b, c.edges, e)
	c.required = c.required || verified
	b.union(c.gaps, e.gaps)
	if e.action != "replace" {
		// An ambiguous action might withdraw instead of replacing.
		b.take(1, 1)
		c.distinct[""] = c.distinct[""] || verified
	}
}

// Merge possible additions without weakening an independent grant.
// Within a group a fact changes only on first arrival, a new original
// cause, or discovery of a new minimal set of prerequisites.
func (h history) add(b *historyBudget, k vote, v support) bool {
	b.take(1, 1)
	old, ok := h[k]
	if !ok || len(v.doubt) == 0 && len(old.doubt) != 0 {
		h[k] = v
		return true
	}
	if len(old.doubt) == 0 && len(v.doubt) > 0 {
		return false
	}
	n := len(old.doubt)
	// Only a later group can use the stronger proof.
	b.take(1, 0)
	old.transfer = max(old.transfer, v.transfer)
	b.union(old.doubt, v.doubt)
	changed := n != len(old.doubt)
	for _, route := range v.routes {
		changed = old.mergeRoute(b, route) || changed
	}
	h[k] = old
	return changed
}

func (v support) through(b *historyBudget, e event, gaps ReasonSet, initial bool) (support, bool) {
	b.take(1, 0)
	if e.next.digest == "" {
		return support{}, false
	}
	next := support{doubt: b.union(nil, gaps)}
	b.union(next.doubt, v.doubt)
	for _, route := range v.routes {
		if b.has(route, e.id) {
			continue
		}
		// After the first tied consumer a repeated dated edge only
		// retraces a cycle. Unordered edges span interval boundaries.
		if initial || !e.ordered {
			route = b.spend(route, e.id)
		}
		next.routes = extend(b, next.routes, route)
	}
	return next, len(next.routes) > 0
}

func (h reconciliation) note(k vote, gaps ReasonSet) {
	h.b.take(1, 1)
	h.pending[k] = h.b.union(h.pending[k], gaps)
}

type forkEnd struct {
	key  vote
	sole string // empty when multiple current members survive
}

// A proof belongs to one confirmed fork, never to the merged vote at a
// destination. Each endpoint is necessary. A retired or unverified path
// ends the whole proof, even if other paths have already converged.
type forkProof struct {
	order Reason
	ends  []forkEnd
	// A member alone on any branch cannot independently oppose that
	// branch. Simultaneous verified alternatives are a separate conflict
	// until a further transfer changes one of them.
	alone           map[string]bool
	first           string
	distinct, moved bool
}

func (f *forkProof) contests(direct ReasonSet) bool {
	if !f.moved && f.distinct {
		return true
	}
	// With two independent members every nonempty endpoint opposes
	// at least one of them. With one, every branch must oppose it.
	if len(direct) == 1 {
		for r := range direct {
			return !f.alone[r.CauseID]
		}
	}
	return len(direct) > 1
}

func (f *forkProof) observe(h *reconciliation, end *forkEnd) bool {
	b := h.b
	b.take(1, 0)
	var sole string
	for _, u := range h.resolved[end.key.digest] {
		b.take(1, 0)
		if !currentMember(u) {
			continue
		}
		b.take(2, 0) // member identity and singleton comparisons
		if f.first == "" {
			f.first = u.MemberDigest
		}
		f.distinct = f.distinct || f.first != u.MemberDigest
		// Manifest members are distinct by construction.
		if sole != "" {
			return true
		}
		sole = u.MemberDigest
	}
	if sole == "" {
		return false
	}
	b.take(1, 1) // reserve the singleton index entry if this endpoint survives
	end.sole = sole
	return true
}

// Entering votes must meet a first required consumer. An arrival can
// instead follow all its consumers, or precede any still unspent one.
// Consequently only arrivals can share minimal spent sets: they can all
// stop, and a smaller set permits every continuation of a larger one.
// Uncorroborated (including undated) changes cannot carry this proof.
// The ordinary history retains possible support and its original causes.
func (f *forkProof) advance(h *reconciliation, m changes, initial bool) bool {
	type arrival struct {
		key  vote
		used spent
	}
	b := h.b
	b.take(1, 2)
	seen := history{}
	terminal := map[vote]bool{}
	var queue []arrival
	var ends []forkEnd
	stop := func(end forkEnd) {
		b.take(1, 0)
		if !terminal[end.key] {
			b.take(0, 1)
			terminal[end.key] = true
			ends = extend(b, ends, end)
		}
	}
	follow := func(c *consumers, used spent, first bool) bool {
		b.take(1, 0)
		if _, loss := c.distinct[""]; loss {
			return false
		}
		for _, e := range c.edges {
			b.take(1, 0)
			if b.has(used, e.id) {
				continue
			}
			b.take(2, 0) // verified destination and self replacement
			if !c.distinct[e.next.digest] {
				return false
			}
			// A self replacement cannot change the endpoint or prevent
			// another required consumer from running.
			if e.next == e.old && len(c.distinct) > 1 {
				continue
			}
			f.moved = f.moved || !first
			b.take(1, 1)
			v := seen[e.next]
			route := b.spend(used, e.id)
			if v.mergeRoute(b, route) {
				seen[e.next] = v
				queue = extend(b, queue, arrival{e.next, route})
				b.queued++
			}
		}
		return true
	}
	for _, end := range f.ends {
		b.take(1, 0)
		if c := m[end.key]; c == nil {
			stop(end)
		} else if !follow(c, nil, initial) {
			return false
		}
	}
	for i := 0; i < len(queue); i++ {
		b.take(1, 0)
		a := queue[i]
		end := forkEnd{key: a.key}
		if !f.observe(h, &end) {
			return false
		}
		stop(end)
		if c := m[a.key]; c != nil && !follow(c, a.used, false) {
			return false
		}
	}
	f.ends = ends
	return true
}

func (h *reconciliation) step(group, unordered []event) {
	b := h.b
	b.take(1, 2)
	m := changes{}
	add := history{}
	for _, e := range group {
		b.take(1, 0)
		if e.action != "withdraw" && e.action != "replace" {
			seed := support{live: len(e.gaps) == 0, doubt: b.union(nil, e.gaps)}
			seed.mergeRoute(b, nil)
			add.add(b, e.old, seed)
		}
		m.include(b, e)
	}
	prior := len(h.forks)
	// Clear displaced evidence before recording any new alternatives.
	for _, k := range h.keys {
		b.take(1, 0)
		c := m[k]
		if c != nil && c.required {
			delete(h.pending, k)
		}
	}
	for _, k := range h.keys {
		b.take(1, 0)
		c := m[k]
		if c == nil {
			continue
		}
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
			remaining.contestTransfer(b)
			remaining.doubt = b.union(nil, v.doubt)
			b.union(remaining.doubt, c.gaps)
			h.votes[k] = remaining
		}
		// A verified transfer can establish the predecessor even when a
		// redundant act leaves an unresolved cause. Preserve that evidence
		// for competition alone, including when the next transfers tie.
		confirmed := v.transfer == confirmedTransfer || v.live && len(v.doubt) == 0
		tie := c.required && len(c.distinct) > 1
		if tie && confirmed {
			if h.certain == nil {
				b.take(0, 1)
				h.certain = map[string]bool{}
			}
			b.take(1, 3)
			h.forks = extend(b, h.forks, &forkProof{order: c.order, ends: []forkEnd{{key: k}}, alone: map[string]bool{}})
		}
		for _, e := range c.edges {
			next, ok := v.through(b, e, c.gaps, true)
			if !ok {
				continue
			}
			if tie {
				b.take(1, 1)
				next.doubt[c.order] = struct{}{}
			} else if c.required {
				// Every possible consumer names this successor, including a
				// verified one. Keep the gaps even when the outcome is known.
				b.take(1, 0)
				if len(next.doubt) == 0 {
					next.live = true
					next.doubt = nil
				} else if confirmed {
					next.transfer = confirmedTransfer
				}
			}
			add.add(b, e.next, next)
		}
	}
	// An unordered change can intervene between two tied transfers.
	for _, e := range unordered {
		m.include(b, e)
	}
	if len(m) > 0 {
		kept := h.forks[:0]
		for i, f := range h.forks {
			b.take(1, 0)
			if f.advance(h, m, i >= prior) {
				b.take(1, 0)
				kept = append(kept, f)
			}
		}
		h.forks = kept
	}
	h.propagate(add, m)
}

// An arrival may precede or follow any consumer in this group. Transfer
// only new facts. Even a cycle can introduce at most one copy of each
// original cause per vote and interval. Each subset of unordered acts
// per initial consumer can improve a vote at most once.
func (h reconciliation) propagate(initial history, m changes) {
	b := h.b
	b.take(1, 1)
	add := history{}
	var queue []vote
	push := func(k vote, v support) {
		if c := m[k]; c != nil {
			v.contestTransfer(b)
			v.doubt = b.union(v.doubt, c.gaps)
			if slices.ContainsFunc(c.edges, func(e event) bool {
				b.take(1, 0)
				return len(e.gaps) == 0 && slices.ContainsFunc(v.routes, func(r spent) bool { return !b.has(r, e.id) })
			}) {
				b.take(1, 1)
				v.doubt[c.order] = struct{}{}
			}
		}
		if add.add(b, k, v) && m[k] != nil {
			queue = extend(b, queue, k)
			b.queued++
		}
	}
	for _, k := range h.keys {
		b.take(1, 0)
		v, ok := initial[k]
		if !ok {
			continue
		}
		// Retire earlier dated doubt before applying this group's
		// consumers. Neither tied nor unordered losses are settled.
		if v.live {
			delete(h.votes, k)
			delete(h.pending, k)
		}
		push(k, v)
	}
	for i := 0; i < len(queue); i++ {
		b.take(1, 0)
		k := queue[i]
		v := add[k]
		for _, e := range m[k].edges {
			if next, ok := v.through(b, e, e.gaps, false); ok {
				push(e.next, next)
			}
		}
	}
	for _, k := range h.keys {
		b.take(1, 0)
		v, ok := add[k]
		if !ok {
			continue
		}
		// Dated transfers cannot recur outside this group. Retain only
		// the unordered prerequisites across the interval boundary.
		routes := v.routes
		v.routes = nil
		for _, route := range routes {
			v.mergeRoute(b, route[:min(len(route), h.keepWords)])
		}
		h.votes.add(b, k, v)
	}
}

type timeline struct {
	keys      []vote
	keepWords int
	groups    [][]event
	unordered []event
}

func groupEvents(events []event) timeline {
	var t timeline
	var dated []event
	keys := map[vote]bool{}
	for _, e := range events {
		keys[e.old] = true
		if e.next.digest != "" {
			keys[e.next] = true
		}
	}
	t.keys = slices.SortedFunc(maps.Keys(keys), compareVotes)
	// Processing order and bit positions must be independent of input
	// order. Only facts that affect the fold need to break ties.
	slices.SortFunc(events, compareEvents)
	for _, e := range events {
		if e.ordered {
			dated = append(dated, e)
		} else {
			e.id = len(t.unordered)
			t.unordered = append(t.unordered, e)
		}
	}
	// Align the first dated bit so the whole suffix can be discarded
	// without modifying a shared set.
	t.keepWords = (len(t.unordered) + 63) / 64
	for i := range dated {
		dated[i].id = t.keepWords*64 + i
	}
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

// A verified transfer can settle seat uncertainty alone, at the same proven
// instant and location. Both passes must see the same possible outcomes.
func coalesceTransfers(group []event) []event {
	verified := map[[2]vote]bool{}
	for _, e := range group {
		if e.action == "replace" && len(e.gaps) == 0 {
			verified[[2]vote{e.old, e.next}] = true
		}
	}
	return slices.DeleteFunc(group, func(e event) bool {
		// A verified self-replacement leaves the vote unchanged in every
		// order. It cannot consume a tied withdrawal or renew the vote.
		if e.action == "replace" && e.old == e.next && len(e.gaps) == 0 {
			return true
		}
		return e.seatOnly && verified[[2]vote{e.old, e.next}]
	})
}

func (t timeline) fold(b *historyBudget, resolved resolvedUses) reconciliation {
	b.take(1, 3)
	h := reconciliation{
		resolved: resolved, votes: history{}, b: b, keys: t.keys, keepWords: t.keepWords,
		pending: map[vote]ReasonSet{}, alternatives: map[vote][]*forkProof{},
	}
	h.step(t.unordered, nil)
	for _, group := range t.groups {
		h.step(group, t.unordered)
		h.step(t.unordered, nil)
	}
	for _, f := range h.forks {
		b.take(1, 0)
		for _, end := range f.ends {
			// Reserve both the index entry and its projection, including
			// the comparison to independent members and the order cause.
			b.take(4, 2)
			// Only final endpoints can leave an independent member unopposed.
			if end.sole != "" {
				f.alone[end.sole] = true
			}
			k := end.key
			h.alternatives[k] = extend(b, h.alternatives[k], f)
		}
	}
	return h
}

// A fork can converge through a stale intermediate. That intermediate
// cannot certify a contest, but every order may independently establish
// the same final current member. Apply the reverse test to those member
// identities too, without treating any of them as an exact match.
func (h reconciliation) confirmMembers(t timeline) {
	b := h.b
	for _, k := range h.keys {
		b.take(1, 0)
		if len(h.votes[k].doubt) == 0 {
			continue
		}
		for _, u := range h.resolved[k.digest] {
			b.take(1, 0)
			if u.Class == Exact || !currentMember(u) {
				continue
			}
			if _, ok := h.certain[u.MemberDigest]; ok {
				continue
			}
			b.take(1, 1)
			h.certain[u.MemberDigest] = t.guarantees(b, h.resolved, func(other DigestUse) bool {
				return other.MemberDigest == u.MemberDigest && currentMember(other)
			})
		}
	}
}

func (t timeline) guaranteesExact(b *historyBudget, resolved resolvedUses) bool {
	return t.guarantees(b, resolved, func(u DigestUse) bool { return u.Class == Exact })
}

// Follow guaranteed support backwards, independently of the forward
// evidence and causes. Two routes may converge on the same member even
// when neither intermediate envelope is guaranteed. A vote entering a
// group must survive every possible first consumer and every subsequent
// tied transfer. A new approval can also be last, so it must be sufficient
// without any of the group's transfers.
func (t timeline) guarantees(b *historyBudget, resolved resolvedUses, matches func(DigestUse) bool) bool {
	b.take(1, 1)
	good := map[vote]bool{}
	for _, k := range t.keys {
		b.take(1, 1)
		b.take(len(resolved[k.digest]), 0)
		good[k] = slices.ContainsFunc(resolved[k.digest], matches)
	}
	for _, group := range slices.Backward(t.groups) {
		b.take(1, 3)
		parents := map[vote][]vote{}
		required := map[vote]bool{}
		bad := map[vote]bool{}
		var queue []vote
		reject := func(k vote) {
			b.take(1, 1)
			if !bad[k] {
				bad[k] = true
				queue = extend(b, queue, k)
				b.reverse++
			}
		}
		for _, batch := range [2][]event{group, t.unordered} {
			for _, e := range batch {
				b.take(1, 0)
				if e.additive {
					continue
				}
				// Withdrawal has no successor, so it always fails this
				// test. Only proven transfers can establish a route.
				if len(e.gaps) > 0 || !good[e.next] {
					reject(e.old)
					continue
				}
				b.take(1, 2)
				required[e.old] = true
				parents[e.next] = extend(b, parents[e.next], e.old)
			}
		}
		for i := 0; i < len(queue); i++ {
			b.take(1, 0)
			for _, k := range parents[queue[i]] {
				reject(k)
			}
		}
		for _, e := range group {
			b.take(1, 0)
			if e.additive && len(e.gaps) == 0 && good[e.old] && !bad[e.old] {
				return true
			}
		}
		b.take(len(required), len(required))
		b.take(len(bad), 0)
		maps.Copy(good, required)
		for k := range bad {
			delete(good, k)
		}
	}
	return false
}
