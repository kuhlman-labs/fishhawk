package mergequeue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// seedLandingWait inserts a terminal row on (testRepo, baseRef) BY
// CONSTRUCTION: enqueued enqueuedAgo, admitted admittedAgo (0: never
// admitted) and settled settledAgo before ONE database-clock instant, so both
// its enqueue-to-settle wait and its admit-to-settle line turn are exact.
func (f *fixture) seedLandingWait(runID uuid.UUID, baseRef string, state State, enqueuedAgo, admittedAgo, settledAgo time.Duration) {
	f.t.Helper()
	f.exec(`INSERT INTO merge_candidate_queue_entries
  (run_id, repo, base_ref, state, eject_reason, enqueued_at, anchored_head_sha, admitted_at, settled_at)
SELECT $1, $2, $3, $4::text, CASE WHEN $4::text <> 'merged' THEN 'verify_failed' END,
  c.ts - make_interval(secs => $5::float8), 'h',
  CASE WHEN $6::float8 > 0 THEN c.ts - make_interval(secs => $6::float8) END, c.ts - make_interval(secs => $7::float8)
FROM (SELECT clock_timestamp() AS ts) c`, runID, testRepo, baseRef, string(state),
		enqueuedAgo.Seconds(), admittedAgo.Seconds(), settledAgo.Seconds())
}

// TestRecentLandingWaits_EnqueueToSettleNewestTwentyAccountScoped: the wait
// is settled_at − enqueued_at over the base's newest 20 MERGED entries in the
// caller's account, newest settle first. Every row's admitted_at differs from
// its enqueued_at, so an admit-to-settle basis reads different durations on
// every admitted row. Row 7 was never admitted and still counts. The 21st and
// oldest merged row carries a huge wait, so a missing limit shows. A newer
// ejected row, a newer merged row in a second account on the same base and a
// newer merged row on another base would each lead the list if the state,
// account or base predicate were gone.
func TestRecentLandingWaits_EnqueueToSettleNewestTwentyAccountScoped(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mine, other := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{mine, other} {
		f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "mq-"+id.String())
	}
	base := Base{AccountID: mine.String(), Repo: testRepo, BaseRef: "main"}
	if got, err := f.store.RecentLandingWaits(ctx, base, 20); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("RecentLandingWaits on an empty base = %v, %v; want an empty non-nil list", got, err)
	}
	r, o := f.run(), f.run()
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, mine, r)
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, other, o)

	const sec = time.Second
	var want []time.Duration
	for i := range 21 { // i = 0 is the newest settle
		settled := time.Duration(10+100*i) * sec
		wait := time.Duration(600+37*i) * sec
		if i == 20 {
			wait = 1_000_000 * sec // the oldest: beyond the limit
		}
		admitted := settled + time.Duration(13+i)*sec // admitted_at != enqueued_at on every row
		if i == 7 {
			admitted = 0 // never admitted: still waited from enqueue to landing
		}
		f.seedLandingWait(r, "main", StateMerged, settled+wait, admitted, settled)
		if i < 20 {
			want = append(want, wait)
		}
	}
	f.seedLandingWait(r, "main", StateEjected, 50*sec, 20*sec, 5*sec)   // not merged
	f.seedLandingWait(r, "release", StateMerged, 70*sec, 30*sec, 3*sec) // another base
	f.seedLandingWait(o, "main", StateMerged, 44*sec, 30*sec, 1*sec)    // other account, newest

	got, err := f.store.RecentLandingWaits(ctx, base, 20)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("RecentLandingWaits(mine, 20) = %v, %v; want %v", got, err, want)
	}
	if got, err := f.store.RecentLandingWaits(ctx, base, 2); err != nil || !slices.Equal(got, want[:2]) {
		t.Fatalf("RecentLandingWaits(mine, 2) = %v, %v; want %v", got, err, want[:2])
	}
	if got, err := f.store.RecentLandingWaits(ctx, Base{AccountID: other.String(), Repo: testRepo, BaseRef: "main"}, 20); err != nil || !slices.Equal(got, []time.Duration{43 * sec}) {
		t.Fatalf("RecentLandingWaits(other) = %v, %v; want [43s]", got, err)
	}
	if got, err := f.store.RecentLandingWaits(ctx, mainBase(), 20); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("RecentLandingWaits(untenanted) = %v, %v; want an empty non-nil list", got, err)
	}
	for name, call := range map[string]func() error{
		"limit 0":  func() error { _, err := f.store.RecentLandingWaits(ctx, base, 0); return err },
		"limit -1": func() error { _, err := f.store.RecentLandingWaits(ctx, base, -1); return err },
		"bad account": func() error {
			_, err := f.store.RecentLandingWaits(ctx, Base{AccountID: "x", Repo: testRepo, BaseRef: "main"}, 1)
			return err
		},
		"empty base": func() error { _, err := f.store.RecentLandingWaits(ctx, Base{Repo: testRepo}, 1); return err },
	} {
		if err := call(); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("RecentLandingWaits(%s) = %v, want ErrInvalidRequest", name, err)
		}
	}
}
