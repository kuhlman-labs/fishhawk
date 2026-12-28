package adrclause

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

const orchard = "orchard/archive"

type declarationPin captain.HistoryHead

func (p declarationPin) AuthenticatedHead() (captain.HistoryHead, bool) {
	return captain.HistoryHead(p), true
}

// A separate sealed provider. No example seating shortcut, including when a
// test deliberately supplies matching Owner and Seat values on its input.
type declarationProvider struct {
	evidenceSnapshot
	timeline   seatTimeline
	rows       map[uuid.UUID][]*audit.Entry
	readErr    error
	noResolver bool

	requests int
	reads    []uuid.UUID
	results  []seatResolution
}

func (p *declarationProvider) snapshot(ctx context.Context, _ Repository, at time.Time) (evidenceSnapshot, seatAdapter, error) {
	p.requests++
	if p.noResolver {
		return p.evidenceSnapshot, nil, nil
	}
	resolve := p.timeline.bind(ctx, at, p)
	return p.evidenceSnapshot, func(slot actHandle, key Repository, when time.Time) seatResolution {
		result := resolve(slot, key, when)
		p.results = append(p.results, result)
		return result
	}, nil
}

func (p *declarationProvider) ListGlobalByAccount(_ context.Context, account *uuid.UUID) ([]*audit.Entry, error) {
	var id uuid.UUID
	if account != nil {
		id = *account
	}
	p.reads = append(p.reads, id)
	return p.rows[id], p.readErr
}

func declarationClock() captain.ClockBound {
	return captain.ClockBound{Known: true, Comparable: true, Resolution: time.Nanosecond}
}

func declarationFixture(t *testing.T) (*declarationProvider, uuid.UUID, uuid.UUID) {
	t.Helper()
	a, b := uuid.UUID{1}, uuid.UUID{2}
	p := &declarationProvider{
		evidenceSnapshot: rulingExample(t).evidenceSnapshot,
		rows:             make(map[uuid.UUID][]*audit.Entry),
		timeline: seatTimeline{
			Names:      []captain.HistoryName{{HistoryWindow: captain.HistoryWindow{From: instant(0)}, Repository: captain.HistoryRepository(exampleRepository()), Name: orchard}},
			Owners:     []interval{{Repo: exampleRepository(), Workspace: a.String(), From: instant(0), Verified: true}},
			Times:      make(map[time.Time]actTiming),
			Partitions: make(map[uuid.UUID]seatPartition),
		},
	}
	for _, minute := range []int{1, 5, 10, 11, 15, 20, 60, 61} {
		p.timeline.Times[instant(minute)] = actTiming{declarationClock(), time.Nanosecond}
	}
	// Same name, subject and numeric user, distinct entry hashes. Either
	// partition would independently qualify if selected.
	for _, id := range []uuid.UUID{a, b} {
		p.appendRow(t, id, captain.CategoryClaimed, instant(0).Add(10*time.Second))
	}
	return p, a, b
}

// Construct wire rows directly. Observe each exact hash independently of
// the resolver, including an acceptance linked to an identity-less offer.
func (p *declarationProvider) appendRow(t *testing.T, id uuid.UUID, kind string, at time.Time) {
	t.Helper()
	rows := p.rows[id]
	actor, user := "github:captain", "71"
	fields := map[string]any{"repo": orchard, "identity_verified": true, "seat_precommit_at": at.Format(time.RFC3339Nano)}
	switch kind {
	case captain.CategoryClaimed:
		fields["claim_verified"] = true
	case captain.CategoryHandoverOffered:
		fields["successor"] = "github:next"
		fields["successor_identity_verified"] = true
	case captain.CategoryAssigned:
		fields["previous_captain"] = actor
		fields["offer_entry_hash"] = rows[len(rows)-1].EntryHash
		actor, user = "github:next", "72"
	}
	fields["subject"] = actor
	if kind != captain.CategoryHandoverOffered {
		fields["verified_forge_identity"] = map[string]string{"provider": "github", "host": "forge.example", "user_id": user}
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	e := &audit.Entry{Sequence: int64(len(rows) + 1), AccountID: &id, Category: kind, Payload: raw,
		ActorKind: new(audit.ActorUser), ActorSubject: &actor, Timestamp: at.Add(-time.Duration(id[0]) * time.Second)}
	if len(rows) > 0 {
		e.PrevHash = &rows[len(rows)-1].EntryHash
	}
	e.EntryHash, err = audit.ComputeEntryHash(audit.HashInputs{Timestamp: e.Timestamp, Category: kind,
		ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: raw, PrevHash: e.PrevHash})
	if err != nil {
		t.Fatal(err)
	}
	p.rows[id] = append(rows, e)
	repo := captain.HistoryRepository(p.Repo)
	w := captain.HistoryWindow{From: instant(0)}
	part := p.timeline.Partitions[id]
	if len(rows) == 0 {
		part.Observations = make(map[int64]captain.HistoryObservation)
	}
	row := captain.HistoryRow{AccountID: id, Sequence: e.Sequence, EntryHash: e.EntryHash}
	part.Observations[e.Sequence] = captain.HistoryObservation{Row: row, SeenAt: at.Add(time.Second),
		Writer: declarationClock(), Observer: declarationClock(), Coverage: captain.HistoryCoverage{
			Start: captain.HistoryHead{AccountID: id, Snapshot: instant(0)}, Authenticated: true, Continuous: true}}
	part.Marks = append(part.Marks, captain.HistoryMark{HistoryWindow: w, Repository: repo, Assignment: row, Status: captain.MarkInapplicable})
	part.Pin = declarationPin{AccountID: id, Snapshot: p.At, Sequence: e.Sequence, EntryHash: e.EntryHash}
	p.timeline.Partitions[id] = part
}

func (p *declarationProvider) expectReads(t *testing.T, want ...uuid.UUID) {
	t.Helper()
	if !slices.Equal(p.reads, want) {
		t.Errorf("partition reads %v, want %v", p.reads, want)
	}
}

func (p *declarationProvider) expectSeat(t *testing.T, got seatResolution, id uuid.UUID, index int) {
	t.Helper()
	e := p.rows[id][index]
	want := captain.HistoryRow{AccountID: id, Sequence: e.Sequence, EntryHash: e.EntryHash}
	if got.gap != "" || got.assignment != want || !got.owner.Verified || got.owner.Workspace != id.String() ||
		got.seat.Workspace != id.String() || !got.seat.Verified || !got.seat.Unmarked ||
		got.seat.Subject != "github:captain" || got.seat.Holder != (forgeUser{"github", "forge.example", 71, true}) {
		t.Errorf("got %+v, want verified assignment %+v (see adrclause/README.md and captain/README.md)", got, want)
	}
}

func expectSeatGap(t *testing.T, got seatResolution, gap captain.SeatGap) {
	t.Helper()
	if got.gap != gap || got.assignment != (captain.HistoryRow{}) || got.seat != (captainSeat{}) {
		t.Errorf("got gap %q assignment %s holder %q, want %q with no seat", got.gap, got.assignment.EntryHash, got.seat.Subject, gap)
	}
}

func TestDeclarationSeatOwnership(t *testing.T) {
	for _, name := range []string{
		"missing", "unverified", "empty", "invalid", "malformed-wrapper", "nil-partition", "zero-start", "inverted", "overlap",
		"partial-overlap", "expired", "future", "repository-id-reuse", "provider-collision", "host-collision",
		"stray-only", "missing-time", "non-UTC-time-key", "beyond-cut", "precision-over-cut",
	} {
		t.Run(name, func(t *testing.T) {
			p, _, b := declarationFixture(t)
			owner := &p.timeline.Owners[0]
			at, gap := instant(10), captain.SeatBindingUnknown
			switch name {
			case "missing":
				p.timeline.Owners = nil
			case "unverified":
				owner.Verified = false
			case "empty":
				owner.Workspace = ""
			case "invalid":
				owner.Workspace = "invalid-uuid"
			case "malformed-wrapper":
				owner.Workspace = "!" + owner.Workspace + "!"
			case "nil-partition":
				owner.Workspace = uuid.Nil.String()
			case "zero-start":
				owner.From = time.Time{}
			case "inverted":
				owner.From, owner.Until = instant(15), instant(5)
			case "overlap", "partial-overlap":
				other := *owner
				other.Workspace = b.String()
				if name == "partial-overlap" {
					p.timeline.Times[at] = actTiming{declarationClock(), time.Second}
					other.From = at.Add(time.Millisecond)
				}
				p.timeline.Owners = append(p.timeline.Owners, other)
			case "expired":
				owner.Until = at
			case "future":
				owner.From = at.Add(time.Nanosecond)
			case "repository-id-reuse":
				owner.Repo.RepoID = "43"
			case "provider-collision":
				owner.Repo.Provider = "gitlab"
			case "host-collision":
				owner.Repo.Host = "other.example"
			case "stray-only":
				owner.Workspace = uuid.UUID{3}.String()
				gap = "seat_history_unavailable"
			case "missing-time", "non-UTC-time-key":
				if name == "non-UTC-time-key" {
					p.timeline.Times[at.In(time.FixedZone("east", 3600))] = p.timeline.Times[at]
				}
				delete(p.timeline.Times, at)
				gap = captain.SeatOrderUnknown
			case "beyond-cut":
				at, gap = instant(61), captain.SeatOrderUnknown
			case "precision-over-cut":
				at, gap = p.At, captain.SeatOrderUnknown
				p.timeline.Times[at] = actTiming{declarationClock(), time.Second}
			}
			got := p.timeline.bind(t.Context(), p.At, p)(0, p.Repo, at)
			p.expectReads(t)
			expectSeatGap(t, got, gap)
			if name != "stray-only" && got.owner != (interval{}) {
				t.Errorf("unproven owner %+v", got.owner)
			}
		})
	}

	for _, name := range []string{
		"wrong-account", "wrong-head-account", "ambiguous-alias", "reused-name", "expired-alias",
		"future-alias", "missing-alias-start", "inverted-alias", "spanning-bindings", "case-only", "continuous-rename", "interrupted-rename",
		"past-overlap", "future-overlap", "selected", "intervening-reuse", "overlapping-rename",
		"reuse-after-rename", "future-reuse", "prior-reuse", "missing-reuse-start", "inverted-reuse",
	} {
		t.Run(name, func(t *testing.T) {
			p, a, b := declarationFixture(t)
			part := p.timeline.Partitions[a]
			first := &p.timeline.Names[0]
			next := *first
			gap := captain.SeatBindingUnknown
			read := true
			switch name {
			case "wrong-account":
				p.rows[a][0].AccountID = &b
				gap = "seat_history_unavailable"
			case "wrong-head-account":
				part.Pin = p.timeline.Partitions[b].Pin
				read, gap = false, "seat_history_unavailable"
			case "ambiguous-alias":
				next.Repository.RepoID, next.Name = "43", "Orchard/ARCHIVE"
				p.timeline.Names = append(p.timeline.Names, next)
			case "prior-reuse", "missing-reuse-start", "inverted-reuse":
				next.Repository.RepoID, next.Name = "43", "Orchard/ARCHIVE"
				switch name {
				case "prior-reuse":
					next.Until, gap = instant(0).Add(9*time.Second), ""
				case "missing-reuse-start":
					next.From, next.Until = time.Time{}, instant(3)
				case "inverted-reuse":
					next.From, next.Until = instant(3), instant(2)
				}
				p.timeline.Names = append(p.timeline.Names, next)
			case "intervening-reuse", "overlapping-rename", "future-reuse":
				next.Repository.RepoID, next.Name = "43", "Orchard/ARCHIVE"
				next.From, next.Until = instant(2), instant(3)
				if name == "overlapping-rename" {
					next.Repository, next.Name = first.Repository, "orchard/next"
				}
				if name == "future-reuse" {
					next.From, next.Until, gap = instant(15), time.Time{}, ""
				}
				p.timeline.Names = append(p.timeline.Names, next)
			case "reuse-after-rename":
				first.Until, next.From, next.Name = instant(5), instant(5), "orchard/new"
				other := next
				other.Repository.RepoID, other.Name = "43", "Orchard/ARCHIVE"
				p.timeline.Names = append(p.timeline.Names, next, other)
				gap = ""
			case "reused-name":
				first.Repository.RepoID = "43"
				gap = captain.SeatVacant
			case "expired-alias":
				first.Until = instant(0).Add(9 * time.Second)
			case "missing-alias-start":
				first.From = time.Time{}
			case "inverted-alias":
				first.From, first.Until = instant(2), instant(1)
			case "future-alias":
				first.From = instant(1)
			case "spanning-bindings":
				first.Until = instant(0).Add(10500 * time.Millisecond)
				next.From = first.Until
				p.timeline.Names = append(p.timeline.Names, next)
			case "case-only", "continuous-rename", "interrupted-rename":
				first.Name = "Orchard/ARCHIVE"
				first.Until, next.From = instant(5), instant(5)
				if name != "case-only" {
					next.Name = "orchard/renamed"
				}
				if name == "interrupted-rename" {
					next.From = next.From.Add(time.Nanosecond)
				} else {
					gap = ""
				}
				p.timeline.Names = []captain.HistoryName{next, *first}
			case "past-overlap", "future-overlap":
				other := p.timeline.Owners[0]
				other.Workspace, other.From, other.Until = b.String(), instant(1), instant(5)
				gap = captain.SeatVacant
				if name == "future-overlap" {
					other.From, other.Until, gap = instant(15), instant(20), ""
				}
				p.timeline.Owners = append(p.timeline.Owners, other)
			case "selected":
				gap = ""
			}
			p.timeline.Partitions[a] = part
			got := p.timeline.bind(t.Context(), p.At, p)(0, p.Repo, instant(10))
			if read {
				p.expectReads(t, a)
			} else {
				p.expectReads(t)
			}
			if gap != "" {
				expectSeatGap(t, got, gap)
			} else {
				p.expectSeat(t, got, a, 0)
			}
			if (name == "future-overlap" || name == "future-reuse") && got.seat.Until != instant(15) {
				t.Errorf("seat extended through contradiction: %+v", got.seat)
			}
		})
	}

	for _, transfer := range []string{"same-workspace-transfer", "cross-workspace-transfer"} {
		for _, point := range []string{"before", "boundary", "after", "fresh", "straddling", "one-snapshot"} {
			t.Run(transfer+"/"+point, func(t *testing.T) {
				p, a, b := declarationFixture(t)
				next := a
				if transfer == "cross-workspace-transfer" {
					next = b
				}
				p.timeline.Owners[0].Until = instant(10)
				p.timeline.Owners = append(p.timeline.Owners, interval{Repo: p.Repo, Workspace: next.String(), From: instant(10), Verified: true})
				p.appendRow(t, next, captain.CategoryClaimed, instant(12))
				before := instant(10).Add(-time.Nanosecond)
				p.timeline.Times[before] = actTiming{declarationClock(), time.Nanosecond}
				if point == "straddling" {
					p.timeline.Times[instant(10)] = actTiming{declarationClock(), time.Second}
				}
				resolve := p.timeline.bind(t.Context(), p.At, p)
				switch point {
				case "one-snapshot":
					old := resolve(0, p.Repo, before)
					p.expectSeat(t, old, a, 0)
					boundary := resolve(1, p.Repo, instant(10))
					expectSeatGap(t, boundary, captain.SeatVacant)
					fresh := resolve(2, p.Repo, instant(15))
					p.expectSeat(t, fresh, next, 1)
					if old.seat.Until != instant(10) || boundary.owner != p.timeline.Owners[1] || fresh.seat.From.Before(instant(10)) {
						t.Errorf("transfer crossed windows: %+v, %+v, %+v", old, boundary, fresh)
					}
					if next == a {
						p.expectReads(t, a)
					} else {
						p.expectReads(t, a, b)
					}
				case "before":
					got := resolve(0, p.Repo, before)
					p.expectSeat(t, got, a, 0)
					if got.seat.Until != instant(10) {
						t.Fatalf("old tenure ends %v", got.seat.Until)
					}
					p.expectReads(t, a)
				case "boundary", "after":
					minute := 10
					if point == "after" {
						minute++
					}
					got := resolve(0, p.Repo, instant(minute))
					expectSeatGap(t, got, captain.SeatVacant)
					if got.owner.Workspace != next.String() {
						t.Errorf("owner after transfer %+v", got.owner)
					}
					p.expectReads(t, next)
				case "fresh":
					p.expectSeat(t, resolve(0, p.Repo, instant(15)), next, 1)
					p.expectReads(t, next)
				case "straddling":
					got := resolve(0, p.Repo, instant(10))
					p.expectReads(t)
					expectSeatGap(t, got, captain.SeatBindingUnknown)
				}
			})
		}
	}
}

func expectMissingSeat(t *testing.T, got Authority, commentID string, owner, offer bool) {
	t.Helper()
	gaps := []Reason{missingExact()}
	for _, code := range []string{"seat_interval", "seat_mark", "seat_subject", "holder_provider", "holder_host", "holder_id", "holder_verification"} {
		gaps = append(gaps, Reason{code, commentID})
	}
	if owner {
		gaps = append(gaps, Reason{"wrong_workspace", commentID})
	} else {
		gaps = append(gaps, Reason{"ownership", commentID})
	}
	if offer {
		gaps = append(gaps, Reason{"seat_offer_unproven", commentID})
	}
	checkProof(t, got, false, nil, gaps...)
}

func TestDeclarationSeatSnapshot(t *testing.T) {
	archive := loadExample(t)
	for _, tc := range []struct {
		name, code string
	}{
		{"unauthenticated", "unauthenticated_snapshot"},
		{"dependent", "dependent_snapshot"},
		{"wrong-repository", "wrong_repository"},
		{"wrong-time", "wrong_snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _ := declarationFixture(t)
			switch tc.name {
			case "unauthenticated":
				p.Authenticated = false
			case "dependent":
				p.Independent = false
			case "wrong-repository":
				p.Repo.RepoID = "43"
			case "wrong-time":
				p.At = instant(59)
			}
			out, s, gaps := verifySnapshot(t.Context(), exampleRepository(), instant(60), p, archive, productionLimits())
			p.expectReads(t)
			if p.requests != 1 || len(p.results) != 0 || !reflect.DeepEqual(s, evidenceSnapshot{}) || !slices.Equal(gaps, []string{tc.code}) {
				t.Fatalf("rejected envelope requests=%d resolutions=%d gaps=%v", p.requests, len(p.results), gaps)
			}
			checkProof(t, out["ADR-004"], false, nil, Reason{tc.code, "ADR-004"}, missingExact())
		})
	}

	for _, name := range []string{"prefilled-no-resolver", "nil-adapter", "forged-prefilled-gap"} {
		t.Run(name, func(t *testing.T) {
			p, _, _ := declarationFixture(t)
			p.noResolver = true
			event := approval(toolsDigest, 1)
			switch name {
			case "nil-adapter":
				event.Owner, event.Seat = interval{}, captainSeat{}
			case "forged-prefilled-gap":
				event.seatGap = captain.SeatOfferUnproven
			}
			p.Acts = []act{event}
			s, gaps := fetchEvidence(t.Context(), p.Repo, p.At, p)
			if len(gaps) != 0 || len(s.Acts) != 1 || p.requests != 1 {
				t.Fatalf("calls=%d acts=%d gaps=%v", p.requests, len(s.Acts), gaps)
			}
			cloned := s.Acts[0]
			if cloned.Owner != (interval{}) || cloned.Seat != (captainSeat{}) || cloned.seatGap != "" {
				t.Errorf("injected owner=%q holder=%q gap=%q survived on clone", cloned.Owner.Workspace, cloned.Seat.Subject, cloned.seatGap)
			}
			expectMissingSeat(t, toolsProof(t, archive, p), event.Current.ID, false, false)
			if p.requests != 2 || p.Acts[0] != event {
				t.Errorf("provider changed or fetched again: requests=%d act=%+v", p.requests, p.Acts[0])
			}
			p.expectReads(t)
		})
	}

	for _, name := range []string{"unavailable-history", "missing-provisional-inputs", "missing-observation", "missing-marks", "missing-owner"} {
		t.Run(name, func(t *testing.T) {
			p, a, _ := declarationFixture(t)
			part := p.timeline.Partitions[a]
			gap := captain.SeatOrderUnknown
			switch name {
			case "unavailable-history":
				p.readErr = errors.New("partition unavailable")
				gap = "seat_history_unavailable"
			case "missing-provisional-inputs":
				p.timeline.Times = nil
			case "missing-observation":
				part.Observations = nil
			case "missing-marks":
				part.Marks = nil
				gap = captain.SeatMarkUnproven
			case "missing-owner":
				p.timeline.Owners = nil
				gap = captain.SeatBindingUnknown
			}
			p.timeline.Partitions[a] = part
			out, s, gaps := verifySnapshot(t.Context(), p.Repo, p.At, p, archive, productionLimits())
			owned := name != "missing-provisional-inputs" && name != "missing-owner"
			if owned {
				p.expectReads(t, a)
			} else {
				p.expectReads(t)
			}
			if len(gaps) != 0 || len(s.Acts) != 4 || p.requests != 1 || len(p.results) != 4 {
				t.Fatalf("calls=%d resolves=%d acts=%d gaps=%v", p.requests, len(p.results), len(s.Acts), gaps)
			}
			for i, event := range s.Acts {
				expectSeatGap(t, p.results[i], gap)
				if event.Seat != (captainSeat{}) || event.Owner.Verified != owned || event.seatGap != gap {
					t.Errorf("unproved fields on clone: %+v", event)
				}
			}
			expectMissingSeat(t, out["ADR-004"], approval(toolsDigest, 1).Current.ID, owned, false)
		})
	}

	t.Run("offer-gap", func(t *testing.T) {
		p, a, _ := declarationFixture(t)
		p.appendRow(t, a, captain.CategoryHandoverOffered, instant(2))
		p.appendRow(t, a, captain.CategoryAssigned, instant(3))
		event := approval(toolsDigest, 10)
		event.Current.Author.ID = 72
		event.Attested = event.Current
		for i := range p.Acts {
			if p.Acts[i].Digest == toolsDigest {
				p.Acts[i] = event
			}
		}
		s, gaps := fetchEvidence(t.Context(), p.Repo, p.At, p)
		if len(gaps) != 0 || len(s.Acts) != 4 || len(p.results) != 4 || p.requests != 1 {
			t.Fatalf("calls=%d resolves=%d acts=%d gaps=%v", p.requests, len(p.results), len(s.Acts), gaps)
		}
		p.expectReads(t, a)
		for i, current := range s.Acts {
			if current.Digest == toolsDigest {
				expectSeatGap(t, p.results[i], captain.SeatOfferUnproven)
				if current.Seat != (captainSeat{}) || current.seatGap != captain.SeatOfferUnproven || current.Owner.Workspace != a.String() {
					t.Errorf("proofless offer lost on clone %+v", current)
				}
			} else {
				p.expectSeat(t, p.results[i], a, 0)
			}
		}
		got := toolsProof(t, archive, p)
		if !includes(got.Incomplete, "seat_offer_unproven", event.Current.ID) {
			t.Errorf("VerifyAuthority missing seat_offer_unproven for comment %q", event.Current.ID)
		}
		expectMissingSeat(t, got, event.Current.ID, true, true)
		result := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, rulingQuery(), p)
		expectMissingSeat(t, result.Authority["ADR-004"], event.Current.ID, true, true)
		checkProof(t, result.Authority["ADR-001"], true, map[string]UseClass{importPass().MemberDigest: Exact})
		if result.Complete || result.Paths[db].Clauses[store].State != Governing || p.requests != 3 {
			t.Errorf("offer gap escaped affected declaration: complete=%t store=%+v requests=%d", result.Complete, result.Paths[db].Clauses[store], p.requests)
		}
		p.expectReads(t, a, a, a)
	})

	t.Run("one-load-per-account", func(t *testing.T) {
		p, a, b := declarationFixture(t)
		p.timeline.Owners[0].Until = instant(10)
		p.timeline.Owners = append(p.timeline.Owners, interval{Repo: p.Repo, Workspace: b.String(), From: instant(10), Verified: true})
		p.appendRow(t, b, captain.CategoryClaimed, instant(12))
		edit := approval(toolsDigest, 20)
		edit.Current.Edited, edit.EditsVerified = true, true
		edit.Current.At = edit.Current.At.In(time.FixedZone("forge", 3600))
		edit.Attested = edit.Current
		p.Acts = []act{edit, approval(toolsDigest, 1), exampleAct("replace", toolsIssue, toolsDigest, alternate(p.Catalog, "c"), 15),
			exampleAct("withdraw", toolsIssue, toolsDigest, "", 5)}
		for i, id := range []uuid.UUID{a, b, a, b} {
			p.Acts[i].Owner.Workspace, p.Acts[i].Seat.Workspace = id.String(), id.String()
		}
		before := slices.Clone(p.Acts)
		s, gaps := fetchEvidence(t.Context(), p.Repo, p.At, p)
		p.expectReads(t, b, a)
		if p.requests != 1 || len(p.results) != 4 || len(s.Acts) != 4 || len(gaps) != 0 || !slices.Equal(p.Acts, before) {
			t.Fatalf("provider changed or calls=%d acts=%d gaps=%v", p.requests, len(s.Acts), gaps)
		}
		for i, id := range []uuid.UUID{b, a, b, a} {
			p.expectSeat(t, p.results[i], id, []int{1, 0, 1, 0}[i])
			if s.Acts[i].Owner.Workspace != id.String() || s.Acts[i].Seat.Workspace != id.String() || s.Acts[i].Current.At != before[i].Current.At.UTC() {
				t.Errorf("wrong epoch for %s at %v", s.Acts[i].Action, s.Acts[i].Current.At)
			}
		}
	})

	t.Run("immutable-inputs", func(t *testing.T) {
		p, a, _ := declarationFixture(t)
		resolve := p.timeline.bind(t.Context(), p.At, p)
		p.expectReads(t)
		p.timeline.Owners[0].Workspace = ""
		p.timeline.Names[0].Name = "wrong/name"
		p.timeline.Partitions[a].Marks[0].Status = captain.MarkUnproven
		clear(p.timeline.Partitions[a].Observations)
		clear(p.timeline.Partitions)
		clear(p.timeline.Times)
		first := resolve(1, p.Repo, instant(1))
		p.expectSeat(t, first, a, 0)
		p.rows[a][0].Payload[0] = '!'
		p.readErr = errors.New("reader offline")
		if again := resolve(2, p.Repo, instant(5)); again != first {
			t.Errorf("pinned proof changed from %+v to %+v", first, again)
		}
		p.expectReads(t, a)
	})

	t.Run("candidate-independent", func(t *testing.T) {
		p, a, b := declarationFixture(t)
		p.Acts = []act{approval(toolsDigest, 1)}
		p.Acts[0].Owner.Workspace, p.Acts[0].Seat.Workspace = b.String(), b.String()
		p.Acts[0].Current.Author.ID, p.Acts[0].Seat.Holder.ID = 72, 72
		p.Acts[0].Attested = p.Acts[0].Current
		checkProof(t, toolsProof(t, archive, p), false, nil, missingExact())
		p.Acts[0].Current.Author.ID = 71
		p.Acts[0].Attested = p.Acts[0].Current
		files := readExample(t)
		replaceFile(t, files, toolsFile, "src/**", "lib/**")
		checkProof(t, toolsProof(t, loadFiles(t, files), p), false, map[string]UseClass{toolsDigest: Competitor}, missingExact())
		if p.requests != 2 || len(p.results) != 2 {
			t.Fatalf("requests=%d results=%d", p.requests, len(p.results))
		}
		p.expectReads(t, a, a)
		for _, proof := range p.results {
			p.expectSeat(t, proof, a, 0)
		}
	})

	t.Run("snapshot-and-ruling-parity", func(t *testing.T) {
		p, a, _ := declarationFixture(t)
		p.Acts[0].seatGap = captain.SeatOfferUnproven
		before := rulingExample(t).evidenceSnapshot
		before.Acts = slices.Clone(p.Acts)
		want := before
		want.conflicting = map[string]bool{}
		want.Acts = slices.Clone(before.Acts)
		owner := interval{p.Repo, a.String(), instant(0), time.Time{}, true}
		for i := range want.Acts {
			event := &want.Acts[i]
			event.Owner, event.seatGap = owner, ""
			event.Seat.interval = owner
			event.Seat.From = instant(0).Add(11*time.Second + time.Nanosecond)
		}
		out, s, gaps := verifySnapshot(t.Context(), p.Repo, p.At, p, archive, productionLimits())
		if p.requests != 1 || len(gaps) != 0 || !reflect.DeepEqual(s, want) || !reflect.DeepEqual(p.evidenceSnapshot, before) {
			t.Fatalf("pinned snapshot or provider changed: requests=%d gaps=%v acts=%+v", p.requests, gaps, s.Acts)
		}
		p.expectReads(t, a)
		result := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, rulingQuery(), p)
		if p.requests != 2 || !result.Complete || !reflect.DeepEqual(out, result.Authority) || !reflect.DeepEqual(p.evidenceSnapshot, before) {
			t.Fatalf("Check changed snapshot, rulings or authority: requests=%d complete=%t", p.requests, result.Complete)
		}
		p.expectReads(t, a, a)
		for id, statement := range exampleStatements() {
			checkProof(t, out[id], true, map[string]UseClass{putStatement(Catalog{}, statement): Exact})
		}
		wantCaptainResult(t, result.Rulings)
	})
}
