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

	resolved := map[string][]DigestUse{}
	resolve := func(d string) []DigestUse {
		if !sha256Hex.MatchString(d) {
			return nil
		}
		if _, ok := resolved[d]; !ok {
			resolved[d] = s.Catalog.Uses(d, s.Repo, r)
		}
		return resolved[d]
	}
	var events []event
	for _, a := range s.Acts {
		proof := s.verifyAct(a)
		if proof.ignore {
			continue
		}
		gaps := proof.gaps
		issue := a.Current.Issue
		old, next := resolve(a.Digest), resolve(a.Replacement)
		relevant := [2]bool{len(old) == 0, (a.Action == "replace" || a.Replacement != "") && len(next) == 0}
		if validText(issue) && issue == a.Attested.Issue {
			// Even an unknown envelope cannot apply outside both known locations.
			if s.bound(issue) && s.bound(r.Issue) && s.designated() && issue != r.Issue && issue != s.Designation.Issue {
				continue
			}
			if a.Action != "replace" && a.Replacement != "" {
				// An ambiguous action can name a relevant digest on either side.
				if !s.placed(issue, old) {
					old = nil
				}
				if !s.placed(issue, next) {
					next = nil
				}
			} else if !s.placed(issue, old) || !s.placed(issue, next) {
				continue
			}
		}
		if !s.bound(issue) {
			gaps[Reason{"issue_binding", issue}] = struct{}{}
		}
		uncertain := false
		for i, side := range [][]DigestUse{old, next} {
			for _, u := range side {
				switch u.Class {
				case Exact, Competitor:
					relevant[i] = true
				case Unknown:
					relevant[i], uncertain = true, true
					maps.Copy(out.Incomplete, u.Reasons)
				}
			}
		}
		// Keep known siblings in an approved manifest. An unresolved change,
		// however, cannot establish either displacement or a new vote.
		if uncertain && a.Action != "approve" {
			maps.Copy(out.Incomplete, gaps)
			continue
		}
		e := event{
			at: a.Current.At, ordered: proof.ordered, action: a.Action,
			old: vote{issue, a.Digest}, next: vote{issue, a.Replacement},
			additive: proof.additive,
			relevant: relevant, gaps: gaps,
		}
		events = append(events, e)
		// A moved comment proves no change, but either location may
		// have lost a predecessor. Keep their histories independent.
		if issue != a.Attested.Issue {
			e.old.issue, e.next.issue = a.Attested.Issue, a.Attested.Issue
			e.gaps = maps.Clone(gaps)
			events = append(events, e)
		}
	}
	for key := range fold(events, out.Incomplete) {
		for _, u := range resolved[key.digest] {
			if u.Class == Exact || u.Class == Competitor {
				out.Live[u.MemberDigest] = u.Class
			}
		}
	}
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

// Reconcile by enclosing object before comparing members. In particular a
// stale approval may be the necessary predecessor of a current replacement.
type vote struct{ issue, digest string }
type event struct {
	at                time.Time
	ordered, additive bool
	action            string
	old, next         vote
	relevant          [2]bool // old and next can require separate renewals
	gaps              ReasonSet
}

type doubts map[vote]ReasonSet

func (d doubts) note(key vote, reasons ReasonSet) {
	if d[key] == nil {
		d[key] = ReasonSet{}
	}
	maps.Copy(d[key], reasons)
}

func fold(events []event, gaps ReasonSet) map[vote]bool {
	live := map[vote]bool{}
	// A dated renewal settles earlier doubt but cannot establish that an
	// unordered displacement came first. Index those by predecessor before
	// considering any dated transition. An unordered successor can be
	// added again after any dated removal, even if once independently live.
	doubt, unordered, possible := doubts{}, doubts{}, doubts{}
	// Retain current vote gaps by envelope until a later proven renewal.
	pending, repeats := doubts{}, doubts{}
	dated := events[:0]
	for _, e := range events {
		if e.ordered {
			dated = append(dated, e)
			continue
		}
		if e.additive {
			if e.relevant[0] {
				repeats.note(e.old, e.gaps)
			}
			continue
		}
		if e.relevant[0] || e.relevant[1] {
			maps.Copy(gaps, e.gaps)
		}
		unordered.note(e.old, e.gaps)
		if e.next.digest != "" {
			possible.note(e.next, e.gaps)
		}
	}
	events = dated
	slices.SortFunc(events, func(a, b event) int { return a.at.Compare(b.at) })
	for len(events) > 0 {
		// All changes at one instant see the same pre-tie set.
		add, remove := map[vote]bool{}, map[vote]bool{}
		at := events[0].at
		var changes []event
		withdrawals := doubts{}
		for len(events) > 0 && events[0].at.Equal(at) {
			e := events[0]
			events = events[1:]
			if e.action == "approve" && len(e.gaps) == 0 {
				add[e.old] = true
				continue
			}
			if e.action != "approve" {
				maps.Copy(e.gaps, doubt[e.old])
				maps.Copy(e.gaps, unordered[e.old])
				if !live[e.old] {
					maps.Copy(e.gaps, possible[e.old])
				}
			}
			if e.action == "withdraw" {
				withdrawals.note(e.old, e.gaps)
			}
			changes = append(changes, e)
		}
		for _, e := range changes {
			// A tied withdrawal may have consumed the live predecessor
			// first. Never create a successor from that ambiguous order.
			if w, tied := withdrawals[e.old]; tied && e.action == "replace" && live[e.old] {
				e.gaps[Reason{"unproven_order", e.old.digest}] = struct{}{}
				maps.Copy(e.gaps, w)
			}
			if len(e.gaps) == 0 && live[e.old] {
				remove[e.old] = true
				if e.action == "replace" {
					add[e.next] = true
				}
			}
		}
		for key := range remove {
			delete(live, key)
		}
		// A proven addition establishes a fresh vote. Apply same-time
		// uncertainty afterward so a tie cannot clear its own gap.
		for key := range add {
			delete(doubt, key)
			delete(pending, key)
		}
		maps.Copy(live, add)
		for _, e := range changes {
			if e.action != "approve" && add[e.old] {
				e.gaps[Reason{"unproven_order", e.old.digest}] = struct{}{}
			}
			if len(e.gaps) == 0 {
				continue
			}
			// An unverified addition cannot displace or renew anything.
			// Keep a possible new alternative visible, but a repeat of a
			// live vote contributes neither a vote nor predecessor doubt.
			if e.relevant[0] && (!e.additive || !live[e.old]) {
				pending.note(e.old, e.gaps)
			}
			if e.relevant[1] {
				pending.note(e.next, e.gaps)
			}
			if e.additive {
				continue
			}
			doubt.note(e.old, e.gaps)
			if e.next.digest != "" && !live[e.next] {
				doubt.note(e.next, e.gaps)
			}
		}
	}
	for _, reasons := range pending {
		maps.Copy(gaps, reasons)
	}
	for key, reasons := range repeats {
		if !live[key] {
			maps.Copy(gaps, reasons)
		}
	}
	return live
}
