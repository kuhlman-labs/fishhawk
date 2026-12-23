package adrclause

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

// These are as-of observations for a particular placement, independent of
// declaration approval seats. Complete covers the roster at that act. Every
// incumbent with verified covering ownership must agree across rosters.
type captainHistory struct {
	Placement          rulingLocation
	Owner, Assignment  interval
	Role               string
	Holder             forgeUser
	Unmarked, Complete bool
}

// The sealed provider attests ratification of BindingKey at RatifiedAt and
// the literal meaning of Citation. Complete covers effectiveness through
// placement, including known absence of expiry or withdrawal (zero times).
type grantHistory struct {
	Placement rulingLocation
	Owner     interval
	BindingKey
	RatifiedAt, From, Until, Withdrawn time.Time
	Complete                           bool

	Citation                        Citation
	Recipient                       forgeUser
	Purpose, Workspace, TargetIssue string
	Scope                           scopeFact
	Restrictions                    []restrictionFact
}

type authorProof struct {
	Basis        string // "captain" or "operator" only on successful proof
	Grant        *Citation
	Restrictions []Citation
	Markers
}

func (pin pinnedPlacement) location() rulingLocation {
	return rulingLocation{pin.Repo, pin.Issue, pin.Revision, pin.Event.ID, pin.Block.rulingPassage}
}

func (pin pinnedPlacement) identity(u forgeUser, role string) string {
	switch {
	case !u.Verified:
		return role + "_verification"
	case u.Provider != pin.Repo.Provider:
		return role + "_provider"
	case u.Host != pin.Repo.Host:
		return role + "_host"
	case u.ID <= 0:
		return role + "_id"
	}
	return ""
}

func (pin pinnedPlacement) ownership(owner interval) bool {
	return validText(owner.Workspace) && owner.covers(pin.Repo, pin.Event.At)
}

// Role and grant evidence are independent, but both require the same
// verified repository owner at the instant of placement.
func verifyRulingAuthor(pin pinnedPlacement, path string, r Result, captains []captainHistory, grants []grantHistory) authorProof {
	var out authorProof
	if reason := pin.identity(pin.Event.Actor, "actor"); reason != "" {
		out.gap(reason, pin.Event.ID)
		return out
	}
	var incumbent *captainHistory
	missing := "missing_captain"
	owners := map[string]bool{}
	for i, h := range captains {
		if h.Placement != pin.location() {
			continue
		}
		if !pin.ownership(h.Owner) {
			missing = "ownership"
			continue
		}
		owners[h.Owner.Workspace] = true
		if incumbent != nil && (incumbent.Holder.ID != h.Holder.ID || incumbent.Owner.Workspace != h.Owner.Workspace) {
			out.Conflict = ReasonSet{{"competing_captain", pin.Event.ID}: {}}
		}
		incumbent = &captains[i]
		if reason := h.check(pin); reason != "" {
			out.gap(reason, pin.Event.ID)
		}
	}
	if incumbent == nil {
		out.gap(missing, pin.Event.ID)
	}
	for _, g := range grants {
		if g.Placement == pin.location() && pin.ownership(g.Owner) {
			owners[g.Owner.Workspace] = true
			if len(owners) > 1 {
				out.gap("ownership", pin.Event.ID)
				return out
			}
		}
	}
	if !out.blocked() {
		out.Basis = "captain"
		return out
	}
	operator := verifyRulingGrant(pin, path, r, grants)
	if operator.Basis == "" {
		operator.merge(out.Markers)
	}
	return operator
}

func (h captainHistory) check(pin pinnedPlacement) string {
	switch {
	case !h.Complete:
		return "incomplete_roster"
	case !h.Assignment.covers(pin.Repo, pin.Event.At):
		return "captain_interval"
	case h.Assignment.Workspace != h.Owner.Workspace:
		return "captain_workspace"
	case h.Role != "captain":
		return "captain_role"
	case !h.Unmarked:
		return "captain_mark"
	}
	if gap := pin.identity(h.Holder, "holder"); gap != "" {
		return gap
	}
	if h.Holder.ID != pin.Event.Actor.ID {
		return "not_incumbent"
	}
	return ""
}

// Compare only restrictions cited for this grant on this path. Extra
// readings for unrelated clauses, order and redelivery have no effect.
func sameRestrictions(cited []Citation, a, b []restrictionFact) bool {
	contains := func(all, subset []restrictionFact) bool {
		for _, f := range subset {
			relevant := slices.ContainsFunc(cited, func(c Citation) bool { return matchRulingCitation(&c, f.Citation) })
			if relevant && !slices.ContainsFunc(all, func(g restrictionFact) bool {
				return matchRulingCitation(&f.Citation, g.Citation) && f.Scope.equal(g.Scope)
			}) {
				return false
			}
		}
		return true
	}
	return contains(a, b) && contains(b, a)
}

// Histories for one clause cannot outvote one another. Compare only rows
// with verified ownership at placement. A separate grant can stand on its own.
func verifyRulingGrant(pin pinnedPlacement, path string, r Result, grants []grantHistory) authorProof {
	var out authorProof
	byClause := map[string][]grantHistory{}
	for _, g := range grants {
		if g.Placement == pin.location() {
			id := g.Citation.ClauseID
			if !pin.ownership(g.Owner) {
				out.gap("ownership", id)
				continue
			}
			byClause[id] = append(byClause[id], g)
		}
	}
	if len(byClause) == 0 && !out.blocked() {
		out.gap("missing_grant", pin.Event.ID)
	}
	for _, id := range slices.Sorted(maps.Keys(byClause)) {
		rows := byClause[id]
		var candidate authorProof
		for _, g := range rows {
			if reason := g.check(pin, path, r, &candidate); reason != "" {
				candidate.gap(reason, id)
			}
		}
		first := rows[0]
		for _, g := range rows[1:] {
			if !g.RatifiedAt.Equal(first.RatifiedAt) || !g.From.Equal(first.From) ||
				!g.Until.Equal(first.Until) || !g.Withdrawn.Equal(first.Withdrawn) ||
				g.Workspace != first.Workspace || !g.Scope.equal(first.Scope) ||
				!sameRestrictions(candidate.Restrictions, g.Restrictions, first.Restrictions) {
				candidate.merge(Markers{Conflict: ReasonSet{{"competing_grant", id}: {}}})
			}
		}
		if !candidate.blocked() {
			candidate.Basis = "operator"
			return candidate
		}
		out.merge(candidate.Markers)
		out.Restrictions = append(out.Restrictions, candidate.Restrictions...)
	}
	return out
}

func (g grantHistory) check(pin pinnedPlacement, path string, r Result, proof *authorProof) string {
	at := pin.Event.At
	switch {
	case g.Repository != pin.Repo:
		return "grant_repository"
	case g.Workspace != g.Owner.Workspace:
		return "grant_workspace"
	case g.TargetIssue != pin.Issue:
		return "grant_target"
	case g.Purpose != "record_captain_rulings":
		return "grant_purpose"
	case !g.Complete:
		return "incomplete_grant_history"
	case g.RatifiedAt.IsZero() || g.RatifiedAt.After(at):
		return "grant_ratification"
	case g.From.IsZero() || g.From.After(at):
		return "grant_start"
	case !g.Until.IsZero() && !at.Before(g.Until):
		return "grant_expired"
	case !g.Withdrawn.IsZero() && !at.Before(g.Withdrawn):
		return "grant_withdrawn"
	}
	if reason := pin.identity(g.Recipient, "recipient"); reason != "" {
		return reason
	}
	if g.Recipient.ID != pin.Event.Actor.ID {
		return "grant_recipient"
	}
	if reason := g.current(pin.Repo, path, r, proof); reason != "" {
		return reason
	}
	cite := proof.Grant
	outer := rulingPassage{0, len(cite.Quote), cite.Span, cite.Quote}
	ok, gap := matchRulingScope(outer, path, g.Scope)
	if gap != "" {
		return gap
	}
	if !ok {
		return "grant_scope"
	}
	limits := checkRulingRestrictions(r, path, cite.ClauseID, g.Restrictions)
	proof.Restrictions = limits.Citations
	proof.merge(limits.Markers)
	if !limits.Allowed {
		return "grant_restricted"
	}
	return ""
}

// Reconstruct the exact statement member from the pinned record and the
// ratified region. A live approval for some other bytes cannot fill the gap.
func (g grantHistory) current(repo Repository, path string, r Result, proof *authorProof) string {
	rec := r.Archive.Records[g.ADRID]
	a := r.Authority[g.ADRID]
	proof.merge(a.Markers)
	switch {
	case rec == nil || rec.Status != decisionrecord.StatusAccepted:
		return "grant_record"
	case rec.Issue != g.Issue:
		return "grant_source"
	case rec.RegionSHA256 != g.RegionSHA256:
		return "grant_region"
	case !a.Manual:
		return "grant_approval"
	case rec.Declaration == nil:
		return "grant_declaration"
	}
	key := BindingKey{repo, rec.Index.ID, rec.Issue, rec.RegionSHA256}
	raw, err := encodeStatement(Statement{key, fmt.Sprintf("%x", sha256.Sum256(rec.Declaration.Raw))})
	if err != nil || a.Live[fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))] != Exact {
		return "grant_member"
	}
	id := g.Citation.ClauseID
	view := r.Paths[path]
	switch {
	case clauseOwner(id) != g.ADRID || r.Report.Clauses[id].Kind != "rule":
		return "grant_clause"
	case view == nil || view.Accounts[g.ADRID] != Positive:
		return "grant_path"
	case view.Clauses[id] == nil:
		return "missing_grant_clause"
	}
	c := view.Clauses[id]
	if c.State != Governing {
		proof.merge(c.Markers)
		return "grant_not_governing"
	}
	if !matchRulingCitation(c.Citation, g.Citation) {
		return "grant_citation"
	}
	proof.Grant = c.Citation
	return ""
}
