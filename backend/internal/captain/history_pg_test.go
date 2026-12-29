package captain

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

const (
	ann      = "github:a"
	ben      = "github:b"
	cy       = "github:c"
	seatRepo = "org/demo"
)

func historyTime(second int) time.Time {
	return time.Date(2026, 12, 13, 0, 0, second, 0, time.UTC)
}

func testClock() ClockBound {
	return ClockBound{Known: true, Comparable: true, Resolution: time.Nanosecond}
}

func testAct(at time.Time) HistoryAct {
	return HistoryAct{At: at, Clock: testClock(), Precision: time.Nanosecond}
}

func seatUser(subject string) identity.ForgeUser {
	return identity.ForgeUser{Provider: "github", Host: "forge.example", Subject: subject, UserID: map[string]int64{ann: 71, ben: 72, cy: 73}[subject]}
}

func historyInputs(account uuid.UUID, start time.Time) HistoryEvidence {
	repo := HistoryRepository{"github", "forge.example", "47"}
	window := HistoryWindow{From: start}
	return HistoryEvidence{
		AccountID: account, Repository: repo, Ownership: window,
		Names:        []HistoryName{{window, repo, seatRepo}},
		Observations: make(map[int64]HistoryObservation),
	}
}

type seatStep struct {
	kind    string
	fields  map[string]any
	actor   *string
	role    *audit.ActorKind
	link    int
	untimed bool
}

func step(kind, subject string) seatStep {
	f := map[string]any{"repo": seatRepo, "subject": subject, "identity_verified": true}
	if kind == CategoryClaimed || kind == CategoryAssigned || kind == CategoryHandoverOffered {
		u := seatUser(subject)
		f["verified_forge_identity"] = map[string]any{"provider": u.Provider, "host": u.Host, "user_id": fmt.Sprint(u.UserID)}
	}
	if kind == CategoryClaimed {
		f["claim_verified"] = true
	}
	return seatStep{kind: kind, fields: f, actor: &subject, role: new(audit.ActorUser), link: -1}
}

func (s seatStep) with(key string, v any) seatStep {
	s.fields[key] = v
	return s
}

func (s seatStep) without(key string) seatStep {
	delete(s.fields, key)
	return s
}

func (s seatStep) tuple(key string, v any) seatStep {
	s.fields["verified_forge_identity"].(map[string]any)[key] = v
	return s
}

func seatClaim(who string) seatStep { return step(CategoryClaimed, who) }
func loss(who string) seatStep      { return step(CategoryRelinquished, who) }
func offer(from, to string) seatStep {
	return step(CategoryHandoverOffered, from).with("successor", to).with("successor_identity_verified", true)
}
func accept(from, to string, link int) seatStep {
	s := step(CategoryAssigned, to).with("previous_captain", from)
	s.link = link
	return s
}
func withdraw(from, to string, link int) seatStep {
	s := step(CategoryHandoverWithdrawn, from).with("successor", to)
	s.link = link
	return s
}

type seatFixture struct {
	h    *History
	in   HistoryEvidence
	rows []*audit.Entry
}

func rowKey(e *audit.Entry) HistoryRow {
	return HistoryRow{*e.AccountID, e.Sequence, e.EntryHash}
}

// Construct wire data independently of admission and evidence checks. Rehash
// after each edit so later links, observation keys and pin always agree.
func historyFixture(t *testing.T, steps ...seatStep) seatFixture {
	t.Helper()
	id := uuid.New()
	in := historyInputs(id, historyTime(0))
	start := HistoryHead{AccountID: id, Snapshot: historyTime(1)}
	var rows []*audit.Entry
	for i, s := range steps {
		at := historyTime(10 * (i + 1))
		if _, ok := s.fields["seat_precommit_at"]; !ok && !s.untimed {
			s.fields["seat_precommit_at"] = at.Format(time.RFC3339Nano)
		}
		if s.link >= 0 {
			s.fields["offer_entry_hash"] = rows[s.link].EntryHash
		}
		raw, err := json.Marshal(s.fields)
		if err != nil {
			t.Fatal(err)
		}
		e := &audit.Entry{Sequence: int64(i+1) * 2, AccountID: &id, Category: s.kind, ActorKind: s.role, ActorSubject: s.actor,
			Payload: raw, Timestamp: historyTime(5 - i)}
		if i > 0 {
			e.PrevHash = &rows[i-1].EntryHash
		}
		rows = append(rows, e)
		rechainHistory(t, rows, i)
		key := rowKey(e)
		in.Observations[e.Sequence] = HistoryObservation{key, at.Add(2 * time.Second), testClock(), testClock(), HistoryCoverage{start, true, true}}
		if s.kind == CategoryClaimed || s.kind == CategoryAssigned {
			in.Marks = append(in.Marks, HistoryMark{HistoryWindow: in.Ownership, Repository: in.Repository, Assignment: key, Status: MarkInapplicable})
		}
	}
	last := rows[len(rows)-1]
	head := HistoryHead{id, historyTime(120), last.Sequence, last.EntryHash}
	h, err := VerifyHistory(&id, head.Snapshot, frozenPin{head, true}, rows)
	if err != nil {
		t.Fatal(err)
	}
	return seatFixture{h, in, rows}
}

func (f seatFixture) expect(t *testing.T, act HistoryAct, subject string, index int, want SeatGap) HistorySeat {
	t.Helper()
	got, gap := f.h.SeatAt(act, f.in)
	if gap != want || (want != "" && got != (HistorySeat{})) {
		t.Fatalf("at %s got %q holder %q, want gap %q holder %q (check captain/README.md and adrclause/README.md)", act.At, gap, got.Holder.Subject, want, subject)
	}
	if want == "" && (got.Holder != seatUser(subject) || got.Repository != f.in.Repository || got.Assignment != rowKey(f.rows[index]) ||
		got.From.IsZero() || act.At.Before(got.From) || (!got.Until.IsZero() && !act.At.Before(got.Until))) {
		t.Fatalf("at %s got %+v, want %s from row %d", act.At, got, subject, index)
	}
	return got
}

func (f seatFixture) seated(t *testing.T, at int, who string, index int) HistorySeat {
	t.Helper()
	return f.expect(t, testAct(historyTime(at)), who, index, "")
}

func (f seatFixture) gap(t *testing.T, at int, reason SeatGap) {
	t.Helper()
	f.expect(t, testAct(historyTime(at)), "", -1, reason)
}

func TestHistoryTenure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		at    int
		who   string
		index int
		gap   SeatGap
	}{
		{"initial-vacancy", 5, "", 0, SeatVacant},
		{"verified-claim", 15, ann, 0, ""},
		{"offer-alone", 25, ann, 0, ""},
		{"withdrawal", 35, ann, 0, ""},
		{"overwritten-offer", 55, ann, 0, ""},
		{"acceptance", 65, ben, 5, ""},
		{"relinquishment", 75, "", 0, SeatVacant},
		{"vacancy-gap", 79, "", 0, SeatVacant},
		{"reclaim", 85, ann, 7, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := historyFixture(t, seatClaim(ann), offer(ann, ben), withdraw(ann, ben, 1), offer(ann, cy), offer(ann, ben), accept(ann, ben, 4), loss(ben), seatClaim(ann))
			f.expect(t, testAct(historyTime(tc.at)), tc.who, tc.index, tc.gap)
			for _, at := range []int{10, 60, 70, 80} {
				f.gap(t, at, SeatOrderUnknown)
			}
			f.seated(t, 45, ann, 0)
		})
	}
	t.Run("same-subject-legacy-claim", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann).without("verified_forge_identity"), loss(ann), seatClaim(ann))
		f.gap(t, 5, SeatVacant)
		f.gap(t, 15, SeatIdentityUnproven)
		f.gap(t, 25, SeatVacant)
		f.seated(t, 35, ann, 2)
	})
	t.Run("legacy-to-unproven-successor", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann).without("verified_forge_identity"), offer(ann, ben), accept(ann, ben, 1))
		f.gap(t, 25, SeatIdentityUnproven)
		f.gap(t, 35, SeatOfferUnproven)
	})
	t.Run("legacy-untimed", func(t *testing.T) {
		a := seatClaim(ann).without("verified_forge_identity")
		a.untimed = true
		f := historyFixture(t, a, offer(ann, ben), accept(ann, ben, 1))
		f.gap(t, 25, SeatOrderUnknown)
		f.gap(t, 35, SeatOfferUnproven)
	})
	t.Run("untimed-relinquish", func(t *testing.T) {
		release := loss(ann)
		release.untimed = true
		f := historyFixture(t, seatClaim(ann), release, seatClaim(ben), loss(ben), seatClaim(cy))
		f.gap(t, 25, SeatOrderUnknown)
		f.gap(t, 35, SeatTransitionUnknown)
		f.gap(t, 45, SeatVacant)
		f.seated(t, 55, cy, 4)

		// Ann's untimed release cannot clear a different holder.
		f = historyFixture(t, seatClaim(cy), release, seatClaim(ben), loss(ben))
		f.gap(t, 45, SeatTransitionUnknown)
	})
	t.Run("vacant-relinquish", func(t *testing.T) {
		f := historyFixture(t, loss(ann), seatClaim(ben), loss(ben), seatClaim(cy))
		f.gap(t, 5, SeatVacant)
		f.gap(t, 15, SeatTransitionUnknown)
		f.gap(t, 25, SeatTransitionUnknown)
		f.gap(t, 35, SeatVacant)
		f.seated(t, 45, cy, 3)
	})
	t.Run("untimed-vacant-relinquish", func(t *testing.T) {
		release := loss(ann)
		release.untimed = true
		f := historyFixture(t, release, seatClaim(ben), loss(ben), seatClaim(cy))
		f.gap(t, 15, SeatOrderUnknown)
		f.gap(t, 25, SeatTransitionUnknown)
		f.gap(t, 35, SeatVacant)
		f.seated(t, 45, cy, 3)
	})
	t.Run("ambiguous-relinquish", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), loss(ann), seatClaim(ben), loss(ben), seatClaim(cy))
		other := f.in.Repository
		other.RepoID = "48"
		f.in.Names = append(f.in.Names, HistoryName{HistoryWindow{historyTime(20), historyTime(22)}, other, seatRepo})
		f.seated(t, 15, ann, 0)
		f.gap(t, 25, SeatBindingUnknown)
		f.gap(t, 35, SeatTransitionUnknown)
		f.gap(t, 45, SeatVacant)
		f.seated(t, 55, cy, 4)
	})
	t.Run("fresh-claim-after-vacancy", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben).without("verified_forge_identity"), accept(ann, ben, 1), loss(ben), seatClaim(cy))
		f.seated(t, 25, ann, 0)
		f.gap(t, 35, SeatOfferUnproven)
		f.gap(t, 45, SeatVacant)
		f.seated(t, 55, cy, 4)
	})
	for _, tc := range []struct {
		name    string
		changes []seatStep
		want    SeatGap
	}{
		{"stale", []seatStep{offer(ann, ben), offer(ann, ben), accept(ann, ben, 1)}, SeatTransitionUnknown},
		{"withdrawn", []seatStep{offer(ann, ben), withdraw(ann, ben, 1), accept(ann, ben, 1)}, SeatTransitionUnknown},
		{"missing", []seatStep{accept(ann, ben, -1).with("offer_entry_hash", strings.Repeat("b", 64))}, SeatTransitionUnknown},
		{"wrong-hash", []seatStep{offer(ann, ben), withdraw(ann, ben, 1), offer(ann, ben), accept(ann, ben, 1)}, SeatTransitionUnknown},
		{"wrong-previous-holder", []seatStep{offer(ann, ben), accept(cy, ben, 1)}, SeatTransitionUnknown},
		{"different-named-successor", []seatStep{offer(ann, cy), accept(ann, ben, 1)}, SeatTransitionUnknown},
		{"occupied-claim", []seatStep{seatClaim(ben)}, SeatTransitionUnknown},
		{"malformed-transition", []seatStep{offer(ann, ben), accept(ann, ben, 1).with("subject", []string{ben})}, SeatTransitionUnknown},
		{"invalid-new-proof", []seatStep{offer(ann, ben), accept(ann, ben, 1).with("verified_forge_identity", 4)}, SeatIdentityUnproven},
		{"proven-to-legacy", []seatStep{offer(ann, ben), accept(ann, ben, 1).without("verified_forge_identity")}, SeatIdentityUnproven},
		{"wrong-relinquisher", []seatStep{loss(ben)}, SeatTransitionUnknown},
		{"self-offer", []seatStep{offer(ann, ann), accept(ann, ann, 1)}, SeatTransitionUnknown},
		{"wrong-offerer", []seatStep{offer(cy, ben), accept(ann, ben, 1)}, SeatOfferUnproven},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append([]seatStep{seatClaim(ann)}, tc.changes...)
			f := historyFixture(t, steps...)
			at := 10 * len(steps)
			f.seated(t, at-1, ann, 0)
			f.gap(t, at+1, SeatOrderUnknown)
			f.gap(t, at+3, tc.want)
		})
	}
	for _, tc := range []struct {
		name string
		w    seatStep
	}{
		{"withdraw-wrong-hash", withdraw(ann, ben, 0)},
		{"withdraw-wrong-offerer", withdraw(cy, ben, 1)},
		{"withdraw-wrong-successor", withdraw(ann, cy, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := historyFixture(t, seatClaim(ann), offer(ann, ben), tc.w, offer(ann, ben), accept(ann, ben, 3))
			f.seated(t, 25, ann, 0)
			f.seated(t, 45, ann, 0)
			f.gap(t, 55, SeatOrderUnknown)
		})
	}
}

func TestHistoryEvidence(t *testing.T) {
	missing, agent, mismatch, noKind := seatClaim(ann), seatClaim(ann), seatClaim(ann), seatClaim(ann)
	missing.actor = nil
	noKind.role = nil
	agent.role = new(audit.ActorAgent)
	mismatch.actor = new(ben)
	for _, tc := range []struct {
		name  string
		event seatStep
	}{
		{"legacy-absence", seatClaim(ann).without("verified_forge_identity")},
		{"unqualified", seatClaim("a").tuple("user_id", "71")},
		{"false-identity-flag", seatClaim(ann).with("identity_verified", false)},
		{"missing-actor", missing}, {"missing-actor-kind", noKind}, {"agent", agent}, {"mismatched-actor", mismatch},
		{"wrong-provider", seatClaim("gitlab:a").tuple("provider", "gitlab").tuple("user_id", "71")},
		{"wrong-host", seatClaim(ann).tuple("host", "other.example")},
		{"absent-claim-flag", seatClaim(ann).without("claim_verified")},
		{"trivial-claim", seatClaim(ann).with("claim_verified", false)},
		{"null-identity", seatClaim(ann).with("verified_forge_identity", nil)},
		{"empty-identity", seatClaim(ann).with("verified_forge_identity", map[string]any{})},
		{"noncanonical", seatClaim(ann).tuple("user_id", "071")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := historyFixture(t, tc.event)
			f.gap(t, 15, SeatIdentityUnproven)
		})
	}
	for _, tc := range []struct {
		name  string
		event seatStep
	}{
		{"assignment-missing", accept(ann, ben, 1).without("verified_forge_identity")},
		{"assignment-false", accept(ann, ben, 1).with("identity_verified", false)},
		{"assignment-noncanonical", accept(ann, ben, 1).tuple("user_id", "072")},
		{"assignment-wrong-host", accept(ann, ben, 1).tuple("host", "other.example")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := historyFixture(t, seatClaim(ann), offer(ann, ben), tc.event)
			f.seated(t, 25, ann, 0)
			f.gap(t, 35, SeatIdentityUnproven)
		})
	}
	for _, name := range []string{
		"proven-inapplicability", "unproven-mark", "unknown-mark", "interrupted-coverage",
		"wrong-assignment", "wrong-hash", "wrong-repository", "wrong-account",
		"overlap", "unrelated-tenure", "plain-delegation", "clearance-before",
		"clearance-after", "confirmation-at-claim", "confirmation-at-act", "wrong-confirming-actor",
		"missing-confirmation-proof",
	} {
		t.Run(name, func(t *testing.T) {
			f := historyFixture(t, seatClaim(ann), step("delegation_confirmed", ann))
			m := &f.in.Marks[0]
			m.Status, m.ConfirmedAt, m.ConfirmedBy, m.ProofBearing = MarkUnmarked, historyTime(22), seatUser(ann), true
			switch name {
			case "proven-inapplicability":
				m.Status = MarkInapplicable
				f.seated(t, 25, ann, 0)
				return
			case "unproven-mark":
				m.Status = MarkUnproven
			case "unknown-mark":
				m.Status = ""
			case "interrupted-coverage":
				next := *m
				m.Until, next.From = historyTime(24), historyTime(26)
				f.in.Marks = append(f.in.Marks, next)
				f.seated(t, 23, ann, 0)
				f.seated(t, 27, ann, 0)
			case "wrong-assignment":
				m.Assignment.Sequence++
			case "wrong-hash":
				m.Assignment.EntryHash = strings.Repeat("9", 64)
			case "wrong-repository":
				m.Repository.RepoID = "48"
			case "wrong-account":
				m.Assignment.AccountID = uuid.New()
			case "overlap":
				f.in.Marks = append(f.in.Marks, *m)
			case "unrelated-tenure":
				f = historyFixture(t, seatClaim(ann), loss(ann), seatClaim(ann))
				f.in.Marks = f.in.Marks[:1]
				f.seated(t, 15, ann, 0)
				f.gap(t, 35, SeatMarkUnproven)
				return
			case "plain-delegation":
				f.in.Marks = nil
			case "clearance-before":
				m.Until = historyTime(27)
				got := f.seated(t, 25, ann, 0)
				if !got.From.Equal(historyTime(22).Add(time.Nanosecond)) || !got.Until.Equal(m.Until) {
					t.Fatalf("mark window %+v", got)
				}
				f.gap(t, 27, SeatMarkUnproven)
				return
			case "clearance-after":
				m.ConfirmedAt = historyTime(26)
			case "confirmation-at-claim":
				m.ConfirmedAt = historyTime(12)
			case "confirmation-at-act":
				m.ConfirmedAt = historyTime(25)
			case "wrong-confirming-actor":
				m.ConfirmedBy = seatUser(ben)
			case "missing-confirmation-proof":
				m.ProofBearing = false
			}
			f.gap(t, 25, SeatMarkUnproven)
		})
	}
	t.Run("outgoing-offer-mark-only", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben), accept(ann, ben, 1))
		m := f.in.Marks[0]
		m.Assignment, m.Status = rowKey(f.rows[1]), MarkUnproven
		f.in.Marks = append(f.in.Marks, m)
		f.seated(t, 25, ann, 0)
		f.seated(t, 35, ben, 2)
	})
	t.Run("matching-offer-unproven-outgoing", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann).without("verified_forge_identity"), offer(ann, ben), accept(ann, ben, 1))
		f.gap(t, 35, SeatOfferUnproven)
	})
	t.Run("unmarked-successor", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben), accept(ann, ben, 1))
		f.in.Marks[1].Status = MarkUnmarked
		f.seated(t, 35, ben, 2)
	})
	t.Run("marked-successor", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben), accept(ann, ben, 1))
		f.in.Marks[1].Status = MarkUnproven
		f.seated(t, 25, ann, 0)
		f.gap(t, 35, SeatMarkUnproven)
	})
}

func TestHistoryOfferProof(t *testing.T) {
	t.Run("unproven-ancestor", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben).without("verified_forge_identity"), accept(ann, ben, 1),
			offer(ben, cy), accept(ben, cy, 3), offer(cy, ann), accept(cy, ann, 5), loss(ann), seatClaim(ann))
		f.seated(t, 25, ann, 0)
		for _, at := range []int{35, 45, 55, 65, 75} {
			f.gap(t, at, SeatOfferUnproven)
		}
		f.gap(t, 85, SeatVacant)
		f.seated(t, 95, ann, 8)
	})
	t.Run("fresh-claim", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben).without("verified_forge_identity"), accept(ann, ben, 1),
			offer(ben, cy), accept(ben, cy, 3), loss(cy), seatClaim(cy), offer(cy, ben), accept(cy, ben, 7))
		f.seated(t, 25, ann, 0)
		f.gap(t, 35, SeatOfferUnproven)
		f.gap(t, 45, SeatOfferUnproven)
		f.gap(t, 55, SeatOfferUnproven)
		f.gap(t, 65, SeatVacant)
		f.seated(t, 75, cy, 6)
		f.seated(t, 95, ben, 8)
	})
	for _, name := range []string{
		"matching", "bearer-no-tuple", "reused-login-id", "different-host-same-id",
		"provider", "malformed", "unqualified", "false-flag",
		"actor", "legacy-outgoing", "trivial-outgoing", "marked-outgoing",
		"proofless-acceptance",
	} {
		t.Run(name, func(t *testing.T) {
			a, o, b := seatClaim(ann), offer(ann, ben), accept(ann, ben, 1)
			var before SeatGap
			after := SeatOfferUnproven
			switch name {
			case "matching":
				after = ""
			case "bearer-no-tuple":
				o.without("verified_forge_identity")
			case "reused-login-id":
				o.tuple("user_id", "171")
			case "different-host-same-id":
				o.tuple("host", "other.example")
			case "provider":
				o.tuple("provider", "gitlab")
			case "malformed":
				o.tuple("user_id", "071")
			case "unqualified":
				o.with("subject", "a")
				o.actor = new("a")
			case "false-flag":
				o.with("identity_verified", false)
			case "actor":
				o.actor = new(cy)
			case "legacy-outgoing":
				a.without("verified_forge_identity")
				before = SeatIdentityUnproven
			case "trivial-outgoing":
				a.with("claim_verified", false)
				before = SeatIdentityUnproven
			case "marked-outgoing":
				before = SeatMarkUnproven
			case "proofless-acceptance":
				b.without("verified_forge_identity")
				after = SeatIdentityUnproven
			}
			f := historyFixture(t, a, o, b, offer(ben, cy), accept(ben, cy, 3), loss(cy), seatClaim(ann))
			if name == "marked-outgoing" {
				m := &f.in.Marks[0]
				m.Status = MarkUnproven
				m.Until = historyTime(23)
				f.in.Marks = append(f.in.Marks, HistoryMark{HistoryWindow: HistoryWindow{From: historyTime(23)}, Repository: f.in.Repository, Assignment: m.Assignment, Status: MarkInapplicable})
				f.gap(t, 21, SeatMarkUnproven)
				before = ""
			}
			if before == "" {
				f.seated(t, 25, ann, 0)
			} else {
				f.gap(t, 25, before)
			}
			if after == "" {
				f.seated(t, 35, ben, 2)
				f.seated(t, 55, cy, 4)
			} else {
				f.gap(t, 35, after)
				f.gap(t, 45, after)
				f.gap(t, 55, SeatOfferUnproven)
			}
			f.gap(t, 65, SeatVacant)
			f.seated(t, 75, ann, 6)
		})
	}
	for _, name := range []string{"withdrawn-then-valid", "superseded-then-valid"} {
		t.Run(name, func(t *testing.T) {
			steps := []seatStep{seatClaim(ann), offer(ann, ben).without("verified_forge_identity")}
			if name == "withdrawn-then-valid" {
				steps = append(steps, withdraw(ann, ben, 1))
			}
			n := len(steps)
			steps = append(steps, offer(ann, ben), accept(ann, ben, n))
			f := historyFixture(t, steps...)
			f.seated(t, 10*(n+1)+5, ann, 0)
			f.seated(t, 10*(n+2)+5, ben, n+1)
		})
	}
}

func TestHistoryNameOverlap(t *testing.T) {
	f := historyFixture(t, seatClaim(ann))
	other := f.in.Repository
	other.RepoID = "48"
	w := HistoryWindow{historyTime(20), historyTime(30)}
	f.in.Names = append(f.in.Names, HistoryName{w, other, strings.ToUpper(seatRepo)})
	got := f.expect(t, testAct(w.From.Add(-time.Nanosecond)), ann, 0, "")
	if !got.Until.Equal(w.From) {
		t.Errorf("tenure ends at %s, want %s", got.Until, w.From)
	}
	for _, at := range []time.Time{w.From, historyTime(25), w.Until.Add(-time.Nanosecond), w.Until} {
		f.expect(t, testAct(at), "", -1, SeatBindingUnknown)
	}
}

func (f seatFixture) seenAt(index, second int) {
	seq := f.rows[index].Sequence
	o := f.in.Observations[seq]
	o.SeenAt = historyTime(second)
	f.in.Observations[seq] = o
}

func TestHistoryContradictoryRows(t *testing.T) {
	t.Run("outside-ownership", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), loss(ann).with("seat_precommit_at", historyTime(5).Format(time.RFC3339Nano)))
		f.in.Ownership.From = historyTime(8)
		f.seenAt(1, 6)
		f.gap(t, 15, SeatOrderUnknown)
	})
	t.Run("earliest-lower-bound", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), loss(ann), seatClaim(ben),
			loss(ben).with("seat_precommit_at", historyTime(15).Format(time.RFC3339Nano)))
		f.seenAt(3, 25)
		if got := f.seated(t, 14, ann, 0); !got.Until.Equal(historyTime(15)) {
			t.Fatalf("tenure ends at %s, want %s (check captain/README.md)", got.Until, historyTime(15))
		}
	})
	t.Run("later-change-overlaps-act", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), loss(ann),
			seatClaim(ben).with("seat_precommit_at", historyTime(15).Format(time.RFC3339Nano)))
		f.gap(t, 15, SeatOrderUnknown)
	})
	t.Run("recovery-requires-vacancy", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), loss(ann),
			seatClaim(ben).with("seat_precommit_at", historyTime(15).Format(time.RFC3339Nano)),
			seatClaim(cy), loss(ben), seatClaim(cy))
		f.seenAt(2, 16)
		f.gap(t, 35, SeatOrderUnknown)
		f.gap(t, 45, SeatOrderUnknown)
		f.gap(t, 55, SeatVacant)
		f.seated(t, 65, cy, 5)
	})
	for _, change := range []seatStep{seatClaim(ben), accept(ann, ben, -1)} {
		t.Run(change.kind, func(t *testing.T) {
			f := historyFixture(t, seatClaim(ann), loss(ann), change.with("seat_precommit_at", historyTime(15).Format(time.RFC3339Nano)))
			f.seenAt(2, 16)
			f.gap(t, 18, SeatOrderUnknown)
			f.gap(t, 35, SeatOrderUnknown)
			if got := f.seated(t, 14, ann, 0); !got.Until.Equal(historyTime(15)) {
				t.Fatalf("tenure crosses contradictory rows: %+v", got.HistoryWindow)
			}
		})
	}
	t.Run("assignment-before-loss", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben), accept(ann, ben, 1),
			loss(ben).with("seat_precommit_at", historyTime(25).Format(time.RFC3339Nano)))
		f.seenAt(3, 26)
		f.gap(t, 28, SeatOrderUnknown)
		f.gap(t, 45, SeatOrderUnknown)
	})
}

func TestHistoryMarkOverlap(t *testing.T) {
	f := historyFixture(t, seatClaim(ann))
	f.in.Marks[0].Until = historyTime(40)
	m := f.in.Marks[0]
	m.From, m.Until, m.Status = historyTime(20), historyTime(30), MarkUnproven
	f.in.Marks = append(f.in.Marks, m)
	before := f.seated(t, 19, ann, 0)
	if !before.From.Equal(historyTime(12).Add(time.Nanosecond)) || !before.Until.Equal(m.From) {
		t.Errorf("window before overlap = %+v", before.HistoryWindow)
	}
	f.gap(t, 20, SeatMarkUnproven)
	after := f.seated(t, 30, ann, 0)
	if !after.From.Equal(m.Until) || !after.Until.Equal(historyTime(40)) {
		t.Errorf("window after overlap = %+v", after.HistoryWindow)
	}
}

func TestHistoryUntimedOtherRepository(t *testing.T) {
	local, foreign := seatClaim(ann), seatClaim(ben).with("repo", "other/repo")
	local.untimed, foreign.untimed = true, true
	f := historyFixture(t, local, foreign, loss(ann), seatClaim(cy))
	f.gap(t, 25, SeatOrderUnknown)
	f.gap(t, 35, SeatVacant)
	f.seated(t, 45, cy, 3)

	// Isolate name applicability from the occupied-seat check.
	f = historyFixture(t, foreign, loss(ann), seatClaim(cy))
	f.seated(t, 35, cy, 2)
}

func TestHistoryNewOwnership(t *testing.T) {
	f := historyFixture(t, seatClaim(ann), offer(ann, ben), loss(ann), seatClaim(cy))
	f.in.Ownership.From = historyTime(25)
	f.gap(t, 35, SeatVacant)
	f.seated(t, 45, cy, 3)

	f = historyFixture(t, loss(ann), seatClaim(ben))
	f.in.Ownership.From = historyTime(5)
	f.seated(t, 25, ben, 1)

	f = historyFixture(t, seatClaim(ann), offer(ann, ben), accept(ann, ben, 1))
	f.in.Ownership.From = historyTime(25)
	f.gap(t, 35, SeatTransitionUnknown)

	f = historyFixture(t, seatClaim(ann), seatClaim(ben))
	f.in.Ownership.From = historyTime(15)
	f.seated(t, 25, ben, 1)
}

func TestHistoryConflictingHolder(t *testing.T) {
	for _, change := range []seatStep{seatClaim(ben), accept(cy, ben, -1), loss(ben)} {
		t.Run(change.kind, func(t *testing.T) {
			f := historyFixture(t, seatClaim(ann), change, loss(ben), seatClaim(ben), loss(ann), seatClaim(cy))
			f.seated(t, 15, ann, 0)
			for _, at := range []int{25, 35, 45} {
				f.gap(t, at, SeatTransitionUnknown)
			}
			f.gap(t, 55, SeatVacant)
			f.seated(t, 65, cy, 5)
		})
	}
}

func TestHistoryOrder(t *testing.T) {
	base := func(t *testing.T) seatFixture {
		return historyFixture(t, seatClaim(ann), offer(ann, ben), accept(ann, ben, 1), loss(ben), seatClaim(cy))
	}
	for _, tc := range []struct {
		name  string
		at    time.Time
		who   string
		index int
		gap   SeatGap
	}{
		{"strict-before", historyTime(30).Add(-time.Nanosecond), ann, 0, ""},
		{"exact-L", historyTime(30), "", 0, SeatOrderUnknown},
		{"ties", historyTime(31), "", 0, SeatOrderUnknown},
		{"exact-U", historyTime(32), "", 0, SeatOrderUnknown},
		{"strict-after", historyTime(32).Add(time.Nanosecond), ben, 2, ""},
		{"open-end-through-cut", historyTime(120), cy, 4, ""},
		{"known-boundary", historyTime(40), "", 0, SeatOrderUnknown},
		{"out-of-snapshot", historyTime(120).Add(time.Nanosecond), "", 0, SeatOrderUnknown},
		{"before-genesis", historyTime(-1), "", 0, SeatBindingUnknown},
		{"untimed", time.Time{}, "", 0, SeatOrderUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base(t)
			got := f.expect(t, testAct(tc.at), tc.who, tc.index, tc.gap)
			if tc.who != "" {
				until := map[string]time.Time{ann: historyTime(30), ben: historyTime(40)}
				if !got.Until.Equal(until[tc.who]) || !got.From.Equal(historyTime(12+tc.index*10).Add(time.Nanosecond)) {
					t.Fatalf("unclipped tenure %+v", got)
				}
			}
		})
	}
	for _, name := range []string{
		"missing-sample", "null-sample", "missing-observation", "collection-starting-too-late",
		"broken-coverage", "mismatched-starting-head", "wrong-start-account", "wrong-start-sequence",
		"nonempty-genesis-hash", "unauthenticated-start", "missing-start", "wrong-account",
		"wrong-sequence", "wrong-hash", "incomparable-clocks", "unknown-error",
		"missing-writer-error", "negative-error", "missing-resolution", "unknown-resolution",
		"resolution-exceeds-error", "inverted-range", "unknown-end", "late-observation",
		"invalid-zero-time", "malformed-sample", "future-start-head", "valid-start-head",
	} {
		t.Run(name, func(t *testing.T) {
			b := accept(ann, ben, 3)
			switch name {
			case "missing-sample":
				b.untimed = true
			case "null-sample":
				b.with("seat_precommit_at", nil)
			case "invalid-zero-time":
				b.with("seat_precommit_at", time.Time{}.Format(time.RFC3339Nano))
			case "malformed-sample":
				b.with("seat_precommit_at", 42)
			}
			f := historyFixture(t, seatClaim(cy), loss(cy), seatClaim(ann), offer(ann, ben), b, loss(ben), seatClaim(cy))
			seq := f.rows[4].Sequence
			o := f.in.Observations[seq]
			c := &o.Coverage
			switch name {
			case "collection-starting-too-late":
				c.Start.Snapshot = historyTime(50)
			case "broken-coverage":
				c.Continuous = false
			case "mismatched-starting-head":
				c.Start.Sequence = f.rows[0].Sequence
				c.Start.EntryHash = f.rows[1].EntryHash
			case "wrong-start-account":
				c.Start.AccountID = uuid.New()
			case "wrong-start-sequence":
				c.Start.Sequence = 1
			case "nonempty-genesis-hash":
				c.Start.EntryHash = f.rows[0].EntryHash
			case "unauthenticated-start":
				c.Authenticated = false
			case "missing-start":
				c.Start.Snapshot = time.Time{}
			case "wrong-account":
				o.Row.AccountID = uuid.New()
			case "wrong-sequence":
				o.Row.Sequence++
			case "wrong-hash":
				o.Row.EntryHash = f.rows[0].EntryHash
			case "incomparable-clocks":
				o.Observer.Comparable = false
			case "unknown-error":
				o.Observer.Known = false
			case "missing-writer-error":
				o.Writer.Known = false
			case "negative-error":
				o.Observer.Error = -1
			case "missing-resolution":
				o.Observer.Resolution = 0
			case "unknown-resolution":
				o.Writer.Resolution = 0
			case "resolution-exceeds-error":
				o.Writer.Resolution = time.Second
			case "inverted-range":
				o.SeenAt = historyTime(49)
			case "unknown-end":
				o.SeenAt = time.Time{}
			case "late-observation":
				o.SeenAt = historyTime(121)
			case "future-start-head":
				c.Start = HistoryHead{f.in.AccountID, historyTime(45), seq, o.Row.EntryHash}
			case "valid-start-head":
				c.Start = HistoryHead{f.in.AccountID, historyTime(45), f.rows[3].Sequence, f.rows[3].EntryHash}
			}
			f.in.Observations[seq] = o
			if name == "missing-observation" {
				delete(f.in.Observations, seq)
			}
			f.seated(t, 15, cy, 0)
			if name == "valid-start-head" {
				f.seated(t, 45, ann, 2)
				f.seated(t, 55, ben, 4)
			} else {
				f.gap(t, 45, SeatOrderUnknown)
				f.gap(t, 55, SeatOrderUnknown)
			}
			f.seated(t, 75, cy, 6)
		})
	}
	for _, name := range []string{
		"precision-overlap", "precision-after", "missing-precision", "missing-clock-error",
		"act-resolution", "act-clock", "writer-error", "observer-error",
		"act-error", "no-inputs", "no-observations", "foreign-name-host", "missing-history", "wrong-partition",
		"invalid-repo-id", "ownership-end", "ownership-span", "overlap-offer-acceptance",
		"overlap-claim-offer", "partial-mark",
	} {
		t.Run(name, func(t *testing.T) {
			f := base(t)
			a := testAct(historyTime(29))
			seq := f.rows[2].Sequence
			o := f.in.Observations[seq]
			want := SeatOrderUnknown
			switch name {
			case "precision-overlap":
				a.Precision = 2 * time.Second
			case "precision-after":
				a.At = historyTime(33)
				a.Precision = 2 * time.Second
			case "missing-precision":
				a.Precision = 0
			case "missing-clock-error":
				a.Clock.Known = false
			case "act-resolution":
				a.Clock.Resolution = 0
			case "act-clock":
				a.Clock.Comparable = false
			case "writer-error":
				o.Writer.Error = time.Second
			case "observer-error":
				o.Observer.Error = time.Second
				a.At = historyTime(33)
			case "act-error":
				a.Clock.Error = time.Second
			case "no-observations":
				f.in.Observations = nil
			case "foreign-name-host":
				f.in.Names[0].Repository.Host = "other.example"
				want = SeatBindingUnknown
			case "no-inputs":
				f.in = HistoryEvidence{}
				want = SeatBindingUnknown
			case "missing-history":
				f.h = nil
			case "wrong-partition":
				f.in.AccountID = uuid.New()
				want = SeatBindingUnknown
			case "invalid-repo-id":
				f.in.Repository.RepoID = "0"
				want = SeatBindingUnknown
			case "ownership-end":
				f.in.Ownership.Until = a.At
				want = SeatBindingUnknown
			case "ownership-span":
				f.in.Ownership.From = historyTime(11)
				want = SeatBindingUnknown
			case "overlap-offer-acceptance":
				o.Writer.Error = 8 * time.Second
				a.At = historyTime(35)
			case "overlap-claim-offer":
				o2 := f.in.Observations[4]
				o2.Writer.Error = 8 * time.Second
				f.in.Observations[4] = o2
				a.At = historyTime(35)
			case "partial-mark":
				a.At = historyTime(25)
				a.Precision = 2 * time.Second
				f.in.Marks[0].Until = historyTime(26)
				want = SeatMarkUnproven
			}
			if f.in.Observations != nil {
				f.in.Observations[seq] = o
			}
			f.expect(t, a, "", -1, want)
		})
	}
	for i, name := range []string{"claim", "offer", "withdrawal", "second-offer", "acceptance", "relinquishment"} {
		t.Run("coverage-"+name, func(t *testing.T) {
			f := historyFixture(t, seatClaim(ann), offer(ann, ben), withdraw(ann, ben, 1), offer(ann, ben), accept(ann, ben, 3), loss(ben), seatClaim(cy))
			seq := f.rows[i].Sequence
			o := f.in.Observations[seq]
			o.Coverage.Continuous = false
			f.in.Observations[seq] = o
			switch i {
			case 0:
				f.gap(t, 15, SeatOrderUnknown)
			case 1, 2, 3:
				f.seated(t, 45, ann, 0)
				f.gap(t, 55, SeatOrderUnknown)
			case 4:
				f.gap(t, 45, SeatOrderUnknown)
				f.gap(t, 55, SeatOrderUnknown)
			case 5:
				f.seated(t, 45, ann, 0)
				f.gap(t, 55, SeatOrderUnknown)
				f.gap(t, 65, SeatOrderUnknown)
			}
		})
	}
	t.Run("overlapping-vacancy-and-reclaim", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), loss(ann), seatClaim(cy))
		o := f.in.Observations[4]
		o.SeenAt = historyTime(30)
		f.in.Observations[4] = o
		f.seated(t, 15, ann, 0)
		f.gap(t, 35, SeatOrderUnknown)
	})
	t.Run("mark-start", func(t *testing.T) {
		f := base(t)
		f.in.Marks[0].From = historyTime(15)
		got := f.seated(t, 15, ann, 0)
		if !got.From.Equal(historyTime(15)) {
			t.Fatalf("window starts at %s", got.From)
		}
	})
	t.Run("missing-offer-timing", func(t *testing.T) {
		f := historyFixture(t, seatClaim(ann), offer(ann, ben).with("seat_precommit_at", ""), accept(ann, ben, 1))
		f.seated(t, 25, ann, 0)
		f.gap(t, 35, SeatOrderUnknown)
	})
	for _, name := range []string{
		"pending-across-rename", "withdraw-before-rename", "withdraw-after-rename", "gap-at-rename",
		"offer-spans-rename", "withdraw-spans-rename", "expired-name", "ambiguous-name",
		"unknown-applicability", "other-repository", "new-epoch",
	} {
		t.Run(name, func(t *testing.T) {
			const next = "Org/Next"
			change := 25
			if name == "withdraw-before-rename" {
				change = 35
			}
			if name == "offer-spans-rename" {
				change = 21
			}
			if name == "withdraw-spans-rename" {
				change = 31
			}
			steps := []seatStep{seatClaim(ann).with("repo", "ORG/DEMO"), offer(ann, ben)}
			if strings.HasPrefix(name, "withdraw-") {
				w := withdraw(ann, ben, 1)
				if change < 30 {
					w.with("repo", next)
				}
				steps = append(steps, w, offer(ann, ben).with("repo", next))
			}
			steps = append(steps, accept(ann, ben, len(steps)-1).with("repo", next))
			f := historyFixture(t, steps...)
			repo := f.in.Repository
			f.in.Names[0].Until = historyTime(change)
			f.in.Names = append(f.in.Names, HistoryName{HistoryWindow{From: historyTime(change)}, repo, next})
			at := 10*len(steps) + 5
			switch name {
			case "gap-at-rename":
				f.in.Names[1].From = historyTime(26)
				f.gap(t, at, SeatBindingUnknown)
			case "offer-spans-rename", "withdraw-spans-rename":
				f.gap(t, at, SeatOrderUnknown)
			case "expired-name":
				f.in.Names[0].From = historyTime(15)
				f.gap(t, 15, SeatBindingUnknown)
			case "ambiguous-name":
				f.in.Names = append(f.in.Names, f.in.Names[0])
				f.gap(t, 15, SeatBindingUnknown)
			case "unknown-applicability", "other-repository":
				f = historyFixture(t, seatClaim(ann), loss(ann).with("repo", "other/repo").without("subject"))
				f.seated(t, 15, ann, 0)
				if name == "other-repository" {
					repo.RepoID = "198"
					f.in.Names = append(f.in.Names, HistoryName{f.in.Ownership, repo, "other/repo"})
					f.seated(t, 25, ann, 0)
				} else {
					f.gap(t, 25, SeatBindingUnknown)
				}
			case "new-epoch":
				f.in.Ownership.From = historyTime(24)
				f.gap(t, 26, SeatVacant)
			default:
				f.seated(t, 23, ann, 0)
				f.seated(t, at-10, ann, 0)
				f.seated(t, at, ben, len(steps)-1)
			}
		})
	}
}

// Cross a real clock tick between two synchronized actions. Never move a
// sample synthetically or assume a sleep was long enough.
func nextHistoryTick() time.Time {
	now := time.Now().UTC()
	for {
		runtime.Gosched()
		if at := time.Now().UTC(); at.After(now) {
			return at
		}
	}
}

func checkStoredJSON(t *testing.T, got, want []byte) {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal(want, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("stored payload %s, want %s", got, want)
	}
}

func TestCaptainHistory_Postgres(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	store := NewStore(pool)
	repo := audit.NewPostgresRepository(pool)
	account, other := makeAccount(t, pool), makeAccount(t, pool)
	in := historyInputs(account, nextHistoryTick())
	observer, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Rollback(ctx)
	freeze := func() frozenPin {
		t.Helper()
		var head HistoryHead
		err := observer.QueryRow(ctx, `SELECT account_id, sequence, entry_hash FROM audit_entries
			WHERE account_id=$1 AND run_id IS NULL ORDER BY sequence DESC LIMIT 1`, account).
			Scan(&head.AccountID, &head.Sequence, &head.EntryHash)
		if err != nil {
			t.Fatal(err)
		}
		head.Snapshot = nextHistoryTick()
		return frozenPin{head, true}
	}
	load := func(pin frozenPin) *History {
		t.Helper()
		h, err := LoadHistory(ctx, repo, &account, pin.head.Snapshot, pin)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	appendGlobal := func(id uuid.UUID, kind, actor string, raw []byte) *audit.Entry {
		t.Helper()
		e, err := repo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
			AccountID: &id, Category: kind, ActorKind: new(audit.ActorUser), ActorSubject: &actor,
			Timestamp: time.Now().UTC(), Payload: raw,
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	legacy := func(i int, link string) *audit.Entry {
		t.Helper()
		tc := evidenceEvents()[i]
		if link != "" {
			tc.event.OfferEntryHash = link
			tc.legacy = strings.Replace(tc.legacy, `"h2"`, `"`+link+`"`, 1)
		}
		raw, err := tc.event.Payload()
		if err != nil || string(raw) != tc.legacy {
			t.Fatalf("legacy %s bytes %s err %v", tc.name, raw, err)
		}
		e := appendGlobal(account, tc.event.Kind, tc.event.Subject, raw)
		r, err := repo.Get(ctx, e.ID)
		if err != nil || r.EntryHash != e.EntryHash {
			t.Fatalf("legacy %s read %v, %v", tc.name, r, err)
		}
		checkStoredJSON(t, r.Payload, raw)
		return r
	}
	first := legacy(0, "")
	foreign := appendGlobal(other, CategoryClaimed, ann, first.Payload)
	runID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, account_id)
		VALUES ($1, $2, 'feature_change','sha','cli','pending',$3)`, runID, seatRepo, account); err != nil {
		t.Fatal(err)
	}
	runRow, err := repo.AppendChained(ctx, audit.ChainAppendParams{RunID: runID, Timestamp: time.Now(), Category: "run_dispatched", Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	unrelated := appendGlobal(account, "delegation_confirmed", ann, []byte(`{"repo":"org/demo","subject":"github:a"}`))
	if first.Sequence >= foreign.Sequence || foreign.Sequence >= runRow.Sequence || runRow.Sequence >= unrelated.Sequence {
		t.Fatal("missing interleaved sequence gaps")
	}
	var pending *audit.Entry
	for range 51 {
		pending = legacy(1, "")
	}
	legacy(2, pending.EntryHash)
	pending = legacy(1, "")
	legacy(3, pending.EntryHash)
	legacy(4, "")
	legacy(0, "")
	before, err := store.Read(ctx, &account, seatRepo)
	if err != nil || len(before.Entries) <= 50 || before.State.Current == nil || before.State.Current.Subject != ann || before.State.PendingOffer != nil || before.State.SkippedEntries != 0 {
		t.Fatalf("legacy structural fold %+v, %v", before, err)
	}
	oldPin := freeze()
	old := load(oldPin)
	oldFixture := seatFixture{h: old, in: in}
	oldFixture.expect(t, testAct(oldPin.head.Snapshot), "", -1, SeatOrderUnknown)

	// The independent reader was acquired before the writes. Its observed
	// partition head starts continuous coverage for all new events.
	coverage := HistoryCoverage{oldPin.head, true, true}
	type observed struct {
		index                 int
		before, inside, after time.Time
	}
	var writes []*audit.Entry
	observe := func(w *audit.Entry, before time.Time) observed {
		t.Helper()
		inside := nextHistoryTick()
		var row HistoryRow
		var payload []byte
		err := observer.QueryRow(ctx, `SELECT account_id, sequence, entry_hash, payload FROM audit_entries
			WHERE id=$1 AND run_id IS NULL`, w.ID).Scan(&row.AccountID, &row.Sequence, &row.EntryHash, &payload)
		seen := time.Now().UTC()
		if err != nil || row != rowKey(w) {
			t.Fatalf("observer saw %+v, %v, want %+v", row, err, rowKey(w))
		}
		checkStoredJSON(t, payload, w.Payload)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			t.Fatal(err)
		}
		lower := decodeSeatEvidence(fields, "").PrecommitAt
		if !before.Before(lower) || !lower.Before(inside) || !inside.Before(seen) {
			t.Fatalf("%s: expected %s < %s < %s < %s", w.Category, before, lower, inside, seen)
		}
		in.Observations[row.Sequence] = HistoryObservation{row, seen, testClock(), testClock(), coverage}
		if w.Category == CategoryClaimed || w.Category == CategoryAssigned {
			in.Marks = append(in.Marks, HistoryMark{HistoryWindow: in.Ownership, Repository: in.Repository, Assignment: row, Status: MarkInapplicable})
		}
		writes = append(writes, w)
		return observed{len(old.entries) + len(writes) - 1, before, inside, nextHistoryTick()}
	}
	apply := func(verb func(State, Params) (Event, error), actor string) observed {
		t.Helper()
		p := applyParams(&account, seatRepo, actor)
		p.Timestamp = historyTime(0)
		p.VerifiedForgeUser = seatUser(actor)
		at := nextHistoryTick()
		w := mustApply(t, store, p, func(state State) (Event, error) {
			return verb(state, Params{Repo: seatRepo, Actor: actor, Successor: ben, Predicate: PredicateNonTrivialSatisfied, PredicateBasis: "min_permission:write"})
		})
		return observe(w.Entry, at)
	}
	apply(Relinquish, ann)
	a := apply(Claim, ann)
	firstOffer := apply(Offer, ann)
	withdrawn := apply(Withdraw, ann)
	lastOffer := apply(Offer, ann)
	b := apply(Accept, ben)
	end := apply(Relinquish, ben)
	c := apply(Claim, cy)
	malformed := func(name string) observed {
		t.Helper()
		at := nextHistoryTick()
		stamp := nextHistoryTick().Format(time.RFC3339Nano)
		raw := fmt.Appendf(nil, `{"repo":%q,"subject":false,"seat_precommit_at":%q}`, name, stamp)
		return observe(appendGlobal(account, CategoryRelinquished, cy, raw), at)
	}
	otherRepo := in.Repository
	otherRepo.RepoID = "88"
	in.Names = append(in.Names, HistoryName{in.Ownership, otherRepo, "org/other"})
	excluded := malformed("org/other")
	unknown := malformed("")
	pin := freeze()
	rows, err := repo.ListGlobalByAccount(ctx, &account)
	if err != nil || len(rows) != len(old.entries)+len(writes) {
		t.Fatalf("partition rows %d, %v", len(rows), err)
	}
	appendGlobal(account, CategoryClaimed, ann, first.Payload)
	h := load(pin)
	f := seatFixture{h, in, rows}

	t.Run("mixed-chain", func(t *testing.T) {
		checkPrefix(t, h, pin.head, rows)
		checkPrefix(t, load(oldPin), oldPin.head, rows[:len(old.entries)])
		var prev *string
		for i, e := range rows {
			hash, err := audit.ComputeEntryHash(audit.HashInputs{RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp,
				ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Category: e.Category, PrevHash: prev, Payload: e.Payload})
			if err != nil || hash != e.EntryHash || !reflect.DeepEqual(e.PrevHash, prev) || *e.AccountID != account || e.RunID != nil {
				t.Fatalf("replay row %d hash %s err %v", i, hash, err)
			}
			prev = &e.EntryHash
			var original *audit.Entry
			if i < len(old.entries) {
				original = &old.entries[i]
			} else {
				original = writes[i-len(old.entries)]
			}
			if original.EntryHash != hash || original.Sequence != e.Sequence {
				t.Fatalf("entry %d changed", i)
			}
			checkStoredJSON(t, e.Payload, original.Payload)
		}
	})
	t.Run("legacy-after-login", func(t *testing.T) {
		f.expect(t, testAct(oldPin.head.Snapshot), "", -1, SeatOrderUnknown)
		oldFixture.expect(t, testAct(oldPin.head.Snapshot), "", -1, SeatOrderUnknown)
		if !reflect.DeepEqual(old.entries, h.entries[:len(old.entries)]) {
			t.Fatal("legacy rows changed after later verified writes")
		}
	})
	for _, tc := range []struct {
		name  string
		at    time.Time
		who   string
		index int
		gap   SeatGap
	}{
		{"before-claim", a.before, "", 0, SeatVacant},
		{"inside-claim", a.inside, "", 0, SeatOrderUnknown},
		{"after-claim", a.after, ann, a.index, ""},
		{"inside-offer", firstOffer.inside, ann, a.index, ""},
		{"inside-withdrawal", withdrawn.inside, ann, a.index, ""},
		{"after-withdrawal", withdrawn.after, ann, a.index, ""},
		{"after-offer", lastOffer.after, ann, a.index, ""},
		{"before-acceptance", b.before, ann, a.index, ""},
		{"inside", b.inside, "", 0, SeatOrderUnknown},
		{"after-acceptance", b.after, ben, b.index, ""},
		{"before-loss", end.before, ben, b.index, ""},
		{"inside-loss", end.inside, "", 0, SeatOrderUnknown},
		{"after-loss", end.after, "", 0, SeatVacant},
		{"reclaim", c.after, cy, c.index, ""},
		{"other-repository", excluded.after, cy, c.index, ""},
		{"unknown-applicability", unknown.after, "", 0, SeatBindingUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.expect(t, testAct(tc.at), tc.who, tc.index, tc.gap)
			offline, err := VerifyHistory(&account, pin.head.Snapshot, pin, rows)
			if err != nil {
				t.Fatal(err)
			}
			(seatFixture{offline, in, rows}).expect(t, testAct(tc.at), tc.who, tc.index, tc.gap)
		})
	}
	for _, name := range []string{"alter-time", "alter-offerer"} {
		t.Run(name, func(t *testing.T) {
			bad := append([]*audit.Entry(nil), rows...)
			index := lastOffer.index
			e := *bad[index]
			var fields map[string]any
			if err := json.Unmarshal(e.Payload, &fields); err != nil {
				t.Fatal(err)
			}
			if name == "alter-time" {
				fields["seat_precommit_at"] = b.before.Format(time.RFC3339Nano)
			} else {
				fields["verified_forge_identity"].(map[string]any)["user_id"] = "171"
			}
			e.Payload, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			bad[index] = &e
			if got, err := VerifyHistory(&account, pin.head.Snapshot, pin, bad); got != nil || err != ErrHistoryChain {
				t.Fatalf("altered payload certified, err=%v", err)
			}
			f.expect(t, testAct(b.after), ben, b.index, "")
		})
	}
}
