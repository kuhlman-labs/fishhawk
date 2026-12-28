package captain

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// HistoryRepository is the ADR-105 D1 key, independent of display name.
type HistoryRepository struct {
	Provider, Host, RepoID string
}

// HistoryWindow is half-open. A zero Until extends through the pinned cut.
type HistoryWindow struct {
	From, Until time.Time
}

// HistoryName binds a display name for the entire indicated window.
type HistoryName struct {
	HistoryWindow
	Repository HistoryRepository
	Name       string
}

// HistoryRow identifies one exact run-less entry in its workspace.
type HistoryRow struct {
	AccountID uuid.UUID
	Sequence  int64
	EntryHash string
}

// ClockBound includes quantization in the proven maximum absolute error.
// Comparable means comparable to the common snapshot time scale.
type ClockBound struct {
	Error, Resolution time.Duration
	Known, Comparable bool
}

func (b ClockBound) valid() bool {
	return b.Known && b.Comparable && b.Resolution > 0 && b.Error >= b.Resolution-time.Nanosecond
}

// HistoryAct includes the forge's timestamp precision. One nanosecond
// represents a point. Allow rounding in either direction.
type HistoryAct struct {
	At        time.Time
	Clock     ClockBound
	Precision time.Duration
}

// HistoryCoverage starts with an authenticated partition read before the
// write. Sequence zero and empty hash denote observed empty genesis.
type HistoryCoverage struct {
	Start                     HistoryHead
	Authenticated, Continuous bool
}

// HistoryObservation records the independent committed read of Row.
type HistoryObservation struct {
	Row              HistoryRow
	SeenAt           time.Time
	Writer, Observer ClockBound
	Coverage         HistoryCoverage
}

// MarkStatus is the assignment's ADR-148 status. Zero means unknown.
type MarkStatus string

// Only affirmative inapplicability or clearance can qualify.
const (
	MarkInapplicable MarkStatus = "inapplicable"
	MarkUnmarked     MarkStatus = "unmarked"
	MarkUnproven     MarkStatus = "unproven"
)

// HistoryMark is external ADR-148 seat evidence, scoped to an assignment.
// For an enabled tier-1 claim, Unmarked needs the independently established
// proof-bearing confirmation. Offer-only marks are scoped to the offer row.
type HistoryMark struct {
	HistoryWindow
	Repository   HistoryRepository
	Assignment   HistoryRow
	Status       MarkStatus
	ConfirmedAt  time.Time
	ConfirmedBy  identity.ForgeUser
	ProofBearing bool
}

// HistoryEvidence holds provisional offline inputs. #6366 owns collection,
// retention and authentication. The caller selects one continuous ownership
// epoch and supplies authenticated names in chronological order, observations
// indexed by sequence, and external marks independently of the candidate.
type HistoryEvidence struct {
	Repository   HistoryRepository
	AccountID    uuid.UUID
	Ownership    HistoryWindow
	Names        []HistoryName
	Observations map[int64]HistoryObservation
	Marks        []HistoryMark
}

// HistorySeat is returned only on success. Its window is clipped to the
// proven part of this tenure containing the entire requested act.
type HistorySeat struct {
	HistoryWindow
	Repository HistoryRepository
	Assignment HistoryRow
	Holder     identity.ForgeUser
}

// SeatGap names a local failure to establish a holder. Zero means success.
type SeatGap string

// Bounded reasons contain no audit data.
const (
	SeatVacant            SeatGap = "seat_vacant"
	SeatOrderUnknown      SeatGap = "seat_order_unknown"
	SeatBindingUnknown    SeatGap = "seat_binding_unknown"
	SeatTransitionUnknown SeatGap = "seat_transition_unknown"
	SeatIdentityUnproven  SeatGap = "seat_identity_unproven"
	SeatOfferUnproven     SeatGap = "seat_offer_unproven"
	SeatMarkUnproven      SeatGap = "seat_mark_unproven"
)

type bounds struct{ lo, hi time.Time } // inclusive, zero when unbounded

// Bounds returns inclusive limits for both workspace selection and SeatAt.
func (a HistoryAct) Bounds() (earliest, latest time.Time, ok bool) {
	if a.At.IsZero() || !a.Clock.valid() || a.Precision <= 0 {
		return time.Time{}, time.Time{}, false
	}
	radius := a.Precision - time.Nanosecond
	at := a.At.UTC()
	return at.Add(-radius).Add(-a.Clock.Error), at.Add(radius).Add(a.Clock.Error), true
}

func (w HistoryWindow) covers(b bounds) bool {
	return !w.From.IsZero() && !b.lo.Before(w.From) && (w.Until.IsZero() || b.hi.Before(w.Until))
}

func (w HistoryWindow) outside(b bounds) bool {
	return b.hi.Before(w.From) || (!w.Until.IsZero() && !b.lo.Before(w.Until))
}

func earlierEnd(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// Search the checked prefix directly. Avoid rebuilding a partition-sized
// sequence index on every act.
func (h *History) startsBefore(start HistoryHead, row HistoryRow) bool {
	if start.Sequence == 0 {
		return start.EntryHash == ""
	}
	i, found := slices.BinarySearchFunc(h.entries, start.Sequence, func(e audit.Entry, seq int64) int {
		return cmp.Compare(e.Sequence, seq)
	})
	return found && start.Sequence < row.Sequence && h.entries[i].EntryHash == start.EntryHash
}

func (h *History) visibility(row HistoryRow, sample time.Time, obs HistoryObservation) bounds {
	c := obs.Coverage
	start := c.Start
	if sample.IsZero() || obs.SeenAt.IsZero() || obs.Row != row ||
		!obs.Writer.valid() || !obs.Observer.valid() || !c.Authenticated || !c.Continuous ||
		start.AccountID != row.AccountID || start.Snapshot.IsZero() || !h.startsBefore(start, row) {
		return bounds{}
	}
	lo, hi := sample.Add(-obs.Writer.Error), obs.SeenAt.UTC().Add(obs.Observer.Error)
	if !start.Snapshot.Before(lo) || hi.Before(lo) || hi.After(h.head.Snapshot) {
		return bounds{}
	}
	return bounds{lo, hi}
}

var historyRepoID = regexp.MustCompile(`^[1-9][0-9]*$`)

// Require a single binding for the full change, even to exclude a row.
// A rename between changes can preserve authority within this epoch.
func (in HistoryEvidence) binding(name string, when bounds) (HistoryRepository, bool) {
	var found HistoryRepository
	for _, n := range in.Names {
		if !strings.EqualFold(n.Name, name) || n.outside(when) {
			continue
		}
		if found.RepoID != "" || !n.covers(when) || !historyRepoID.MatchString(n.Repository.RepoID) ||
			n.Repository.Provider != in.Repository.Provider || n.Repository.Host != in.Repository.Host {
			return HistoryRepository{}, false
		}
		found = n.Repository
	}
	return found, name != "" && found.RepoID != ""
}

// Follow adjacent, non-overlapping names of the same repository. Clip
// certification at the first gap in the authenticated timeline.
func (in HistoryEvidence) nameWindow(when bounds) (HistoryWindow, bool) {
	var window HistoryWindow
	var conflict time.Time
	for _, n := range in.Names {
		if n.Repository != in.Repository || n.Name == "" || (!n.Until.IsZero() && !n.From.Before(n.Until)) {
			continue
		}
		if window.From.IsZero() {
			if !n.covers(bounds{when.lo, when.lo}) {
				continue
			}
			window.From = n.From
		} else if window.Until.IsZero() || n.From.Before(window.Until) {
			window.Until = n.From
			break
		} else if !n.From.Equal(window.Until) {
			break
		}
		window.Until = n.Until
		// A competing binding breaks continuity even between seat events.
		for _, other := range in.Names {
			if !n.Until.IsZero() && !other.From.Before(n.Until) {
				break
			}
			if other.Repository == in.Repository || !strings.EqualFold(other.Name, n.Name) ||
				(!other.Until.IsZero() && (!other.Until.After(when.lo) || !other.Until.After(n.From))) {
				continue
			}
			start := other.From
			if start.Before(n.From) {
				start = n.From
			}
			conflict = earlierEnd(conflict, start)
			break
		}
	}
	window.Until = earlierEnd(window.Until, conflict)
	return window, window.covers(when)
}

type historyEvent struct {
	row                                     HistoryRow
	when                                    bounds
	subject, successor, previous, offerHash string
	user                                    identity.ForgeUser
	verified, claimed                       bool
}

func readHistoryEvent(e *audit.Entry) (historyEvent, string, time.Time) {
	// Keep structural fields independent of both optional extensions and
	// the evidence flags. A bad tuple cannot undo a loss of the seat.
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(e.Payload, &fields)
	get := func(key string) string {
		var s string
		_ = json.Unmarshal(fields[key], &s)
		return s
	}
	ev := historyEvent{
		row:     HistoryRow{*e.AccountID, e.Sequence, e.EntryHash},
		subject: get("subject"), successor: get("successor"),
		previous: get("previous_captain"), offerHash: get("offer_entry_hash"),
	}
	proof := decodeSeatEvidence(fields, ev.subject)
	ev.user = proof.User
	ev.verified = proof.IdentityValid && string(fields["identity_verified"]) == "true" &&
		e.ActorKind != nil && *e.ActorKind == audit.ActorUser &&
		e.ActorSubject != nil && *e.ActorSubject == ev.subject
	ev.claimed = string(fields["claim_verified"]) == "true"
	return ev, get("repo"), proof.PrecommitAt
}

type tenure struct {
	assignment historyEvent
	claim      bool
	gap        SeatGap
}

func (e historyEvent) eligible(repo HistoryRepository, claim bool) bool {
	return e.verified && e.user.Provider == repo.Provider && e.user.Host == repo.Host && (!claim || e.claimed)
}

func (in HistoryEvidence) clearance(t tenure, at bounds) (HistoryWindow, bool) {
	var window, limits HistoryWindow
	for _, mark := range in.Marks {
		if mark.Repository != in.Repository || mark.Assignment != t.assignment.row {
			continue
		}
		if mark.outside(at) {
			if at.hi.Before(mark.From) {
				limits.Until = earlierEnd(limits.Until, mark.From)
			} else if mark.Until.After(limits.From) {
				limits.From = mark.Until
			}
			continue
		}
		if !window.From.IsZero() || !mark.covers(at) {
			return HistoryWindow{}, false
		}
		window = mark.HistoryWindow
		switch mark.Status {
		case MarkInapplicable:
		case MarkUnmarked:
			if t.claim {
				if !mark.ProofBearing || mark.ConfirmedBy != t.assignment.user ||
					!mark.ConfirmedAt.After(t.assignment.when.hi) || !mark.ConfirmedAt.Before(at.lo) {
					return HistoryWindow{}, false
				}
				if !mark.ConfirmedAt.Before(window.From) {
					window.From = mark.ConfirmedAt.Add(time.Nanosecond)
				}
			}
		default:
			return HistoryWindow{}, false
		}
	}
	if window.From.IsZero() {
		return HistoryWindow{}, false
	}
	if limits.From.After(window.From) {
		window.From = limits.From
	}
	window.Until = earlierEnd(window.Until, limits.Until)
	return window, true
}

func (in HistoryEvidence) prove(t tenure, at bounds, until time.Time) (HistorySeat, SeatGap) {
	if t.gap != "" {
		return HistorySeat{}, t.gap
	}
	a := t.assignment
	names, ok := in.nameWindow(bounds{a.when.lo, at.hi})
	if !ok {
		return HistorySeat{}, SeatBindingUnknown
	}
	mark, ok := in.clearance(t, at)
	if !ok {
		return HistorySeat{}, SeatMarkUnproven
	}
	window := HistoryWindow{
		From:  a.when.hi.Add(time.Nanosecond),
		Until: earlierEnd(earlierEnd(in.Ownership.Until, until), earlierEnd(names.Until, mark.Until)),
	}
	if mark.From.After(window.From) {
		window.From = mark.From
	}
	return HistorySeat{window, in.Repository, a.row, a.user}, ""
}

// The grantor must already qualify independently at the offer. Equality
// includes provider, canonical host and numeric ID as well as the subject.
func (in HistoryEvidence) grantor(t tenure, offer historyEvent) bool {
	holder, gap := in.prove(t, offer.when, time.Time{})
	return gap == "" && offer.verified && offer.user == holder.Holder
}

// Pending state belongs to exactly one outgoing assignment. Even a valid
// acceptance ends it. Eligibility never controls the structural transition.
type succession struct {
	current    tenure
	pending    historyEvent
	lastChange time.Time
	orderLost  bool
	priorEpoch bool
}

func (s *succession) install(t tenure, when bounds) {
	*s = succession{current: t, lastChange: when.hi}
}

func (s *succession) handover(in HistoryEvidence, e historyEvent) SeatGap {
	p := s.pending
	if p.row.EntryHash == "" || e.offerHash != p.row.EntryHash ||
		e.previous != s.current.assignment.subject || e.subject != p.successor {
		return SeatTransitionUnknown
	}
	if s.orderLost || !s.lastChange.Before(e.when.lo) {
		return SeatOrderUnknown
	}
	if _, ok := in.nameWindow(bounds{p.when.lo, e.when.hi}); !ok {
		return SeatBindingUnknown
	}
	if !in.grantor(s.current, p) {
		return SeatOfferUnproven
	}
	return ""
}

func (s *succession) apply(in HistoryEvidence, kind string, e historyEvent, binding bool) {
	outgoing := s.current.assignment.subject
	ordered := !s.orderLost && !e.when.lo.IsZero() && s.lastChange.Before(e.when.lo)
	switch kind {
	case CategoryHandoverOffered, CategoryHandoverWithdrawn:
		// Neither verb moves the seat. Missing order or applicability
		// prevents certification of a dependent handover.
		s.orderLost = !ordered || !binding
		s.lastChange = e.when.hi
		if kind == CategoryHandoverOffered {
			s.pending = e
			if outgoing == "" || e.successor == "" || e.successor == outgoing {
				s.pending = historyEvent{}
			}
		} else {
			p := s.pending
			if p.row.EntryHash == "" || e.offerHash != p.row.EntryHash || e.subject != p.subject ||
				e.subject != outgoing || e.successor != p.successor {
				s.orderLost = true
			}
			s.pending = historyEvent{}
		}
		return
	}

	gap := SeatGap("")
	claim := kind == CategoryClaimed
	conflict := outgoing != "" && (claim || (kind == CategoryAssigned && e.previous != outgoing) ||
		(kind == CategoryRelinquished && e.subject != outgoing))
	switch {
	case e.when.lo.IsZero():
		gap = SeatOrderUnknown
		// A matching release ends structural occupancy in chain order,
		// but without timing it cannot prove vacancy at any act.
		if kind == CategoryRelinquished && outgoing != "" && e.subject == outgoing {
			s.install(tenure{gap: gap}, e.when)
			return
		}
	case !binding:
		gap = SeatBindingUnknown
	case e.subject == "" || conflict:
		gap = SeatTransitionUnknown
	case kind == CategoryRelinquished:
		// A definite vacancy can re-establish a starting point even if
		// an earlier assignment was unreadable or lacked evidence.
		if s.current.gap == SeatVacant && !s.priorEpoch {
			gap = SeatTransitionUnknown
		} else {
			s.install(tenure{gap: SeatVacant}, e.when)
			return
		}
	case claim:
		if s.current.gap != SeatVacant {
			gap = SeatTransitionUnknown
		} else if !ordered {
			gap = SeatOrderUnknown
		}
	case kind == CategoryAssigned:
		gap = s.handover(in, e)
	}
	if conflict {
		// A conflicting subject cannot take the seat or vacate it.
		s.current.gap = gap
		s.install(s.current, e.when)
		return
	}
	if gap == "" && !e.eligible(in.Repository, claim) {
		gap = SeatIdentityUnproven
	}
	s.install(tenure{assignment: e, claim: claim, gap: gap}, e.when)
}

// SeatAt projects only the checked partition. Sequence orders the fold,
// never an external act. The first subsequent seat change bounds the result.
// No reader, current view or handler timestamp participates in this lookup.
func (h *History) SeatAt(act HistoryAct, in HistoryEvidence) (HistorySeat, SeatGap) {
	lo, hi, ok := act.Bounds()
	at := bounds{lo, hi}
	if h == nil || !ok || at.hi.After(h.head.Snapshot) {
		return HistorySeat{}, SeatOrderUnknown
	}
	if h.head.AccountID != in.AccountID || !in.Ownership.covers(at) || !historyRepoID.MatchString(in.Repository.RepoID) {
		return HistorySeat{}, SeatBindingUnknown
	}
	s := succession{current: tenure{gap: SeatVacant}}
	var latestLower, until time.Time
	var contradicted bool
	for i := range h.entries {
		r := &h.entries[i]
		if !isCategory(r.Category) {
			continue
		}
		e, name, sample := readHistoryEvent(r)
		obs := in.Observations[r.Sequence]
		e.when = h.visibility(e.row, sample, obs)
		if e.when.lo.IsZero() {
			if !until.IsZero() {
				continue
			}
			if !slices.ContainsFunc(in.Names, func(n HistoryName) bool {
				return n.Repository == in.Repository && strings.EqualFold(n.Name, name)
			}) {
				s.current.gap = SeatOrderUnknown
				s.orderLost = true
				continue
			}
			s.apply(in, r.Category, e, false)
			continue
		}
		// A new epoch inherits no offer or proof, but its first
		// observed relinquishment can establish vacancy.
		if s.lastChange.IsZero() && obs.Coverage.Start.Snapshot.Before(in.Ownership.From) {
			s.priorEpoch = true
		}
		if in.Ownership.outside(e.when) {
			continue
		}
		repo, known := in.binding(name, e.when)
		if known && repo != in.Repository {
			continue
		}
		// Keep checking bounds past the first future change. A later
		// observation can contradict any earlier lower bound.
		reversed := e.when.hi.Before(latestLower)
		if e.when.lo.After(latestLower) {
			latestLower = e.when.lo
		}
		if reversed && !at.hi.Before(e.when.lo) {
			contradicted = true
		}
		if r.Category != CategoryHandoverOffered && r.Category != CategoryHandoverWithdrawn {
			if at.hi.Before(e.when.lo) {
				if until.IsZero() || e.when.hi.Before(until) {
					until = e.when.lo
				}
			} else if until.IsZero() && !at.lo.After(e.when.hi) {
				return HistorySeat{}, SeatOrderUnknown
			}
		}
		if until.IsZero() {
			s.apply(in, r.Category, e, known && in.Ownership.covers(e.when))
			if !reversed && r.Category == CategoryRelinquished && s.current.gap == SeatVacant {
				contradicted = false
			}
		}
	}
	if contradicted {
		return HistorySeat{}, SeatOrderUnknown
	}
	return in.prove(s.current, at, until)
}
