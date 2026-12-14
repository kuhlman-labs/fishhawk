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
		gaps, ignore := s.verifyAct(a)
		if ignore {
			continue
		}
		old := resolve(a.Digest)
		var next []DigestUse
		if a.Action == "replace" {
			next = resolve(a.Replacement)
		}
		issue := a.Current.Issue
		if validText(issue) && issue == a.Attested.Issue && (!s.placed(issue, old) || !s.placed(issue, next)) {
			continue
		}
		if !s.bound(issue) {
			gaps[Reason{"issue_binding", issue}] = struct{}{}
		}
		relevant := len(old) == 0 || (a.Action == "replace" && len(next) == 0)
		uncertain := false
		for _, side := range [][]DigestUse{old, next} {
			for _, u := range side {
				switch u.Class {
				case Exact, Competitor:
					relevant = true
				case Unknown:
					relevant, uncertain = true, true
					maps.Copy(out.Incomplete, u.Reasons)
				}
			}
		}
		if len(gaps) > 0 {
			if relevant {
				maps.Copy(out.Incomplete, gaps)
			}
			continue
		}
		// Keep known siblings in an approved manifest. An unresolved change,
		// however, cannot establish either displacement or a new vote.
		if uncertain && a.Action != "approve" {
			continue
		}
		events = append(events, event{a.Current.At, a.Action, vote{issue, a.Digest}, vote{issue, a.Replacement}, relevant})
	}
	for key := range fold(events, out.Incomplete) {
		for _, u := range resolved[key.digest] {
			if u.Class == Exact || u.Class == Competitor {
				out.Live[u.MemberDigest] = u.Class
			}
		}
	}
}

// Unknown preimages cannot prove misplacement. Their uncertainty is retained
// independently of the provenance of the act that named them.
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
	at        time.Time
	action    string
	old, next vote
	relevant  bool
}

func fold(events []event, gaps ReasonSet) map[vote]bool {
	slices.SortFunc(events, func(a, b event) int { return a.at.Compare(b.at) })
	live := map[vote]bool{}
	for len(events) > 0 {
		// All changes at one instant see the same pre-tie set.
		add, remove := map[vote]bool{}, map[vote]bool{}
		at := events[0].at
		var tied []event
		for len(events) > 0 && events[0].at.Equal(at) {
			e := events[0]
			events = events[1:]
			if e.action == "approve" {
				add[e.old] = true
				continue
			}
			// Even with a live predecessor, a simultaneous reapproval
			// cannot be ordered relative to this change.
			if e.relevant {
				tied = append(tied, e)
			}
			if live[e.old] {
				remove[e.old] = true
				if e.action == "replace" {
					add[e.next] = true
				}
			}
		}
		for _, e := range tied {
			if add[e.old] {
				gaps[Reason{"unproven_order", e.old.digest}] = struct{}{}
			}
		}
		for key := range remove {
			delete(live, key)
		}
		maps.Copy(live, add)
	}
	return live
}
