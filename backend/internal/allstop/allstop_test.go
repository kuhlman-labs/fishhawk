package allstop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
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
