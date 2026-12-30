package allstop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const testRepo = "acme/widgets"

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func uid(s string) *uuid.UUID {
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(s))
	return &id
}

// entry builds a chain entry from an event, BY CONSTRUCTION (no verb runs).
func entry(t *testing.T, seq int64, partition *uuid.UUID, ev Event) ChainEntry {
	t.Helper()
	body, err := ev.Payload()
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	return ChainEntry{Sequence: seq, EntryHash: fmt.Sprintf("h%d", seq), Category: ev.Kind,
		Timestamp: t0.Add(time.Duration(seq) * time.Second), AccountID: partition, Payload: body}
}

func engageEv(id string, partition *uuid.UUID, owner, reason string) Event {
	return Event{Kind: CategoryEngaged, Repo: testRepo, StopID: id, Partition: partition,
		Reason: reason, OwnerSubject: owner, OwnerKind: "user"}
}

func releaseEv(id string, partition *uuid.UUID) Event {
	return Event{Kind: CategoryReleased, Repo: testRepo, StopID: id, Partition: partition,
		ReleaserSubject: "github:rel", ReleaseBasis: BasisOwner, Acknowledgment: "ack"}
}

func stateWith(t *testing.T, stops ...Event) State {
	t.Helper()
	var es []ChainEntry
	for i, ev := range stops {
		es = append(es, entry(t, int64(i+1), ev.Partition, ev))
	}
	return Derive(testRepo, es)
}

func releaseIn(id, actor string, partition *uuid.UUID, auth ReleaseAuthority) ReleaseInput {
	return ReleaseInput{Repo: testRepo, StopID: id, Actor: actor, ActorKind: "user",
		Partition: partition, Authority: auth, Acknowledgment: "I read the reason"}
}

// ---- Derive and Binds ----

func TestDerive_TwoEngagedReleaseOneStaysFrozen(t *testing.T) {
	a := uid("A")
	st := Derive(testRepo, []ChainEntry{
		entry(t, 1, a, engageEv("s1", a, "github:o", "r1")),
		entry(t, 2, a, engageEv("s2", a, "github:o", "r2")),
		entry(t, 3, a, releaseEv("s1", a)),
	})
	if !st.Frozen() || len(st.Engaged) != 1 || st.Engaged[0].StopID != "s2" {
		t.Fatalf("Engaged = %+v, want only s2 still engaged", st.Engaged)
	}
	if len(st.Released) != 1 || st.Released[0].Stop.StopID != "s1" || st.Released[0].Stop.Reason != "r1" {
		t.Fatalf("Released = %+v, want s1 with its reason", st.Released)
	}
}

func TestDerive_ReleaseInOtherPartitionIgnored(t *testing.T) {
	a, b := uid("A"), uid("B")
	st := Derive(testRepo, []ChainEntry{
		entry(t, 1, a, engageEv("s1", a, "github:o", "r")),
		entry(t, 2, b, releaseEv("s1", b)),
	})
	if len(st.Engaged) != 1 || st.Engaged[0].StopID != "s1" {
		t.Fatalf("Engaged = %+v, want s1 still engaged (release in another partition)", st.Engaged)
	}
	if st.SkippedEntries != 1 {
		t.Fatalf("SkippedEntries = %d, want 1", st.SkippedEntries)
	}
}

func TestDerive_IgnoresOtherRepoAndUndecodable(t *testing.T) {
	a := uid("A")
	other := engageEv("s9", a, "github:o", "r")
	other.Repo = "acme/other"
	es := []ChainEntry{entry(t, 1, a, other), {Sequence: 2, Category: CategoryEngaged, Payload: json.RawMessage(`{`)}}
	if st := Derive(testRepo, es); st.Frozen() || st.SkippedEntries != 2 {
		t.Fatalf("state = %+v, want nothing engaged and 2 skipped", st)
	}
}

func TestBinds_TruthTable(t *testing.T) {
	a, b := uid("A"), uid("B")
	cases := []struct {
		name        string
		stop, run   *uuid.UUID
		wantBinding bool
	}{
		{"A binds A", a, a, true},
		{"NULL binds A", nil, a, true},
		{"A binds untenanted", a, nil, true},
		{"NULL binds untenanted", nil, nil, true},
		{"A does not bind B", a, b, false},
	}
	for _, c := range cases {
		if got := Binds(c.stop, c.run); got != c.wantBinding {
			t.Errorf("%s: Binds = %v, want %v", c.name, got, c.wantBinding)
		}
	}
}

func TestNotices_NewestFirstForSubjectInPartition(t *testing.T) {
	a := uid("A")
	mk := func(id, to string, p *uuid.UUID, seq int64) ReleasedStop {
		return ReleasedStop{Stop: Stop{StopID: id, Partition: p}, NoticeTo: to, Sequence: seq}
	}
	rel := []ReleasedStop{mk("1", "github:me", a, 1), mk("2", "github:other", a, 2), mk("3", "github:me", nil, 3), mk("4", "github:me", a, 4)}
	got := Notices(rel, a, "github:me", 0)
	if len(got) != 2 || got[0].Stop.StopID != "4" || got[1].Stop.StopID != "1" {
		t.Fatalf("Notices = %+v, want [4 1]", got)
	}
	if got := Notices(rel, a, "github:me", 1); len(got) != 1 {
		t.Fatalf("bounded Notices len = %d, want 1", len(got))
	}
}

// ---- Engage ----

func TestEngage_RefusesAgentActor(t *testing.T) {
	_, err := Engage(State{}, EngageInput{Repo: testRepo, Actor: "mcp:run:x", Agent: true, Reason: "r", Now: t0})
	if !errors.Is(err, ErrActorIsAgent) {
		t.Fatalf("err = %v, want ErrActorIsAgent", err)
	}
}

func TestEngage_AnyHumanMayEngage(t *testing.T) {
	// ADR-151 D5 as ratified (operator condition V2): no relation check.
	b := uid("B")
	ev, err := Engage(State{}, EngageInput{Repo: testRepo, Actor: "github:stranger", ActorKind: "user", Partition: b, Reason: "  restart  ", Now: t0})
	if err != nil {
		t.Fatalf("Engage: %v", err)
	}
	if ev.Kind != CategoryEngaged || ev.Reason != "restart" || !SamePartition(ev.Partition, b) || ev.OwnerSubject != "github:stranger" {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := uuid.Parse(ev.StopID); err != nil {
		t.Fatalf("stop_id %q is not a uuid: %v", ev.StopID, err)
	}
}

func TestEngage_ReasonBoundsAndExpiryInPast(t *testing.T) {
	past := t0.Add(-time.Minute)
	future := t0.Add(time.Hour)
	cases := []struct {
		name string
		in   EngageInput
		want error
	}{
		{"empty reason", EngageInput{Reason: "   "}, ErrReasonRequired},
		{"1001-byte reason", EngageInput{Reason: strings.Repeat("x", MaxTextBytes+1)}, ErrReasonTooLong},
		{"expiry one minute past", EngageInput{Reason: "r", ExpiresAt: &past}, ErrExpiryNotFuture},
		{"expiry now", EngageInput{Reason: "r", ExpiresAt: &t0}, ErrExpiryNotFuture},
		{"no actor", EngageInput{Reason: "r", Actor: " "}, ErrActorRequired},
	}
	for _, c := range cases {
		in := c.in
		in.Repo, in.Now = testRepo, t0
		if in.Actor == "" {
			in.Actor = "github:h"
		}
		ev, err := Engage(State{}, in)
		if !errors.Is(err, c.want) || ev.Kind != "" {
			t.Errorf("%s: (%+v, %v), want zero event and %v", c.name, ev, err, c.want)
		}
	}
	ev, err := Engage(State{}, EngageInput{Repo: testRepo, Actor: "github:h", Reason: strings.Repeat("x", MaxTextBytes), ExpiresAt: &future, Now: t0})
	if err != nil || ev.ExpiresAt == nil || !ev.ExpiresAt.Equal(future) {
		t.Fatalf("1000-byte reason with future expiry: (%+v, %v), want admitted", ev, err)
	}
}

func TestEngage_DuplicateStopIDRefused(t *testing.T) {
	st := stateWith(t, engageEv("s1", nil, "github:o", "r"))
	if _, err := Engage(st, EngageInput{Repo: testRepo, Actor: "github:h", Reason: "r", Now: t0, StopID: "s1"}); !errors.Is(err, ErrStopIDExists) {
		t.Fatalf("err = %v, want ErrStopIDExists", err)
	}
}

// ---- Release ----

func TestRelease_OwnerAllowed(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", a, "github:o", "r"))
	ev, err := Release(st, releaseIn("s1", "github:o", a, AuthorityNone))
	if err != nil || ev.ReleaseBasis != BasisOwner || ev.CrossPartition || !ev.IdentityVerified {
		t.Fatalf("(%+v, %v), want owner release", ev, err)
	}
}

func TestRelease_NonOwnerWithoutCaptainTierRefused(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", a, "github:o", "r"))
	ev, err := Release(st, releaseIn("s1", "github:someone", a, AuthorityNone))
	if !errors.Is(err, ErrReleaseForbidden) || ev.Kind != "" {
		t.Fatalf("(%+v, %v), want ErrReleaseForbidden and no event", ev, err)
	}
}

func TestRelease_OwnerSubjectInOtherPartitionIsNotOwner(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", nil, "github:o", "r"))
	// The NULL stop binds A, and the subject matches, but the partition does not.
	if _, err := Release(st, releaseIn("s1", "github:o", a, AuthorityNone)); !errors.Is(err, ErrReleaseForbidden) {
		t.Fatalf("err = %v, want ErrReleaseForbidden (same subject, other partition)", err)
	}
}

func TestRelease_UnverifiedClaimViaForeignNullRowRefused(t *testing.T) {
	// Operator condition V3: an unverified trivial claim resolved only
	// through another partition's NULL-row visibility does not count.
	a := uid("A")
	st := stateWith(t, engageEv("s1", nil, "github:o", "r"))
	for _, auth := range []ReleaseAuthority{AuthorityPredicateUnverified, AuthoritySittingCaptain} {
		in := releaseIn("s1", "github:b", a, auth)
		in.UnverifiedViaForeignNullRow = true
		if ev, err := Release(st, in); !errors.Is(err, ErrReleaseForbidden) || ev.Kind != "" {
			t.Errorf("authority %d: (%+v, %v), want ErrReleaseForbidden", auth, ev, err)
		}
	}
	// The owner arm is not a captain claim and is unaffected.
	own := releaseIn("s1", "github:o", nil, AuthorityNone)
	own.UnverifiedViaForeignNullRow = true
	if _, err := Release(st, own); err != nil {
		t.Fatalf("owner release with the flag set: %v", err)
	}
}

func TestRelease_SittingCaptainAllowed(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", a, "github:o", "r"))
	ev, err := Release(st, releaseIn("s1", "github:cap", a, AuthoritySittingCaptain))
	if err != nil || ev.ReleaseBasis != BasisCaptain || !ev.IdentityVerified || ev.CrossPartition {
		t.Fatalf("(%+v, %v), want captain release", ev, err)
	}
}

func TestRelease_TrivialPredicateRecordedUnverified(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", a, "github:o", "r"))
	ev, err := Release(st, releaseIn("s1", "github:x", a, AuthorityPredicateUnverified))
	if err != nil || ev.ReleaseBasis != BasisStrictestGatePredicate || ev.IdentityVerified {
		t.Fatalf("(%+v, %v), want strictest_gate_predicate recorded unverified", ev, err)
	}
	ev, err = Release(st, releaseIn("s1", "github:x", a, AuthorityPredicateVerified))
	if err != nil || ev.ReleaseBasis != BasisStrictestGatePredicate || !ev.IdentityVerified {
		t.Fatalf("(%+v, %v), want strictest_gate_predicate recorded verified", ev, err)
	}
	if _, err := Release(st, releaseIn("s1", "github:x", a, ReleaseAuthority(99))); !errors.Is(err, ErrAuthorityInvalid) {
		t.Fatalf("err = %v, want ErrAuthorityInvalid", err)
	}
}

func TestRelease_StopNotBindingReleaserNotFound(t *testing.T) {
	a, b := uid("A"), uid("B")
	st := stateWith(t, engageEv("s1", a, "github:o", "r"))
	if ev, err := Release(st, releaseIn("s1", "github:cap", b, AuthoritySittingCaptain)); !errors.Is(err, ErrStopNotFound) || ev.Kind != "" {
		t.Fatalf("(%+v, %v), want ErrStopNotFound for a stop that does not bind B", ev, err)
	}
}

func TestRelease_BoundSideCaptainBothDirections(t *testing.T) {
	a := uid("A")
	// A stop in A, released by an untenanted captain.
	st := stateWith(t, engageEv("s1", a, "github:o", "r"))
	ev, err := Release(st, releaseIn("s1", "github:cap", nil, AuthoritySittingCaptain))
	if err != nil || !ev.CrossPartition || !SamePartition(ev.Partition, a) || ev.ReleaserPartition != nil {
		t.Fatalf("untenanted captain on A's stop: (%+v, %v), want cross-partition release written into A", ev, err)
	}
	// A stop in NULL, released by A's captain.
	st = stateWith(t, engageEv("s2", nil, "github:o", "r"))
	ev, err = Release(st, releaseIn("s2", "github:cap", a, AuthoritySittingCaptain))
	if err != nil || !ev.CrossPartition || ev.Partition != nil || !SamePartition(ev.ReleaserPartition, a) {
		t.Fatalf("A captain on the NULL stop: (%+v, %v), want cross-partition release written into NULL", ev, err)
	}
}

func TestRelease_UnknownAndAlreadyReleasedRefused(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", a, "github:o", "r"), releaseEv("s1", a))
	if _, err := Release(st, releaseIn("s1", "github:o", a, AuthorityNone)); !errors.Is(err, ErrStopAlreadyReleased) {
		t.Fatalf("err = %v, want ErrStopAlreadyReleased", err)
	}
	if _, err := Release(st, releaseIn("nope", "github:o", a, AuthorityNone)); !errors.Is(err, ErrStopNotFound) {
		t.Fatalf("err = %v, want ErrStopNotFound", err)
	}
	if _, err := Release(st, releaseIn("", "github:o", a, AuthorityNone)); !errors.Is(err, ErrStopIDRequired) {
		t.Fatalf("err = %v, want ErrStopIDRequired", err)
	}
}

func TestRelease_AcknowledgmentRequired(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", a, "github:o", "r"))
	in := releaseIn("s1", "github:o", a, AuthorityNone)
	in.Acknowledgment = "  "
	if _, err := Release(st, in); !errors.Is(err, ErrAcknowledgmentRequired) {
		t.Fatalf("err = %v, want ErrAcknowledgmentRequired", err)
	}
	in.Acknowledgment = strings.Repeat("y", MaxTextBytes+1)
	if _, err := Release(st, in); !errors.Is(err, ErrAcknowledgmentTooLong) {
		t.Fatalf("err = %v, want ErrAcknowledgmentTooLong", err)
	}
	agent := releaseIn("s1", "github:o", a, AuthorityNone)
	agent.Agent = true
	if _, err := Release(st, agent); !errors.Is(err, ErrActorIsAgent) {
		t.Fatalf("err = %v, want ErrActorIsAgent", err)
	}
}

func TestRelease_CopiesStopReasonAndNoticeTo(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("s1", a, "github:o", "the reason"))
	ev, err := Release(st, releaseIn("s1", "github:cap", a, AuthoritySittingCaptain))
	if err != nil {
		t.Fatal(err)
	}
	if ev.StopReason != "the reason" || ev.NoticeTo != "github:o" || ev.NoticeToKind != "user" || ev.Acknowledgment != "I read the reason" {
		t.Fatalf("event = %+v", ev)
	}
	body, err := ev.Payload()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"repo", "stop_id", "releaser_subject", "release_basis", "identity_verified", "releaser_partition", "cross_partition", "stop_reason", "acknowledgment", "notice_to", "notice_to_kind"} {
		if _, ok := m[k]; !ok {
			t.Errorf("release payload lacks %q: %s", k, body)
		}
	}
}

func TestEventPayload_RefusesMalformed(t *testing.T) {
	for _, ev := range []Event{
		{Kind: "captain_claimed", Repo: testRepo, StopID: "s"},
		{Kind: CategoryEngaged, Repo: testRepo},
		{Kind: CategoryEngaged, Repo: testRepo, StopID: "s", Reason: "r"},
		{Kind: CategoryReleased, Repo: testRepo, StopID: "s", ReleaserSubject: "x"},
	} {
		if _, err := ev.Payload(); !errors.Is(err, ErrEventInvalid) {
			t.Errorf("Payload(%+v) err = %v, want ErrEventInvalid", ev, err)
		}
	}
}

// ---- Store (pgtest) ----

func makeAccount(t *testing.T, pool *pgxpool.Pool) *uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "acct-"+id.String()[:8]); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	return &id
}

func engageApply(t *testing.T, st *Store, partition *uuid.UUID, owner, reason string) *Applied {
	t.Helper()
	a, err := st.Apply(context.Background(), ApplyParams{Partition: partition, Repo: testRepo, Actor: owner, ActorKind: audit.ActorUser, Timestamp: time.Now().UTC()},
		func(s State) (Event, error) {
			return Engage(s, EngageInput{Repo: testRepo, Actor: owner, ActorKind: "user", Partition: partition, Reason: reason, Now: time.Now()})
		})
	if err != nil {
		t.Fatalf("engage in %v: %v", partition, err)
	}
	return a
}

func releaseApply(st *Store, stop Stop, in ReleaseInput) (*Applied, error) {
	return st.Apply(context.Background(), ApplyParams{Partition: stop.Partition, Repo: testRepo, Actor: in.Actor, ActorKind: audit.ActorUser, Timestamp: time.Now().UTC()},
		func(s State) (Event, error) { return Release(s, in) })
}

func stopIDs(stops []Stop) []string {
	var out []string
	for _, s := range stops {
		out = append(out, s.StopID)
	}
	return out
}

func TestStore_ApplyAppendsGlobalChainedEntry(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a := makeAccount(t, pool)
	applied := engageApply(t, st, a, "github:o", "restart the host")

	rows, err := audit.NewPostgresRepository(pool).ListGlobalByAccount(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range rows {
		if r.Category == CategoryEngaged && r.Sequence == applied.Entry.Sequence {
			var p engagePayload
			if err := json.Unmarshal(r.Payload, &p); err != nil || p.StopID != applied.Event.StopID || p.Reason != "restart the host" {
				t.Fatalf("payload %s: %v", r.Payload, err)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no %s row on A's global chain: %+v", CategoryEngaged, rows)
	}
	snap, err := st.Read(context.Background(), a, testRepo)
	if err != nil || len(snap.Engaged) != 1 || snap.Engaged[0].StopID != applied.Event.StopID {
		t.Fatalf("Read(A) = (%+v, %v)", snap, err)
	}
}

func TestStore_CrossPartitionReleaseWrittenToStopPartition(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a := makeAccount(t, pool)
	stop := engageApply(t, st, a, "github:o", "r").State.Engaged[0]

	if _, err := releaseApply(st, stop, releaseIn(stop.StopID, "github:cap", nil, AuthoritySittingCaptain)); err != nil {
		t.Fatalf("untenanted captain release: %v", err)
	}
	var acct *uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT account_id FROM audit_entries WHERE category = $1 AND payload->>'stop_id' = $2`, CategoryReleased, stop.StopID).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if !SamePartition(acct, a) {
		t.Fatalf("release row account_id = %v, want the stop's partition %v", acct, a)
	}
	snap, err := st.Read(context.Background(), a, testRepo)
	if err != nil || snap.Frozen() {
		t.Fatalf("Read(A) after release = (%+v, %v), want no stop", snap, err)
	}
	if len(snap.Released) != 1 || !snap.Released[0].CrossPartition {
		t.Fatalf("Released = %+v, want one cross-partition release", snap.Released)
	}
}

func TestStore_ApplyRefusesPartitionMismatch(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a := makeAccount(t, pool)
	_, err := st.Apply(context.Background(), ApplyParams{Partition: nil, Repo: testRepo, Actor: "github:o", Timestamp: time.Now()},
		func(s State) (Event, error) {
			return Engage(s, EngageInput{Repo: testRepo, Actor: "github:o", Partition: a, Reason: "r", Now: time.Now()})
		})
	if !errors.Is(err, ErrEventPartitionMismatch) {
		t.Fatalf("err = %v, want ErrEventPartitionMismatch", err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries WHERE category = $1`, CategoryEngaged).Scan(&n); err != nil || n != 0 {
		t.Fatalf("engage rows = %d (%v), want 0", n, err)
	}
}

// barrier parks every caller reaching afterRead until all n have arrived or
// the timeout fires. With the read inside the advisory lock only one caller
// is ever parked (the other waits on the lock), so the timeout releases it
// and the second caller reads the released state.
type barrier struct {
	n       int
	timeout time.Duration
	release chan struct{}
	mu      sync.Mutex
	arrived int
}

func (b *barrier) hook() {
	b.mu.Lock()
	b.arrived++
	if b.arrived == b.n {
		close(b.release)
	}
	b.mu.Unlock()
	select {
	case <-b.release:
	case <-time.After(b.timeout):
	}
}

func TestStore_ConcurrentReleaseOfOneStopAppendsOnce(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a := makeAccount(t, pool)
	stop := engageApply(t, st, a, "github:o", "r").State.Engaged[0]

	b := &barrier{n: 2, timeout: 2 * time.Second, release: make(chan struct{})}
	st.afterRead = b.hook
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = releaseApply(st, stop, releaseIn(stop.StopID, "github:o", a, AuthorityNone))
		}(i)
	}
	wg.Wait()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'stop_id' = $2`, CategoryReleased, stop.StopID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("release rows = %d (errs %v), want exactly 1", n, errs)
	}
	if errors.Is(errs[0], ErrStopAlreadyReleased) == errors.Is(errs[1], ErrStopAlreadyReleased) {
		t.Fatalf("errs = %v, want exactly one ErrStopAlreadyReleased", errs)
	}
}

func TestStore_AdmissionRead_UntenantedSeesAccountBoundStop(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a := makeAccount(t, pool)
	stop := engageApply(t, st, a, "github:o", "r").State.Engaged[0]
	got, err := st.ReadAdmission(context.Background(), AdmissionScope{Repo: testRepo})
	if err != nil {
		t.Fatal(err)
	}
	if ids := stopIDs(got.Engaged); len(ids) != 1 || ids[0] != stop.StopID {
		t.Fatalf("untenanted admission read = %v, want [%s]", ids, stop.StopID)
	}
}

func TestStore_AdmissionRead_TenantedExcludesForeignAccount(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a, b := makeAccount(t, pool), makeAccount(t, pool)
	engageApply(t, st, b, "github:b", "r")
	nullStop := engageApply(t, st, nil, "github:n", "r").State.Engaged[0]
	got, err := st.ReadAdmission(context.Background(), AdmissionScope{AccountID: a, Repo: testRepo})
	if err != nil {
		t.Fatal(err)
	}
	if ids := stopIDs(got.Engaged); len(ids) != 1 || ids[0] != nullStop.StopID {
		t.Fatalf("A's admission read = %v, want only the NULL stop %s", ids, nullStop.StopID)
	}
}

func TestStore_AdmissionRead_UntenantedFailsClosedUnderRLSRole(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	admin, err := postgres.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	t.Cleanup(admin.Close)
	a := makeAccount(t, admin)
	engageApply(t, NewStore(admin), a, "github:o", "r")

	probe := newProbePool(ctx, t, admin, dbURL)
	got, err := NewStore(probe).ReadAdmission(ctx, AdmissionScope{Repo: testRepo})
	if err == nil {
		t.Fatalf("untenanted admission read under an RLS-subject role = (%v, nil), want an error (fail closed, never a filtered list)", stopIDs(got.Engaged))
	}
	// The refusal must be the row-security policy's own (SQLSTATE 42501,
	// "query would be affected by row-level security policy"), not a grant
	// or connection failure that would pass without row_security = off.
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" || !strings.Contains(pgErr.Message, "row-level security") {
		t.Fatalf("untenanted admission read error = %v; want SQLSTATE 42501 raised by the row-level security policy", err)
	}
}

func TestStore_ReadVisible_TaggedByBinding(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a, b := makeAccount(t, pool), makeAccount(t, pool)
	sa := engageApply(t, st, a, "github:a", "r").State.Engaged[0]
	sb := engageApply(t, st, b, "github:b", "r").State.Engaged[0]
	sn := engageApply(t, st, nil, "github:n", "r").State.Engaged[0]

	v, err := st.ReadVisible(context.Background(), a, testRepo)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string][2]bool{}
	for _, s := range v.Stops {
		tags[s.StopID] = [2]bool{s.BindsAccount, s.BindsUntenanted}
	}
	want := map[string][2]bool{sa.StopID: {true, true}, sn.StopID: {true, true}, sb.StopID: {false, true}}
	if fmt.Sprint(tags) != fmt.Sprint(want) {
		t.Fatalf("ReadVisible(A) tags = %v, want %v", tags, want)
	}
}

func TestStore_Related_StrictPartition(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a, b := makeAccount(t, pool), makeAccount(t, pool)
	ctx := context.Background()
	seedRun := func(repo string, acct *uuid.UUID) {
		if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, account_id)
			VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'pending', 'local', $3)`, uuid.New(), repo, acct); err != nil {
			t.Fatalf("seed run: %v", err)
		}
	}
	seedRun("o/r", nil)
	seedRun("o/q", a)
	if _, err := pool.Exec(ctx, `INSERT INTO campaigns (id, repo, epic_ref, state, account_id) VALUES ($1, 'o/p', 'issue:1', 'running', $2)`, uuid.New(), b); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
	cases := []struct {
		name      string
		partition *uuid.UUID
		repo      string
		want      bool
	}{
		{"A on R (only an untenanted run)", a, "o/r", false},
		{"NULL on R", nil, "o/r", true},
		{"A on Q", a, "o/q", true},
		{"B on P (campaign)", b, "o/p", true},
		{"A on P", a, "o/p", false},
	}
	for _, c := range cases {
		got, err := st.Related(ctx, c.partition, c.repo)
		if err != nil || got != c.want {
			t.Errorf("%s: Related = (%v, %v), want %v", c.name, got, err, c.want)
		}
	}
}

func TestStore_AccountPartitionIsolation(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a, b := makeAccount(t, pool), makeAccount(t, pool)
	sa := engageApply(t, st, a, "github:a", "r").State.Engaged[0]
	engageApply(t, st, b, "github:b", "r")
	got, err := st.Read(context.Background(), a, testRepo)
	if err != nil {
		t.Fatal(err)
	}
	if ids := stopIDs(got.Engaged); len(ids) != 1 || ids[0] != sa.StopID {
		t.Fatalf("Read(A) = %v, want only A's stop", ids)
	}
	// B's captain cannot release A's stop: it does not bind B.
	if _, err := releaseApply(st, sa, releaseIn(sa.StopID, "github:cap", b, AuthoritySittingCaptain)); !errors.Is(err, ErrStopNotFound) {
		t.Fatalf("B releasing A's stop: err = %v, want ErrStopNotFound", err)
	}
}

// newProbePool creates a per-test NOSUPERUSER NOBYPASSRLS login role and
// returns a pool connected as it (the crewmessage rls_test shape).
func newProbePool(ctx context.Context, t *testing.T, admin *pgxpool.Pool, dbURL string) *pgxpool.Pool {
	t.Helper()
	role := "fh_as_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const password = "fishhawk-as-probe"
	for _, sql := range []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS", role, password),
		"GRANT USAGE ON SCHEMA public TO " + role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA public TO " + role,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, dbURL)
		if err != nil {
			return
		}
		defer func() { _ = c.Close(ctx) }()
		_, _ = c.Exec(ctx, "DROP OWNED BY "+role)
		_, _ = c.Exec(ctx, "DROP ROLE IF EXISTS "+role)
	})
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	probe, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("connect probe: %v", err)
	}
	t.Cleanup(probe.Close)
	var super, bypass bool
	if err := probe.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil {
		t.Fatal(err)
	}
	if super || bypass {
		t.Fatalf("probe rolsuper=%v rolbypassrls=%v, want false/false", super, bypass)
	}
	return probe
}

// ---- Watch verbs (#6185) ----

const watchSubject = "watch:seat-subject"

func watchOwner(gen int) *WatchOwner {
	return &WatchOwner{SeatID: "seat-" + fmt.Sprint(gen), Generation: gen}
}

func tp(t time.Time) *time.Time { return &t }

// watchEngageEv builds a watch-owned engage event BY CONSTRUCTION.
func watchEngageEv(id string, partition *uuid.UUID, gen int, exp time.Time) Event {
	return Event{Kind: CategoryEngaged, Repo: testRepo, StopID: id, Partition: partition,
		Reason: "watch reason", OwnerSubject: watchSubject, OwnerKind: "agent", ExpiresAt: tp(exp),
		SeatID: "seat-" + fmt.Sprint(gen), SeatGeneration: gen}
}

func watchEngageIn(partition *uuid.UUID, exp *time.Time, max time.Duration) EngageInput {
	return EngageInput{Repo: testRepo, Actor: watchSubject, ActorKind: "agent", Agent: true,
		Partition: partition, Reason: "freeze", ExpiresAt: exp, Now: t0,
		Watch: watchOwner(1), WatchMaxExpiry: max}
}

func watchReleaseIn(id string, partition *uuid.UUID, gen int) ReleaseInput {
	return ReleaseInput{Repo: testRepo, StopID: id, Actor: watchSubject, ActorKind: "agent", Agent: true,
		Partition: partition, Acknowledgment: "ack", Watch: watchOwner(gen)}
}

// maxDuration is the largest representable time.Duration.
const maxDuration = time.Duration(1<<63 - 1)

func TestEngage_WatchExpiryBound(t *testing.T) {
	max := DefaultWatchMaxExpiry
	cases := []struct {
		name string
		exp  *time.Time
		max  time.Duration
		want error
	}{
		{"nil expiry", nil, max, ErrWatchExpiryRequired},
		{"zero bound", tp(t0.Add(time.Hour)), 0, ErrWatchBoundInvalid},
		{"negative bound", tp(t0.Add(time.Hour)), -time.Hour, ErrWatchBoundInvalid},
		{"past", tp(t0.Add(-time.Second)), max, ErrExpiryNotFuture},
		{"now", tp(t0), max, ErrExpiryNotFuture},
		{"exactly max", tp(t0.Add(max)), max, nil},
		{"max plus 1s", tp(t0.Add(max + time.Second)), max, ErrWatchExpiryTooFar},
		{"30h under default", tp(t0.Add(30 * time.Hour)), max, ErrWatchExpiryTooFar},
		{"30h under a non-default 48h", tp(t0.Add(30 * time.Hour)), 48 * time.Hour, nil},
		// f6457650: the largest time.Duration bound. Time.Sub saturates at it,
		// so only an instant comparison refuses one nanosecond beyond.
		{"exactly the maximum Duration horizon", tp(t0.Add(maxDuration)), maxDuration, nil},
		{"one ns beyond the maximum Duration horizon", tp(t0.Add(maxDuration).Add(time.Nanosecond)), maxDuration, ErrWatchExpiryTooFar},
	}
	for _, c := range cases {
		err := CheckWatchExpiry(c.exp, t0, c.max)
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: CheckWatchExpiry = %v, want %v", c.name, err, c.want)
		}
		ev, err := Engage(State{}, watchEngageIn(nil, c.exp, c.max))
		if c.want != nil {
			if !errors.Is(err, c.want) || ev.Kind != "" {
				t.Errorf("%s: Engage = (%+v, %v), want the zero event and %v", c.name, ev, err, c.want)
			}
			continue
		}
		if err != nil || ev.ExpiresAt == nil || !ev.ExpiresAt.Equal(*c.exp) {
			t.Errorf("%s: Engage = (%+v, %v), want an engage expiring at %v", c.name, ev, err, c.exp)
		}
	}
	// A human engage is not bounded by the watch setting.
	if _, err := Engage(State{}, EngageInput{Repo: testRepo, Actor: "github:h", Reason: "r", Now: t0,
		ExpiresAt: tp(t0.Add(30 * 24 * time.Hour))}); err != nil {
		t.Fatalf("human engage 30d ahead: %v, want admitted", err)
	}
}

func TestEngage_WatchOwnerInvalid(t *testing.T) {
	exp := tp(t0.Add(time.Hour))
	for name, w := range map[string]*WatchOwner{
		"empty seat id":  {SeatID: "", Generation: 1},
		"blank seat id":  {SeatID: "  ", Generation: 1},
		"generation 0":   {SeatID: "s", Generation: 0},
		"generation < 0": {SeatID: "s", Generation: -1},
	} {
		in := watchEngageIn(nil, exp, time.Hour)
		in.Watch = w
		if _, err := Engage(State{}, in); !errors.Is(err, ErrWatchOwnerInvalid) {
			t.Errorf("%s: engage err = %v, want ErrWatchOwnerInvalid", name, err)
		}
		rin := watchReleaseIn("x", nil, 1)
		rin.Watch = w
		if _, err := Release(State{}, rin); !errors.Is(err, ErrWatchOwnerInvalid) {
			t.Errorf("%s: release err = %v, want ErrWatchOwnerInvalid", name, err)
		}
	}
	// A WatchOwner on a non-agent actor is a programming error, refused.
	in := watchEngageIn(nil, exp, time.Hour)
	in.Agent = false
	if _, err := Engage(State{}, in); !errors.Is(err, ErrWatchOwnerInvalid) {
		t.Errorf("non-agent with Watch: engage err = %v, want ErrWatchOwnerInvalid", err)
	}
}

func TestEngage_AgentWithoutWatchRefused(t *testing.T) {
	in := watchEngageIn(nil, tp(t0.Add(time.Hour)), time.Hour)
	in.Watch = nil
	if _, err := Engage(State{}, in); !errors.Is(err, ErrActorIsAgent) {
		t.Fatalf("agent without Watch: engage err = %v, want ErrActorIsAgent", err)
	}
	st := stateWith(t, watchEngageEv("w1", nil, 1, t0.Add(time.Hour)))
	rin := watchReleaseIn("w1", nil, 1)
	rin.Watch = nil
	if _, err := Release(st, rin); !errors.Is(err, ErrActorIsAgent) {
		t.Fatalf("agent without Watch: release err = %v, want ErrActorIsAgent", err)
	}
}

func TestEngage_WatchRecordsSeatAndNoticeRuns(t *testing.T) {
	runs := []uuid.UUID{uuid.New(), uuid.New()}
	in := watchEngageIn(uid("A"), tp(t0.Add(time.Hour)), time.Hour)
	in.NoticeRuns = runs
	ev, err := Engage(State{}, in)
	if err != nil {
		t.Fatal(err)
	}
	if ev.SeatID != "seat-1" || ev.SeatGeneration != 1 || fmt.Sprint(ev.NoticeRuns) != fmt.Sprint(runs) {
		t.Fatalf("watch engage event = %+v, want seat-1/1 and notice runs %v", ev, runs)
	}
	runs[0] = uuid.Nil
	if ev.NoticeRuns[0] == uuid.Nil {
		t.Fatal("event NoticeRuns aliases the input slice, want a copy")
	}
	// A human engage never records watch fields, even if handed notice runs.
	hev, err := Engage(State{}, EngageInput{Repo: testRepo, Actor: "github:h", Reason: "r", Now: t0, NoticeRuns: runs})
	if err != nil || hev.watchAct() || hev.NoticeRuns != nil {
		t.Fatalf("human engage = (%+v, %v), want no watch fields", hev, err)
	}
}

func TestRelease_WatchOwnerReleases(t *testing.T) {
	a := uid("A")
	exp := t0.Add(3 * time.Hour)
	st := stateWith(t, watchEngageEv("w1", a, 1, exp))
	in := watchReleaseIn("w1", a, 1)
	in.NoticeRuns = []uuid.UUID{uuid.New()}
	ev, err := Release(st, in)
	if err != nil {
		t.Fatal(err)
	}
	if ev.ReleaseBasis != BasisOwner || !ev.IdentityVerified || ev.SeatGeneration != 1 || ev.SeatID != "seat-1" ||
		len(ev.NoticeRuns) != 1 || ev.StopExpiresAt == nil || !ev.StopExpiresAt.Equal(exp) {
		t.Fatalf("watch release = %+v, want basis owner, verified, seat-1/1, one notice run, stop_expires_at %v", ev, exp)
	}
}

func TestRelease_WatchReplacementGenerationRefused(t *testing.T) {
	a := uid("A")
	st := stateWith(t, watchEngageEv("w1", a, 1, t0.Add(time.Hour)))
	// Same subject, same partition; only the generation differs.
	ev, err := Release(st, watchReleaseIn("w1", a, 2))
	if !errors.Is(err, ErrWatchStopNotOwned) || ev.Kind != "" {
		t.Fatalf("gen-2 release of a gen-1 stop = (%+v, %v), want ErrWatchStopNotOwned and no event", ev, err)
	}
	if !WatchOwns(st.Engaged[0], watchSubject, a, *watchOwner(1)) {
		t.Fatal("WatchOwns(gen 1) = false, want the engaging generation to own the stop")
	}
	if WatchOwns(st.Engaged[0], watchSubject, uid("B"), *watchOwner(1)) || WatchOwns(st.Engaged[0], "watch:other", a, *watchOwner(1)) {
		t.Fatal("WatchOwns true for another partition or subject")
	}
}

func TestRelease_WatchCannotReleaseHumanStop(t *testing.T) {
	a := uid("A")
	// A human-owned stop whose owner subject and partition equal the watch's,
	// BY CONSTRUCTION: only WatchOwned() differs.
	st := stateWith(t, engageEv("h1", a, watchSubject, "r"))
	if _, err := Release(st, watchReleaseIn("h1", a, 1)); !errors.Is(err, ErrWatchStopNotOwned) {
		t.Fatalf("watch release of a human stop: err = %v, want ErrWatchStopNotOwned", err)
	}
}

func TestRelease_WatchNeverUsesCaptainTier(t *testing.T) {
	a := uid("A")
	st := stateWith(t, engageEv("h1", a, "github:h", "r"), watchEngageEv("w2", a, 2, t0.Add(time.Hour)))
	for _, auth := range []ReleaseAuthority{AuthoritySittingCaptain, AuthorityPredicateVerified, AuthorityPredicateUnverified} {
		for _, id := range []string{"h1", "w2"} {
			in := watchReleaseIn(id, a, 1)
			in.Authority = auth
			if _, err := Release(st, in); !errors.Is(err, ErrWatchStopNotOwned) {
				t.Errorf("watch gen 1 with authority %d releasing %s: err = %v, want ErrWatchStopNotOwned", auth, id, err)
			}
		}
	}
}

func TestRelease_HumanReleasesWatchStopNeedsCaptainTier(t *testing.T) {
	a := uid("A")
	st := stateWith(t, watchEngageEv("w1", a, 1, t0.Add(time.Hour)))
	// A non-watch release naming the watch's own subject and partition, BY
	// CONSTRUCTION, is never the owner of a watch stop.
	in := releaseIn("w1", watchSubject, a, AuthorityNone)
	if _, err := Release(st, in); !errors.Is(err, ErrReleaseForbidden) {
		t.Fatalf("non-watch release of a watch stop without captain tier: err = %v, want ErrReleaseForbidden", err)
	}
	capIn := releaseIn("w1", "github:cap", a, AuthoritySittingCaptain)
	ev, err := Release(st, capIn)
	if err != nil || ev.ReleaseBasis != BasisCaptain || ev.watchAct() || ev.StopExpiresAt != nil || ev.NoticeRuns != nil {
		t.Fatalf("captain release of a watch stop = (%+v, %v), want basis captain and no watch fields", ev, err)
	}
}

func TestPayload_HumanRowsByteIdentical(t *testing.T) {
	exp := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	eng := Event{Kind: CategoryEngaged, Repo: testRepo, StopID: "s1", Reason: "r", OwnerSubject: "github:o", OwnerKind: "user", ExpiresAt: &exp}
	rel := Event{Kind: CategoryReleased, Repo: testRepo, StopID: "s1", ReleaserSubject: "github:c", ReleaserKind: "user",
		ReleaseBasis: BasisCaptain, IdentityVerified: true, ReleaserPartition: uid("A"), CrossPartition: true,
		StopReason: "r", Acknowledgment: "ack", NoticeTo: "github:o", NoticeToKind: "user"}
	want := map[string]string{
		"engage":  `{"repo":"acme/widgets","stop_id":"s1","reason":"r","owner_subject":"github:o","owner_kind":"user","expires_at":"2026-12-02T00:00:00Z"}`,
		"release": `{"repo":"acme/widgets","stop_id":"s1","releaser_subject":"github:c","releaser_kind":"user","release_basis":"captain","identity_verified":true,"releaser_partition":"` + uid("A").String() + `","cross_partition":true,"stop_reason":"r","acknowledgment":"ack","notice_to":"github:o","notice_to_kind":"user"}`,
	}
	for name, ev := range map[string]Event{"engage": eng, "release": rel} {
		got, err := ev.Payload()
		if err != nil || string(got) != want[name] {
			t.Errorf("%s payload =\n%s (%v)\nwant\n%s", name, got, err, want[name])
		}
	}
}

func TestPayload_WatchRowsCarryNoticeRunsAndOriginalExpiry(t *testing.T) {
	a := uid("A")
	exp := t0.Add(5 * time.Hour)
	runs := make([]uuid.UUID, 250)
	for i := range runs {
		runs[i] = uuid.New()
	}
	in := watchEngageIn(a, tp(exp), 24*time.Hour)
	in.NoticeRuns = runs
	ev, err := Engage(State{}, in)
	if err != nil {
		t.Fatal(err)
	}
	body, err := ev.Payload()
	if err != nil {
		t.Fatal(err)
	}
	var ep engagePayload
	if err := json.Unmarshal(body, &ep); err != nil || len(ep.NoticeRuns) != 250 || ep.SeatID != "seat-1" || ep.SeatGeneration != 1 {
		t.Fatalf("engage payload: %d notice runs, seat %q/%d (%v); want all 250, seat-1/1", len(ep.NoticeRuns), ep.SeatID, ep.SeatGeneration, err)
	}
	if fmt.Sprint(ep.NoticeRuns) != fmt.Sprint(runs) {
		t.Fatal("engage notice_runs changed order or content")
	}
	st := Derive(testRepo, []ChainEntry{{Sequence: 1, Category: CategoryEngaged, AccountID: a, Payload: body, Timestamp: t0}})
	rin := watchReleaseIn(ev.StopID, a, 1)
	rin.NoticeRuns = runs
	rev, err := Release(st, rin)
	if err != nil {
		t.Fatal(err)
	}
	rbody, err := rev.Payload()
	if err != nil {
		t.Fatal(err)
	}
	var rp releasePayload
	if err := json.Unmarshal(rbody, &rp); err != nil || len(rp.NoticeRuns) != 250 || rp.StopExpiresAt == nil || !rp.StopExpiresAt.Equal(exp) ||
		rp.SeatID != "seat-1" || rp.SeatGeneration != 1 {
		t.Fatalf("release payload %s (%v): want 250 notice runs, stop_expires_at %v, seat-1/1", rbody, err, exp)
	}
}

func TestPayload_RefusesMalformedWatchMarkers(t *testing.T) {
	exp := t0
	base := engageEv("s", nil, "github:o", "r")
	cases := map[string]func(*Event){
		"seat id without generation":        func(e *Event) { e.SeatID = "s" },
		"generation without seat id":        func(e *Event) { e.SeatGeneration = 1 },
		"notice runs on a human row":        func(e *Event) { e.NoticeRuns = []uuid.UUID{uuid.New()} },
		"stop_expires_at on a human row":    func(e *Event) { e.StopExpiresAt = &exp },
		"stop_expires_at on a watch engage": func(e *Event) { e.SeatID, e.SeatGeneration, e.StopExpiresAt = "s", 1, &exp },
	}
	for name, mut := range cases {
		ev := base
		mut(&ev)
		if _, err := ev.Payload(); !errors.Is(err, ErrEventInvalid) {
			t.Errorf("%s: Payload err = %v, want ErrEventInvalid", name, err)
		}
	}
}

func TestDerive_WatchOwner(t *testing.T) {
	a := uid("A")
	st := stateWith(t, watchEngageEv("w1", a, 3, t0.Add(time.Hour)), engageEv("h1", a, "github:h", "r"))
	if len(st.Engaged) != 2 {
		t.Fatalf("engaged = %+v", st.Engaged)
	}
	w, h := st.Engaged[0], st.Engaged[1]
	if !w.WatchOwned() || w.OwnerSeatID != "seat-3" || w.OwnerSeatGeneration != 3 {
		t.Fatalf("watch stop = %+v, want watch-owned seat-3/3", w)
	}
	if h.WatchOwned() || h.OwnerSeatID != "" || h.OwnerSeatGeneration != 0 {
		t.Fatalf("human stop = %+v, want not watch-owned", h)
	}
}

// ---- Apply on a caller's transaction (pgtest) ----

func watchEngageApplyParams(partition *uuid.UUID, tx pgx.Tx, inLock func(context.Context, pgx.Tx) error) ApplyParams {
	return ApplyParams{Partition: partition, Repo: testRepo, Actor: "github:o", ActorKind: audit.ActorUser,
		Timestamp: time.Now().UTC(), Tx: tx, InLock: inLock}
}

func humanEngage(partition *uuid.UUID) func(State) (Event, error) {
	return func(s State) (Event, error) {
		return Engage(s, EngageInput{Repo: testRepo, Actor: "github:o", ActorKind: "user", Partition: partition, Reason: "r", Now: time.Now()})
	}
}

func countCategory(t *testing.T, pool *pgxpool.Pool, cat string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries WHERE category = $1`, cat).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStoreApply_TxSavepointNoSecondConnection(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	a := makeAccount(t, pool)
	st := NewStore(pool)

	for _, commit := range []bool{false, true} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Runs before pool.Close (LIFO), so a failed assertion releases the
		// pool's only connection instead of hanging Close.
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		if err := postgres.SetTenant(ctx, tx, a.String()); err != nil {
			t.Fatal(err)
		}
		// The pool's only connection is held by tx: any second connection
		// would block until this deadline.
		actx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var inLockTx pgx.Tx
		applied, err := st.Apply(actx, watchEngageApplyParams(a, tx, func(_ context.Context, ltx pgx.Tx) error {
			inLockTx = ltx
			return nil
		}), humanEngage(a))
		cancel()
		if err != nil {
			t.Fatalf("Apply on the caller's tx (pool of one): %v", err)
		}
		if inLockTx == nil || inLockTx == tx {
			t.Fatalf("InLock tx = %v, want a savepoint of the caller's tx", inLockTx)
		}
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		} else if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		snap, err := st.Read(ctx, a, testRepo)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range snap.Engaged {
			found = found || s.StopID == applied.Event.StopID
		}
		if found != commit {
			t.Fatalf("commit=%v: stop recorded = %v; the append must ride the caller's transaction", commit, found)
		}
	}
}

func TestStoreApply_TxTenantMismatchRefused(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	a, b := makeAccount(t, pool), makeAccount(t, pool)
	st := NewStore(pool)
	cases := []struct {
		name      string
		guc       string
		partition *uuid.UUID
		want      error
	}{
		{"tx A, stop B", a.String(), b, ErrTxTenantMismatch},
		{"tx A, untenanted stop", a.String(), nil, ErrTxTenantMismatch},
		{"no tenant, stop A", "", a, ErrTxTenantMismatch},
		{"tx A, stop A", a.String(), a, nil},
		{"no tenant, untenanted stop", "", nil, nil},
	}
	for _, c := range cases {
		before := countCategory(t, pool, CategoryEngaged)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := postgres.SetTenant(ctx, tx, c.guc); err != nil {
			t.Fatal(err)
		}
		inLock := 0
		_, err = st.Apply(ctx, watchEngageApplyParams(c.partition, tx, func(context.Context, pgx.Tx) error { inLock++; return nil }), humanEngage(c.partition))
		if cerr := tx.Commit(ctx); cerr != nil {
			t.Fatalf("%s: commit: %v", c.name, cerr)
		}
		after := countCategory(t, pool, CategoryEngaged)
		if c.want != nil {
			if !errors.Is(err, c.want) || after != before || inLock != 0 {
				t.Errorf("%s: err = %v, rows %d -> %d, InLock calls %d; want %v, nothing appended, InLock never run", c.name, err, before, after, inLock, c.want)
			}
			continue
		}
		if err != nil || after != before+1 {
			t.Errorf("%s: err = %v, rows %d -> %d; want one engage appended", c.name, err, before, after)
		}
	}
}

var errInLockTest = errors.New("in-lock test failure")

func TestStoreApply_InLockErrorRollsBack(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	a := makeAccount(t, pool)
	st := NewStore(pool)
	decided := 0
	decide := func(s State) (Event, error) { decided++; return humanEngage(a)(s) }
	failing := func(context.Context, pgx.Tx) error { return errInLockTest }

	// Pool path.
	if _, err := st.Apply(ctx, watchEngageApplyParams(a, nil, failing), decide); !errors.Is(err, errInLockTest) {
		t.Fatalf("pool path: err = %v, want errInLockTest", err)
	}
	// Caller-tx path, then the caller COMMITS: the savepoint rollback leaves
	// nothing behind.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := postgres.SetTenant(ctx, tx, a.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Apply(ctx, watchEngageApplyParams(a, tx, failing), decide); !errors.Is(err, errInLockTest) {
		t.Fatalf("tx path: err = %v, want errInLockTest", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("caller commit after a rolled-back savepoint: %v", err)
	}
	if n := countCategory(t, pool, CategoryEngaged); n != 0 || decided != 0 {
		t.Fatalf("engage rows = %d, decide calls = %d; want 0 and 0", n, decided)
	}

	// The InLock error wins over a failing savepoint rollback: InLock closes
	// the connection (as pgx does when a statement's deadline fires).
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := postgres.SetTenant(ctx, tx2, a.String()); err != nil {
		t.Fatal(err)
	}
	_, err = st.Apply(ctx, watchEngageApplyParams(a, tx2, func(ctx context.Context, ltx pgx.Tx) error {
		_ = ltx.Conn().Close(ctx)
		return errInLockTest
	}), decide)
	_ = tx2.Rollback(ctx)
	if !errors.Is(err, errInLockTest) {
		t.Fatalf("closed connection: err = %v, want errInLockTest to survive the failed savepoint rollback", err)
	}
	if !strings.Contains(err.Error(), "savepoint rollback also failed") {
		t.Fatalf("closed connection: err = %v, want the failed rollback named", err)
	}
	if n := countCategory(t, pool, CategoryEngaged); n != 0 {
		t.Fatalf("engage rows = %d, want 0", n)
	}
}

// recordLockWaitersSQL counts ungranted advisory locks on ONE bigint key in
// THIS test's database: pgtest gives each test its own database in one
// shared cluster, and pg_locks is cluster-wide. pg_advisory_xact_lock(bigint)
// shows the key's high half as classid, its low half as objid, objsubid 1.
const recordLockWaitersSQL = `SELECT count(*) FROM pg_locks
 WHERE locktype = 'advisory' AND NOT granted
   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
   AND classid::bigint = $1 AND objid::bigint = $2 AND objsubid = 1`

func recordLockWaiters(ctx context.Context, pool *pgxpool.Pool, key int64) (int, error) {
	var n int
	err := pool.QueryRow(ctx, recordLockWaitersSQL, int64(uint64(key)>>32), int64(uint64(key)&0xffffffff)).Scan(&n)
	return n, err
}

// startAdvisoryDecoy parks n UNGRANTED waiters on key in the database
// dbURL names, on a pool of its own (so the test's pool keeps its
// connections): a holder takes the session lock and n connections wait on
// it. It returns once all n show in pg_locks; t.Cleanup cancels the waiters,
// unlocks the holder and closes the decoy pool.
func startAdvisoryDecoy(t *testing.T, dbURL string, key int64, n int) {
	t.Helper()
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = int32(n + 2) //nolint:gosec // a handful of test connections
	dp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dp.Close)
	holder, err := dp.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
		holder.Release()
		t.Fatal(err)
	}
	wctx, cancel := context.WithCancel(ctx)
	var waiters sync.WaitGroup
	for range n {
		waiters.Add(1)
		go func() {
			defer waiters.Done()
			if c, err := dp.Acquire(wctx); err == nil {
				_, _ = c.Exec(wctx, "SELECT pg_advisory_lock($1)", key)
				c.Release()
			}
		}()
	}
	t.Cleanup(func() {
		cancel()
		waiters.Wait()
		_, _ = holder.Exec(ctx, "SELECT pg_advisory_unlock($1)", key)
		holder.Release()
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := recordLockWaiters(ctx, dp, key)
		if err != nil {
			t.Fatal(err)
		}
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("setup: %d decoy waiters showed in pg_locks, want %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestStoreApply_InLockRunsUnderRecordLock: a second Apply on the same
// record waits on the record lock while the first holds it inside InLock,
// so its InLock runs only after the first commits. The wait is observed in
// pg_locks for THIS test's database and THIS record's key only (8c522f77,
// 4a6591ff): decoys are parked first, two waiters on the same key in
// another pgtest database of the shared cluster and two on another key in
// this database, so a count that drops either filter reads at least 2 and
// never 1. Every exit releases the first worker and waits for both
// (t.Cleanup), so a failure never leaves an Apply holding a pooled
// connection at pool close. Counterfactual: drop the database or the key
// filter -> the bounded wait fails (waiters >= 2).
func TestStoreApply_InLockRunsUnderRecordLock(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	a := makeAccount(t, pool)
	st := NewStore(pool)
	key := allStopLockKey(a, testRepo)
	startAdvisoryDecoy(t, pgtest.NewURL(t), key, 2)             // same key, another database
	startAdvisoryDecoy(t, pool.Config().ConnString(), key^1, 2) // this database, another key

	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release1) }) }
	var second atomic.Bool
	var workers sync.WaitGroup
	errs := make(chan error, 2)
	// Registered after the pools, so it runs first (LIFO): release the first
	// worker, cancel both Applies, and wait for every worker to return.
	t.Cleanup(func() {
		releaseFirst()
		cancel()
		workers.Wait()
	})
	workers.Add(1)
	go func() {
		defer workers.Done()
		_, err := st.Apply(ctx, watchEngageApplyParams(a, nil, func(context.Context, pgx.Tx) error {
			close(entered1)
			<-release1
			return nil
		}), humanEngage(a))
		errs <- err
	}()
	select {
	case <-entered1:
	case err := <-errs:
		t.Fatalf("the first Apply returned before its InLock: %v", err)
	case <-ctx.Done():
		t.Fatal("the first Apply never reached its InLock")
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		_, err := st.Apply(ctx, watchEngageApplyParams(a, nil, func(context.Context, pgx.Tx) error {
			second.Store(true)
			return nil
		}), humanEngage(a))
		errs <- err
	}()
	// Deterministic: wait until the second Apply is WAITING on this record's
	// lock in this database (pg_locks), not on a timer; bounded.
	deadline := time.Now().Add(10 * time.Second)
	for {
		waiting, err := recordLockWaiters(ctx, pool, key)
		if err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the second Apply never showed as the one waiter on the record lock (waiters = %d)", waiting)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if second.Load() {
		t.Fatal("the second Apply's InLock ran while the first held the record lock")
	}
	releaseFirst()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if !second.Load() {
		t.Fatal("the second Apply's InLock never ran")
	}
}

// stallingTx is a pgx.Tx double for applyInTx's caller transaction and its
// savepoint: QueryRow answers an unset tenant, Begin returns sp, and
// Rollback stalls (a PostgreSQL that stopped answering) until its context
// ends or a 3s safety timer fires. Anything else panics.
type stallingTx struct {
	pgx.Tx
	sp            *stallingTx
	rollbackCtxOK bool // the rollback context was live on entry
	rollbackDL    bool // the rollback context carried a deadline
}

type unsetTenantRow struct{}

func (unsetTenantRow) Scan(dest ...any) error {
	*(dest[0].(**string)) = nil
	return nil
}

func (f *stallingTx) QueryRow(context.Context, string, ...any) pgx.Row { return unsetTenantRow{} }
func (f *stallingTx) Begin(context.Context) (pgx.Tx, error)            { return f.sp, nil }
func (f *stallingTx) Rollback(ctx context.Context) error {
	f.rollbackCtxOK = ctx.Err() == nil
	_, f.rollbackDL = ctx.Deadline()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
		return errors.New("rollback stalled until the test's safety timer")
	}
}

// TestApplyInTx_StalledRollbackBounded (a178da2b): after an InLock failure
// on the caller-transaction path, a savepoint rollback that never answers
// returns within applyCleanupTimeout, and the InLock error survives it. The
// rollback context is detached from a caller context that has already
// ended (it is live on entry) yet carries its own deadline.
// Counterfactual: roll back on context.WithoutCancel(ctx) alone -> Apply
// waits for the 3s safety timer.
func TestApplyInTx_StalledRollbackBounded(t *testing.T) {
	prev := applyCleanupTimeout
	applyCleanupTimeout = 100 * time.Millisecond
	t.Cleanup(func() { applyCleanupTimeout = prev })
	caller, cancel := context.WithCancel(context.Background())
	cancel() // the body failed at the caller's deadline
	sp := &stallingTx{}
	start := time.Now()
	err := applyInTx(caller, &stallingTx{sp: sp}, nil, func(pgx.Tx) error { return errInLockTest })
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("applyInTx returned after %v, want within 1s of its %v cleanup bound", elapsed, applyCleanupTimeout)
	}
	if !errors.Is(err, errInLockTest) || !strings.Contains(err.Error(), "savepoint rollback also failed") {
		t.Fatalf("err = %v, want errInLockTest with the timed-out rollback named", err)
	}
	if !sp.rollbackCtxOK || !sp.rollbackDL {
		t.Fatalf("rollback context live on entry = %v, deadline set = %v; want a detached context with its own deadline", sp.rollbackCtxOK, sp.rollbackDL)
	}
}

// ---- Record lock order and acquisition budget ----

func recordTx(t *testing.T, ctx context.Context, pool *pgxpool.Pool, account *uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if err := postgres.SetTenant(ctx, tx, tenantString(account)); err != nil {
		t.Fatal(err)
	}
	return tx
}

func holdRecord(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key int64) pgx.Tx {
	t.Helper()
	tx := recordTx(t, ctx, pool, nil)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
		t.Fatal(err)
	}
	return tx
}

// Probe in a fresh transaction so the backend cannot reacquire its own lock.
func probeRecord(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key int64, shared, want bool) {
	t.Helper()
	sql := "SELECT pg_try_advisory_xact_lock($1)"
	if shared {
		sql = "SELECT pg_try_advisory_xact_lock_shared($1)"
	}
	var got bool
	if err := pool.QueryRow(ctx, sql, key).Scan(&got); err != nil || got != want {
		t.Fatalf("probe key %d shared=%t: got %t, %v, want %t", key, shared, got, err, want)
	}
}

// Include both halves of a bigint key, the current database and the exact
// backend. An empty mode means that backend must have no lock on the key.
func checkRecordMode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, pid uint32, key int64, mode string, granted bool) {
	t.Helper()
	var n int
	var matches bool
	err := pool.QueryRow(ctx, `SELECT count(*), coalesce(bool_and(mode = $4 AND granted = $5), false)
		FROM pg_locks WHERE locktype = 'advisory' AND objsubid = 1 AND pid = $1
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid::bigint = $2 AND objid::bigint = $3`,
		pid, int64(uint64(key)>>32), int64(uint64(key)&0xffffffff), mode, granted).Scan(&n, &matches)
	if err != nil || (mode == "" && n != 0) || (mode != "" && (n != 1 || !matches)) {
		t.Fatalf("pid %d key %d: want mode %q granted=%t, got %d locks match=%t err=%v", pid, key, mode, granted, n, matches, err)
	}
}

func waitRecord(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key int64, finished <-chan error) {
	t.Helper()
	for {
		n, err := recordLockWaiters(ctx, pool, key)
		if err != nil {
			t.Fatal(err)
		}
		if key == charterOrderKey(testRepo) {
			if n == 1 {
				return
			}
		} else {
			if n != 0 {
				t.Fatalf("watch writer queued on record %d", key)
			}
			var polling bool
			err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND state='idle in transaction' AND query LIKE 'SELECT 1 WHERE pg_try_advisory_xact_lock%')").Scan(&polling)
			if err != nil {
				t.Fatal(err)
			}
			if polling {
				return
			}
		}
		select {
		case err := <-finished:
			t.Fatalf("operation returned without waiting on %d: %v", key, err)
		case <-ctx.Done():
			t.Fatalf("no waiter on %d: %v", key, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

type recordCall struct {
	key    int64
	shared bool
	ctx    context.Context
}

// Trace the real savepoint because pg_locks coalesces repeated acquisitions.
type recordTrace struct {
	pgx.Tx
	calls *[]recordCall
}

func (r recordTrace) Begin(ctx context.Context) (pgx.Tx, error) {
	sp, err := r.Tx.Begin(ctx)
	return recordTrace{sp, r.calls}, err
}

func (r recordTrace) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "advisory_xact_lock") {
		*r.calls = append(*r.calls, recordCall{args[0].(int64), strings.Contains(sql, "_shared"), ctx})
	}
	return r.Tx.Exec(ctx, sql, args...)
}

func seedRecord(t *testing.T, pool *pgxpool.Pool, ev Event) *audit.Entry {
	t.Helper()
	e, err := audit.NewPostgresRepository(pool).AppendGlobalChained(t.Context(), audit.GlobalChainAppendParams{
		Timestamp: t0, Category: ev.Kind, AccountID: ev.Partition, Payload: entry(t, 1, ev.Partition, ev).Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// Seed releases independently of the lock path under test.
func recordAct(t *testing.T, pool *pgxpool.Pool, partition *uuid.UUID, watch, release bool) (ApplyParams, func(State) (Event, error)) {
	t.Helper()
	p := ApplyParams{Partition: partition, Repo: testRepo, Actor: "github:o", ActorKind: audit.ActorUser, Timestamp: t0}
	if watch {
		p.Actor, p.ActorKind, p.OrderWithCharter = watchSubject, audit.ActorAgent, release
	}
	if !release {
		if !watch {
			return p, humanEngage(partition)
		}
		return p, func(s State) (Event, error) {
			return Engage(s, watchEngageIn(partition, tp(t0.Add(time.Hour)), 2*time.Hour))
		}
	}
	id := uuid.NewString()
	if watch {
		seedRecord(t, pool, watchEngageEv(id, partition, 1, t0.Add(time.Hour)))
		return p, func(s State) (Event, error) { return Release(s, watchReleaseIn(id, partition, 1)) }
	}
	seedRecord(t, pool, engageEv(id, partition, p.Actor, "maintenance"))
	return p, func(s State) (Event, error) { return Release(s, releaseIn(id, p.Actor, partition, AuthorityNone)) }
}

func TestLockRecord_RepositoryAndPartition(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a, b := makeAccount(t, pool), makeAccount(t, pool)
	ordering, own := charterOrderKey(testRepo), allStopLockKey(a, testRepo)
	for _, tc := range []struct {
		name                     string
		part                     *uuid.UUID
		watch, release, rollback bool
	}{
		{"human engage", a, false, false, false},
		{"human release", a, false, true, false},
		{"human NULL engage", nil, false, false, false},
		{"captain releases NULL", nil, false, true, false},
		{"watch engage", a, true, false, false},
		{"watch NULL engage", nil, true, false, true},
		{"watch release", a, true, true, false},
		{"watch release rollback", a, true, true, true},
		{"watch NULL release", nil, true, true, false},
		{"watch NULL release rollback", nil, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
			defer cancel()
			p, decide := recordAct(t, pool, tc.part, tc.watch, tc.release)
			if !tc.watch && tc.release && tc.part == nil {
				id := uuid.NewString()
				seedRecord(t, pool, engageEv(id, nil, "github:other", "maintenance"))
				decide = func(s State) (Event, error) {
					return Release(s, releaseIn(id, p.Actor, a, AuthoritySittingCaptain))
				}
			}
			var calls []recordCall
			if tc.watch {
				p.Tx = recordTrace{recordTx(t, ctx, pool, tc.part), &calls}
			}
			ordered := tc.watch && tc.release
			check := func(pid uint32) {
				orderingMode, ownMode, nullMode := "", "ExclusiveLock", ""
				if tc.part == nil {
					nullMode, ownMode = "ExclusiveLock", ""
				}
				if ordered {
					orderingMode = "ShareLock"
					if tc.part == nil {
						orderingMode = "ExclusiveLock"
					}
				}
				checkRecordMode(t, ctx, pool, pid, ordering, orderingMode, true)
				checkRecordMode(t, ctx, pool, pid, allStopLockKey(nil, testRepo), nullMode, true)
				checkRecordMode(t, ctx, pool, pid, own, ownMode, true)
				probeRecord(t, ctx, pool, ordering, false, !ordered)
				probeRecord(t, ctx, pool, ordering, true, orderingMode != "ExclusiveLock")
				probeRecord(t, ctx, pool, own, false, tc.part == nil)
				probeRecord(t, ctx, pool, own, true, tc.part == nil)
				probeRecord(t, ctx, pool, allStopLockKey(tc.part, "Acme/widgets"), false, true)
				if ordered && tc.part != nil {
					peer := recordTx(t, ctx, pool, b)
					if err := LockRecord(ctx, peer, b, testRepo); err != nil {
						t.Fatalf("compatible B: %v", err)
					}
					_ = peer.Rollback(ctx)
				}
			}
			checked := false
			p.InLock = func(_ context.Context, tx pgx.Tx) error {
				check(tx.Conn().PgConn().PID())
				if tc.watch {
					locks := calls
					if ordered {
						if len(locks) != 2 || locks[0].shared != (tc.part != nil) || locks[0].key != ordering {
							t.Fatalf("want ordering key first, then record: %+v", locks)
						}
						locks = locks[1:]
					}
					if len(locks) != 1 || locks[0].shared || locks[0].key != allStopLockKey(tc.part, testRepo) {
						t.Fatalf("want exactly one exclusive target lock: %+v", locks)
					}
				}
				checked = true
				return nil
			}
			if _, err := st.Apply(ctx, p, decide); err != nil || !checked {
				t.Fatalf("Apply checked=%t: %v", checked, err)
			}
			if tc.watch {
				check(p.Tx.Conn().PgConn().PID())
				end := p.Tx.Commit
				if tc.rollback {
					end = p.Tx.Rollback
				}
				if err := end(ctx); err != nil {
					t.Fatal(err)
				}
			}
			probeRecord(t, ctx, pool, ordering, false, true)
			probeRecord(t, ctx, pool, own, false, true)
		})
	}

	t.Run("order blocked on tenant", func(t *testing.T) { checkOrderedWait(t, pool, a, own) })
	t.Run("order blocked on ordering", func(t *testing.T) { checkOrderedWait(t, pool, a, ordering) })
}

// Observe the partial lock set while the ordered path waits. Delaying the
// first lock also separates the two Exec calls for the absolute deadline check.
func checkOrderedWait(t *testing.T, pool *pgxpool.Pool, a *uuid.UUID, blocked int64) {
	t.Helper()
	ordering, own := charterOrderKey(testRepo), allStopLockKey(a, testRepo)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
	p, decide := recordAct(t, pool, a, true, true)
	holder := holdRecord(t, ctx, pool, blocked)
	var calls []recordCall
	p.Tx = recordTrace{recordTx(t, ctx, pool, a), &calls}
	pid := p.Tx.Conn().PgConn().PID()
	p.InLock = func(parent context.Context, _ pgx.Tx) error {
		if parent != ctx || len(calls) < 2 {
			return fmt.Errorf("want original parent and both lock calls, got %d", len(calls))
		}
		first, ok := calls[0].ctx.Deadline()
		second, _ := calls[len(calls)-1].ctx.Deadline()
		if !ok || !first.Equal(second) || calls[0].ctx.Err() != context.Canceled || calls[len(calls)-1].ctx.Err() != context.Canceled {
			return fmt.Errorf("want one acquisition deadline canceled before InLock, got %v, %v", first, second)
		}
		return nil
	}
	store := NewStore(pool)
	store.lockWait = timescale.D(2 * time.Second)
	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := store.Apply(ctx, p, decide)
		done <- err
	})
	defer func() { cancel(); wg.Wait() }()
	waitRecord(t, ctx, pool, blocked, done)
	if blocked == own {
		checkRecordMode(t, ctx, pool, pid, ordering, "ShareLock", true)
		checkRecordMode(t, ctx, pool, pid, own, "", false)
	} else {
		checkRecordMode(t, ctx, pool, pid, ordering, "ShareLock", false)
		checkRecordMode(t, ctx, pool, pid, own, "", false)
		probeRecord(t, ctx, pool, own, false, true)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStoreApply_StandaloneLockBudget(t *testing.T) { checkApplyBudget(t, false) }
func TestStoreApply_WatchLockBudget(t *testing.T)      { checkApplyBudget(t, true) }

func checkApplyBudget(t *testing.T, watch bool) {
	t.Helper()
	pool := pgtest.NewPool(t)
	a := makeAccount(t, pool)
	st := NewStore(pool)
	if st.lockWait != 15*time.Second || WatchRecordHold != 12*time.Second || WatchRecordHold >= st.lockWait {
		t.Fatalf("Apply lock budget = %s, want 15s. hold must be 12s and shorter. Update watch audience comments, allstop and fishhawkd READMEs, API and self-hosted.md together", st.lockWait)
	}
	if watch {
		t.Run("single deadline across both waits", func(t *testing.T) {
			checkOrderedWait(t, pool, a, charterOrderKey(testRepo))
		})
	}
	short := timescale.D(200 * time.Millisecond)
	for _, tc := range []struct {
		name                                  string
		part                                  *uuid.UUID
		release, blockOrdering, earlier, free bool
	}{
		{"engage", a, false, false, false, false},
		{"release", a, true, false, false, false},
		{"NULL engage", nil, false, false, false, false},
		{"NULL release", nil, true, false, false, false},
		{"release ordering", a, true, true, false, false},
		{"earlier caller", a, true, false, true, false},
		{"unblocked", a, true, false, false, true},
	} {
		if tc.blockOrdering && !watch {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			safety, stop := context.WithTimeout(t.Context(), timescale.D(6*time.Second))
			defer stop()
			p, decide := recordAct(t, pool, tc.part, watch, tc.release)
			if watch {
				p.Tx = recordTx(t, safety, pool, tc.part)
			}
			key := allStopLockKey(tc.part, testRepo)
			if tc.blockOrdering {
				key = charterOrderKey(testRepo)
			}
			var holder pgx.Tx
			if !tc.free {
				holder = holdRecord(t, safety, pool, key)
			}
			category := CategoryEngaged
			if tc.release {
				category = CategoryReleased
			}
			before := countCategory(t, pool, category)
			st.lockWait = short
			caller := timescale.D(4 * time.Second)
			if tc.earlier {
				st.lockWait, caller = caller, short
			}
			ctx, cancel := context.WithTimeout(safety, caller)
			defer cancel()
			inLock, decided := false, false
			p.InLock = func(parent context.Context, _ pgx.Tx) error {
				inLock = true
				if parent != ctx || parent.Err() != nil {
					return errors.New("InLock did not get the live parent context")
				}
				return nil
			}
			// A missing acquisition deadline must allow a real write well
			// before the safety deadline. Join the late unblock before probing.
			var unblock func()
			if holder != nil {
				done := make(chan struct{})
				timer := time.AfterFunc(4*short, func() {
					_ = holder.Rollback(safety)
					close(done)
				})
				unblock = func() {
					if timer.Stop() {
						_ = holder.Rollback(safety)
					} else {
						<-done
					}
				}
			}
			applied, err := st.Apply(ctx, p, func(state State) (Event, error) {
				decided = true
				return decide(state)
			})
			if unblock != nil {
				unblock()
			}
			if watch {
				if applied != nil {
					// Expose a spurious success to the independent reader too.
					if err := p.Tx.Commit(safety); err != nil {
						t.Fatal(err)
					}
				} else {
					_ = p.Tx.Rollback(safety)
				}
			}
			delta := countCategory(t, pool, category) - before
			if tc.free {
				if err != nil || applied == nil || !inLock || !decided || delta != 1 {
					t.Fatalf("unblocked Apply: %v, inLock=%t decided=%t writes=%d", err, inLock, decided, delta)
				}
			} else {
				if delta != 0 {
					t.Errorf("committed %d acts after the lock deadline", delta)
				}
				if applied != nil || inLock || decided || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "record lock") {
					t.Fatalf("want record lock deadline before InLock and decide, got %v, inLock=%t decided=%t", err, inLock, decided)
				}
				if (ctx.Err() != nil) != tc.earlier {
					t.Fatalf("caller error %v, earlier=%t", ctx.Err(), tc.earlier)
				}
			}
			// pgx can close a timed-out socket before Postgres processes
			// cancellation. Queue independent exclusive probes behind that
			// cleanup, bounded by the safety deadline.
			for _, part := range []*uuid.UUID{nil, a} {
				if _, err := pool.Exec(safety, "SELECT pg_advisory_xact_lock($1)", allStopLockKey(part, testRepo)); err != nil {
					t.Fatalf("record lock not released: %v", err)
				}
			}
		})
	}
}

// ---- Page decisions on the global chain ----

func pageBody(repo, id, phase string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"repo":%q,"stop_id":%q,"phase":%q}`, repo, id, phase))
}

func TestStoreAppendWatchPage_Validation(t *testing.T) {
	st := NewStore(nil)
	st.pageDB = pageFaultDB{fault: "begin", cause: errors.New("unexpected transaction")}
	valid := func(State, []ChainEntry) (json.RawMessage, error) { return pageBody(testRepo, "id", "sent"), nil }
	for _, tc := range []struct {
		repo, stop string
		want       error
	}{
		{"", "id", ErrRepoRequired}, {testRepo, "", ErrStopIDRequired}, {testRepo, "id", ErrDecideRequired},
	} {
		decide := valid
		if tc.want == ErrDecideRequired {
			decide = nil
		}
		if _, err := st.AppendWatchPage(t.Context(), nil, tc.repo, tc.stop, t0, decide); !errors.Is(err, tc.want) {
			t.Errorf("want %v before BEGIN, got %v", tc.want, err)
		}
	}
	pool := pgtest.NewPool(t)
	st = NewStore(pool)
	for _, body := range []json.RawMessage{pageBody("other/repo", "id", "sent"), pageBody(testRepo, "other", "sent"), json.RawMessage("{")} {
		row, err := st.AppendWatchPage(t.Context(), nil, testRepo, "id", t0, func(State, []ChainEntry) (json.RawMessage, error) { return body, nil })
		if n := countCategory(t, pool, CategoryWatchPage); n != 0 || row != nil || err == nil || !strings.Contains(err.Error(), "does not name") {
			t.Errorf("mismatched page %s committed rows=%d err=%v", body, n, err)
		}
	}
}

func TestStoreAppendWatchPage_Pinned(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	body := pageBody(testRepo, "id", "sent")
	st.pageDB = pageFaultDB{Pool: pool, reuse: body}
	row, err := st.AppendWatchPage(t.Context(), nil, testRepo, "id", t0, func(State, []ChainEntry) (json.RawMessage, error) { return body, nil })
	if err != nil {
		t.Fatal(err)
	}
	var id string
	err = pool.QueryRow(t.Context(), "SELECT payload->>'stop_id' FROM audit_entries WHERE sequence=$1", row.Sequence).Scan(&id)
	if err != nil || id != "id" || string(body) != string(pageBody(testRepo, "xx", "sent")) {
		t.Fatalf("page stop=%q after callback buffer reuse: %s %v", id, body, err)
	}
}

func TestWatchRecordHold(t *testing.T) {
	pool := pgtest.NewPool(t)
	tx := recordTx(t, t.Context(), pool, nil)
	outer, cancel := context.WithTimeout(t.Context(), timescale.D(3*time.Second))
	defer cancel()
	ctx, done := WithWatchBudget(outer, timescale.D(150*time.Millisecond))
	defer done()
	if err := tryPartition(ctx, tx, nil, testRepo); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
		if outer.Err() != nil {
			t.Fatal("record hold ran to the outer deadline")
		}
	case <-time.After(timescale.D(time.Second)):
		t.Fatal("record hold did not cancel the transaction")
	}
	cleanup, stop := WatchCleanup(ctx, WatchCleanupLimit)
	defer stop()
	if cleanup.Err() == nil {
		t.Fatal("rollback extended the record hold")
	}
}

func TestWatchCleanup_SharedCutoff(t *testing.T) {
	// Both savepoints are already past the same act deadline.
	end := time.Now().Add(-time.Second)
	parent, cancel := context.WithDeadline(t.Context(), end)
	defer cancel()
	ctx, done := WithWatchBudget(parent, WatchRecordHold)
	defer done()
	for range 2 {
		cleanup, stop := WatchCleanup(ctx, WatchCleanupLimit)
		d, _ := cleanup.Deadline()
		stop()
		if !d.Equal(end.Add(WatchCleanupLimit)) {
			t.Fatalf("rollback renewed cleanup beyond %v: %v", end.Add(WatchCleanupLimit), d)
		}
	}
}

func TestStoreAppendWatchPage_Atomic(t *testing.T) {
	pool := pgtest.NewPool(t)
	a, b := makeAccount(t, pool), makeAccount(t, pool)
	st := NewStore(pool)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(15*time.Second))
	defer cancel()
	id := uuid.NewString()
	source := seedRecord(t, pool, watchEngageEv(id, a, 1, t0.Add(time.Hour)))
	chain := audit.NewPostgresRepository(pool)
	// Each decoy differs on just one predicate. Give it both an act and
	// a page so either an overbroad fold or overbroad history is visible.
	for _, other := range []struct {
		part       *uuid.UUID
		repo, stop string
	}{
		{b, testRepo, id}, {nil, testRepo, id}, {a, "Acme/widgets", id}, {a, testRepo, uuid.NewString()},
	} {
		ev := watchEngageEv(other.stop, other.part, 1, t0.Add(time.Hour))
		ev.Repo = other.repo
		seedRecord(t, pool, ev)
		if _, err := chain.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
			Timestamp: t0, Category: CategoryWatchPage, AccountID: other.part, Payload: pageBody(other.repo, other.stop, "decoy"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	runID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, account_id)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'pending', 'local', $3)`, runID, testRepo, a); err != nil {
		t.Fatal(err)
	}
	for _, category := range []string{CategoryEngaged, CategoryWatchPage} {
		if _, err := chain.AppendChained(ctx, audit.ChainAppendParams{
			RunID: runID, Timestamp: t0, Category: category, Payload: pageBody(testRepo, id, "anchored"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := st.Read(ctx, a, testRepo)
	if err != nil {
		t.Fatal(err)
	}
	own, nullRecord := allStopLockKey(a, testRepo), allStopLockKey(nil, testRepo)
	var history []int64
	t.Run("claim and outcome skip NULL record and ordering key", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), timescale.D(4*time.Second))
		defer cancel()
		observer := holdRecord(t, ctx, pool, nullRecord)
		holdRecord(t, ctx, pool, charterOrderKey(testRepo))
		for _, phase := range []string{"claimed", "sent"} {
			// Mutating the caller's pointer must not redirect the append.
			part := *a
			stamp := t0.Add(time.Duration(len(history)+1) * time.Minute)
			row, err := st.AppendWatchPage(ctx, &part, testRepo, id, stamp, func(state State, pages []ChainEntry) (json.RawMessage, error) {
				if len(state.Engaged) != 1 || state.Engaged[0].Sequence != source.Sequence || len(state.Released) != 0 || state.SkippedEntries != 0 {
					t.Fatalf("wrong act fold: %+v", state)
				}
				checkPageHistory(t, pages, history)
				probeRecord(t, ctx, pool, own, true, false)
				probeRecord(t, ctx, pool, allStopLockKey(b, testRepo), false, true)
				part = *b
				return pageBody(testRepo, id, phase), nil
			})
			if err != nil || row == nil || row.Category != CategoryWatchPage || row.RunID != nil ||
				row.ActorKind == nil || *row.ActorKind != audit.ActorSystem || !row.Timestamp.Equal(stamp) ||
				!SamePartition(row.AccountID, a) || row.PrevHash == nil || row.EntryHash == "" {
				t.Fatalf("%s page while NULL record and ordering key held: %+v, %v", phase, row, err)
			}
			var persisted bool
			err = observer.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM audit_entries e
				WHERE sequence=$1 AND run_id IS NULL AND account_id=$2 AND category=$3 AND ts=$4
				AND actor_kind='system' AND payload->>'phase'=$5 AND entry_hash=$6
				AND prev_hash=(SELECT entry_hash FROM audit_entries WHERE account_id=$2 AND run_id IS NULL
					AND sequence < e.sequence ORDER BY sequence DESC LIMIT 1))`,
				row.Sequence, a, CategoryWatchPage, stamp, phase, row.EntryHash).Scan(&persisted)
			if err != nil || !persisted {
				t.Fatalf("missing chained %s on A: %v", phase, err)
			}
			history = append(history, row.Sequence)
			probeRecord(t, ctx, pool, own, false, true)
		}
	})
	after, err := st.Read(ctx, a, testRepo)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("page changed the act fold: %+v -> %+v, %v", before, after, err)
	}
	t.Run("NULL page", func(t *testing.T) {
		row, err := st.AppendWatchPage(ctx, nil, testRepo, id, t0, func(state State, pages []ChainEntry) (json.RawMessage, error) {
			if len(state.Engaged) != 1 || state.Engaged[0].Partition != nil || len(pages) != 1 || pages[0].AccountID != nil {
				t.Fatalf("wrong NULL history: %+v, %+v", state, pages)
			}
			probeRecord(t, ctx, pool, nullRecord, true, false)
			probeRecord(t, ctx, pool, own, false, true)
			return pageBody(testRepo, id, "claimed"), nil
		})
		if err != nil || row == nil || row.AccountID != nil || row.RunID != nil {
			t.Fatalf("NULL page: %+v, %v", row, err)
		}
	})
	t.Run("release waits behind page", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
		done := make(chan error, 1)
		var wg sync.WaitGroup
		defer func() { cancel(); wg.Wait() }()
		// This independent, otherwise valid release stops in InLock.
		// It must not get there until the page decision finishes.
		row, err := st.AppendWatchPage(ctx, a, testRepo, id, t0, func(_ State, pages []ChainEntry) (json.RawMessage, error) {
			checkPageHistory(t, pages, history)
			wg.Go(func() {
				p := ApplyParams{Partition: a, Repo: testRepo, Actor: watchSubject, ActorKind: audit.ActorAgent, Timestamp: t0,
					OrderWithCharter: true, InLock: func(context.Context, pgx.Tx) error { return errInLockTest }}
				_, err := st.Apply(ctx, p, func(s State) (Event, error) { return Release(s, watchReleaseIn(id, a, 1)) })
				done <- err
			})
			waitRecord(t, ctx, pool, own, done)
			return pageBody(testRepo, id, "claimed"), nil
		})
		if err != nil || row == nil || row.RunID != nil {
			t.Fatalf("page: %+v, %v", row, err)
		}
		if err := <-done; !errors.Is(err, errInLockTest) {
			t.Fatalf("release did not reach InLock after page: %v", err)
		}
	})
	t.Run("page sees winning release", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
		var wg sync.WaitGroup
		defer func() { cancel(); wg.Wait() }()
		tx := recordTx(t, ctx, pool, a)
		p := ApplyParams{Partition: a, Repo: testRepo, Actor: watchSubject, ActorKind: audit.ActorAgent, Timestamp: t0, Tx: tx, OrderWithCharter: true}
		act, err := st.Apply(ctx, p, func(s State) (Event, error) { return Release(s, watchReleaseIn(id, a, 1)) })
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		wg.Go(func() {
			row, err := st.AppendWatchPage(ctx, a, testRepo, id, t0, func(state State, pages []ChainEntry) (json.RawMessage, error) {
				if state.Frozen() || len(state.Released) != 1 || state.Released[0].Sequence != act.Entry.Sequence || state.SkippedEntries != 0 {
					return nil, fmt.Errorf("stale release fold: %+v", state)
				}
				return pageBody(testRepo, id, "sent"), nil
			})
			if err == nil && (row == nil || row.RunID != nil || row.PrevHash == nil || *row.PrevHash != act.Entry.EntryHash) {
				err = fmt.Errorf("page did not chain after release: %+v", row)
			}
			done <- err
		})
		waitRecord(t, ctx, pool, own, done)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("faults", checkPageFaults)
}

func checkPageHistory(t *testing.T, pages []ChainEntry, want []int64) {
	t.Helper()
	if len(pages) != len(want) {
		t.Fatalf("page history: got %d, want %v", len(pages), want)
	}
	for i, p := range pages {
		if p.Sequence != want[i] || p.Category != CategoryWatchPage {
			t.Fatalf("page %d: %+v, want sequence %d", i, p, want[i])
		}
	}
}

// Wrap a real page transaction. Except for lost reply, leave every fault
// recoverable so ignoring the error can commit a perfectly valid row.
type pageFaultDB struct {
	*pgxpool.Pool
	fault string
	cause error
	reuse json.RawMessage
}

func (db pageFaultDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	if opts.IsoLevel != pgx.ReadCommitted {
		return nil, fmt.Errorf("page isolation %q", opts.IsoLevel)
	}
	if db.fault == "begin" {
		return nil, db.cause
	}
	tx, err := db.Pool.BeginTx(ctx, opts)
	return &pageFaultTx{Tx: tx, db: db}, err
}

type pageFaultTx struct {
	pgx.Tx
	db    pageFaultDB
	locks int
}

func (tx *pageFaultTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "advisory_xact_lock") {
		tx.locks++
		if tx.locks == 2 && tx.db.reuse != nil {
			copy(tx.db.reuse, pageBody(testRepo, "xx", "sent"))
		}
	}
	switch {
	case tx.db.fault == "row security" && strings.Contains(sql, "row_security"),
		tx.db.fault == "lock" && tx.locks == 1,
		tx.db.fault == "append" && tx.locks == 2:
		return pgconn.CommandTag{}, tx.db.cause
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx *pageFaultTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	kinds := args[0].([]string)
	if tx.db.fault == "acts" && kinds[0] == CategoryEngaged || tx.db.fault == "pages" && kinds[0] == CategoryWatchPage {
		return nil, tx.db.cause
	}
	return tx.Tx.Query(ctx, sql, args...)
}

func (tx *pageFaultTx) Commit(ctx context.Context) error {
	if tx.db.reuse != nil {
		cleanup, cancel := WatchCleanup(ctx, time.Hour)
		defer cancel()
		end, _ := cleanup.Deadline()
		if end.IsZero() || time.Until(end) > WatchRecordHold {
			return errors.New("page commit outside record hold")
		}
	}
	if tx.db.fault == "reject" {
		return tx.db.cause
	}
	if err := tx.Tx.Commit(ctx); err != nil {
		return err
	}
	if tx.db.fault == "lost reply" {
		return tx.db.cause
	}
	return nil
}

func checkPageFaults(t *testing.T) {
	pool := pgtest.NewPool(t)
	st := NewStore(pool)
	a := makeAccount(t, pool)
	for _, fault := range []string{"begin", "row security", "lock", "acts", "pages", "refusal", "append", "reject", "lost reply"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
			defer cancel()
			id := uuid.NewString()
			seedRecord(t, pool, watchEngageEv(id, a, 1, t0.Add(time.Hour)))
			observer := recordTx(t, ctx, pool, nil)
			cause := errors.New(fault)
			st.pageDB = pageFaultDB{Pool: pool, fault: fault, cause: cause}
			called := false
			row, err := st.AppendWatchPage(ctx, a, testRepo, id, t0, func(State, []ChainEntry) (json.RawMessage, error) {
				called = true
				body := pageBody(testRepo, id, "claimed")
				if fault == "refusal" {
					return body, cause
				}
				return body, nil
			})
			wantCall := fault == "refusal" || fault == "append" || fault == "reject" || fault == "lost reply"
			if row != nil || !errors.Is(err, cause) || called != wantCall {
				t.Errorf("%s: result %+v, error %v, callback=%t, want no send authorization, injected cause and callback=%t", fault, row, err, called, wantCall)
			}
			var n int
			if err := observer.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE payload->>'stop_id'=$1 AND category=$2 AND run_id IS NULL AND account_id=$3`, id, CategoryWatchPage, a).Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := 0
			if fault == "lost reply" {
				want = 1
			}
			if n != want {
				t.Fatalf("%s committed %d pages, want %d", fault, n, want)
			}
			probeRecord(t, ctx, pool, allStopLockKey(a, testRepo), false, true)
			st.pageDB = pool
			row, err = st.AppendWatchPage(ctx, a, testRepo, id, t0, func(_ State, pages []ChainEntry) (json.RawMessage, error) {
				if len(pages) != want {
					t.Fatalf("replay saw %d pages, want %d", len(pages), want)
				}
				if want == 1 {
					return pageBody(testRepo, id, "sent"), nil
				}
				return pageBody(testRepo, id, "claimed"), nil
			})
			if err != nil || row == nil || row.RunID != nil {
				t.Fatalf("retry after %s: %+v, %v", fault, row, err)
			}
		})
	}
}

func TestStoreAppendWatchPage_Probe(t *testing.T) {
	url := pgtest.NewURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	defer cancel()
	admin, err := postgres.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	id := uuid.NewString()
	source := seedRecord(t, admin, watchEngageEv(id, nil, 1, t0.Add(time.Hour)))
	probe := newProbePool(ctx, t, admin, url)
	var seq int64
	if err := probe.QueryRow(ctx, "SELECT sequence FROM audit_entries WHERE sequence=$1", source.Sequence).Scan(&seq); err != nil || seq != source.Sequence {
		t.Fatalf("ordinary NULL read: %d, %v", seq, err)
	}
	called := false
	row, err := NewStore(probe).AppendWatchPage(ctx, nil, testRepo, id, t0, func(State, []ChainEntry) (json.RawMessage, error) {
		called = true
		return pageBody(testRepo, id, "claimed"), nil
	})
	var pgErr *pgconn.PgError
	if row != nil || called || !errors.As(err, &pgErr) || pgErr.Code != "42501" || !strings.Contains(pgErr.Message, "row-level security") {
		t.Fatalf("want RLS policy failure before callback, got row=%+v callback=%t err=%v", row, called, err)
	}
	if n := countCategory(t, admin, CategoryWatchPage); n != 0 {
		t.Fatalf("probe wrote %d pages", n)
	}
}
