package adrclause

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
)

// The sealed provider supplies these independent inputs for a single cut.
// Each owner interval is one epoch, even when the workspace stays the same.
// Workspace keys are canonical UUIDs. Times are keyed by UTC instant and
// include the forge's precision. Pins are immutable in-memory attestations.
type seatTimeline struct {
	Owners     []interval
	Names      []captain.HistoryName
	Times      map[time.Time]actTiming
	Partitions map[uuid.UUID]seatPartition
}

type actTiming struct {
	Clock     captain.ClockBound
	Precision time.Duration
}

type seatPartition struct {
	Pin          captain.HistoryPin
	Observations map[int64]captain.HistoryObservation
	Marks        []captain.HistoryMark
}

type seatResolution struct {
	owner      interval
	seat       captainSeat
	assignment captain.HistoryRow
	gap        captain.SeatGap
}

type seatResolver struct {
	seatTimeline
	ctx    context.Context
	cut    time.Time
	reader captain.HistoryReader
	loaded map[uuid.UUID]*captain.History
}

// Bind once per snapshot. Keep the immutable head pins, timeline and checked
// prefixes out of the returned comment inventory. Defer every partition read
// until after envelope validation and ownership selection.
func (t seatTimeline) bind(ctx context.Context, cut time.Time, reader captain.HistoryReader) seatAdapter {
	t.Owners = slices.Clone(t.Owners)
	t.Times = maps.Clone(t.Times)
	t.Names = uniqueNames(t.Names)
	t.Partitions = maps.Clone(t.Partitions)
	for id, p := range t.Partitions {
		p.Observations = maps.Clone(p.Observations)
		p.Marks = slices.Clone(p.Marks)
		t.Partitions[id] = p
	}
	r := seatResolver{t, ctx, cut, reader, make(map[uuid.UUID]*captain.History)}
	return func(_ actHandle, repo Repository, at time.Time) seatResolution {
		return r.resolve(repo, at)
	}
}

// Retain the unambiguous pieces of each authenticated name binding.
// SeatAt checks each event. A competing ID that appears *between* events
// must also interrupt continuity, even if the old name later returns.
func uniqueNames(input []captain.HistoryName) []captain.HistoryName {
	byStart := func(a, b captain.HistoryName) int { return a.From.Compare(b.From) }
	names := slices.Clone(input)
	slices.SortStableFunc(names, byStart)
	var out []captain.HistoryName
binding:
	for i, n := range names {
		if n.From.IsZero() || (!n.Until.IsZero() && !n.From.Before(n.Until)) {
			continue
		}
		for j, other := range names {
			if !n.Until.IsZero() && !other.From.Before(n.Until) {
				break
			}
			if i == j || (!other.Until.IsZero() && !n.From.Before(other.Until)) ||
				(n.Repository != other.Repository && !strings.EqualFold(n.Name, other.Name)) {
				continue
			}
			if n.From.Before(other.From) {
				prefix := n
				prefix.Until = other.From
				out = append(out, prefix)
			}
			if other.Until.IsZero() || (!n.Until.IsZero() && !other.Until.Before(n.Until)) {
				continue binding
			}
			n.From = other.Until
		}
		out = append(out, n)
	}
	slices.SortStableFunc(out, byStart)
	return out
}

// Require a unique owner for every instant in [lo, hi]. Clip the epoch at
// neighboring claims too: a past overlap cannot carry a seat into the clear.
func (t seatTimeline) ownerAt(repo Repository, lo, hi time.Time) (interval, uuid.UUID) {
	var owner interval
	var start, end time.Time
	for _, w := range t.Owners {
		if w.Repo != repo {
			continue
		}
		switch {
		case !w.Until.IsZero() && !lo.Before(w.Until):
			if w.Until.After(start) {
				start = w.Until
			}
		case hi.Before(w.From):
			if end.IsZero() || w.From.Before(end) {
				end = w.From
			}
		case owner.Verified || !w.covers(repo, lo) || !w.covers(repo, hi):
			return interval{}, uuid.Nil
		default:
			owner = w
		}
	}
	id, err := uuid.Parse(owner.Workspace)
	if err != nil || id == uuid.Nil || id.String() != owner.Workspace {
		return interval{}, uuid.Nil
	}
	if start.After(owner.From) {
		owner.From = start
	}
	if !end.IsZero() && (owner.Until.IsZero() || end.Before(owner.Until)) {
		owner.Until = end
	}
	return owner, id
}

func (r *seatResolver) resolve(repo Repository, at time.Time) seatResolution {
	timing := r.Times[at]
	when := captain.HistoryAct{At: at, Clock: timing.Clock, Precision: timing.Precision}
	lo, hi, ok := when.Bounds()
	if !ok || hi.After(r.cut) {
		return seatResolution{gap: captain.SeatOrderUnknown}
	}
	owner, id := r.ownerAt(repo, lo, hi)
	if id == uuid.Nil {
		return seatResolution{gap: captain.SeatBindingUnknown}
	}
	p := r.Partitions[id]
	h, loaded := r.loaded[id]
	if !loaded {
		// Cache failure as well. A later act cannot retry against another head.
		h, _ = captain.LoadHistory(r.ctx, r.reader, &id, r.cut, p.Pin)
		r.loaded[id] = h
	}
	if h == nil {
		return seatResolution{owner: owner, gap: "seat_history_unavailable"}
	}

	// SeatAt checks case-folded bindings over whole event ranges and
	// continuity through the act.
	proof, gap := h.SeatAt(when, captain.HistoryEvidence{
		Repository: captain.HistoryRepository(repo), AccountID: id,
		Ownership: captain.HistoryWindow{From: owner.From, Until: owner.Until},
		Names:     r.Names, Observations: p.Observations, Marks: p.Marks,
	})
	if gap != "" {
		return seatResolution{owner: owner, gap: gap}
	}
	u := proof.Holder
	return seatResolution{owner: owner, assignment: proof.Assignment, seat: captainSeat{
		interval: interval{repo, owner.Workspace, proof.From, proof.Until, true},
		Subject:  u.Subject, Holder: forgeUser{u.Provider, u.Host, u.UserID, true}, Unmarked: true,
	}}
}
