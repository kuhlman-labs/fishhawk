package mergequeue

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// ADR-152 D1-D2 base ownership (#4832): the read-only pre-check and the
// base-bound claim. Every ownership fixture is seeded BY CONSTRUCTION and
// every refusal re-reads committed state.

// baseOwnSeedEntry seeds runID's entry on baseRef in state, enqueued ago.
func (f *fixture) baseOwnSeedEntry(runID uuid.UUID, baseRef string, state State, ago time.Duration) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO merge_candidate_queue_entries (id, run_id, repo, base_ref, state, phase, enqueued_at, anchored_head_sha, admitted_at)
VALUES ($1::uuid, $2, $3, $4, $5::text, CASE WHEN $5::text = 'live' THEN 'verifying' END,
  clock_timestamp() - make_interval(secs => $6::float8), 'h-' || $1::text, CASE WHEN $5::text = 'live' THEN clock_timestamp() END)`,
		id, runID, testRepo, baseRef, string(state), ago.Seconds())
	return id
}

// baseOwnSeedOccupancy seeds runID's occupancy of baseRef (uncertain when
// set), with no claim.
func (f *fixture) baseOwnSeedOccupancy(runID uuid.UUID, baseRef string, uncertain bool) {
	f.t.Helper()
	f.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at, uncertain_at)
SELECT id, account_id, $2, $3, 'inline', 'occ-head', clock_timestamp(), CASE WHEN $4 THEN clock_timestamp() END FROM runs WHERE id = $1`,
		runID, testRepo, baseRef, uncertain)
}

// baseOwnSeedReservation seeds runID's unresolved landing reservation on
// base's train. Its entry sits on another base, so the reservation is the
// only leg standing on base.
func (f *fixture) baseOwnSeedReservation(runID uuid.UUID, base Base) {
	f.t.Helper()
	train := f.seedTrainRow(base)
	entry := f.baseOwnSeedEntry(runID, "side-"+runID.String(), StateHeld, time.Minute)
	cand := f.seedCandidate(train, entry, 1, "passed")
	f.exec(`INSERT INTO merge_queue_landing_reservations (account_id, train_id, candidate_id, entry_id, run_id, head_sha, candidate_sha, train_revision)
SELECT r.account_id, $1, $2, $3, $4, 'h', 'c', 0 FROM runs r WHERE r.id = $4`, train, cand, entry, runID)
}

func (f *fixture) baseOwnCount(table string, runID uuid.UUID) int {
	f.t.Helper()
	return f.countWhere(table, "run_id = $1", runID)
}

// baseOwnA2Intent records merge intent on entry id, as an intent-bearing
// enqueue does (ADR-152 Amendment A2 item 3 fixtures).
func (f *fixture) baseOwnA2Intent(id uuid.UUID) {
	f.exec(`UPDATE merge_candidate_queue_entries SET merge_intent_at = now(), merge_intent_sequence = 1 WHERE id = $1`, id)
}

func (f *fixture) baseOwnOccupancy(runID uuid.UUID) *Occupancy {
	f.t.Helper()
	o, err := scanOccupancy(f.pool.QueryRow(context.Background(), `SELECT `+occupancyCols+` FROM merge_base_occupancies WHERE run_id = $1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		f.t.Fatalf("read occupancy %s: %v", runID, err)
	}
	return &o
}

func (f *fixture) baseOwnSnapshot(runID uuid.UUID, baseRef string) OwnershipSnapshot {
	f.t.Helper()
	snap, err := f.store.BaseOwnership(context.Background(), OwnershipRequest{RunID: runID, BaseRef: baseRef})
	if err != nil {
		f.t.Fatalf("BaseOwnership(%s, %q): %v", runID, baseRef, err)
	}
	return snap
}

func baseOwnInline(runID uuid.UUID, baseRef string) ClaimRequest {
	return ClaimRequest{RunID: runID, Path: DispatchPathInline, HeadSHA: "head-" + runID.String(), BaseRef: baseRef, RequireBaseFree: true}
}

// TestBaseOwnOwned_Legs (T0a): one store snapshot per ownership leg, each
// fixture isolating its leg, and Owned() asserted per row.
func TestBaseOwnOwned_Legs(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fixture, me uuid.UUID) string // returns the requested base
		want  bool
	}{
		{"free base", func(f *fixture, me uuid.UUID) string { return "main" }, false},
		{"other live", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute)
			return "main"
		}, true},
		{"other held", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedEntry(f.run(), "main", StateHeld, time.Minute)
			return "main"
		}, true},
		{"other yielded held only", func(f *fixture, me uuid.UUID) string {
			f.markYielded(f.baseOwnSeedEntry(f.run(), "main", StateHeld, time.Minute), "approval_wait", time.Second)
			return "main"
		}, true},
		{"other occupancy with no claim", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedOccupancy(f.run(), "main", false)
			return "main"
		}, true},
		{"other unresolved landing reservation", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedReservation(f.run(), mainBase())
			return "main"
		}, true},
		{"own claim beats other live", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute)
			f.exec(`INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha) VALUES ($1, 'dispatch_failed', 'inline', 'h')`, me)
			return "main"
		}, false},
		// ADR-152 Amendment A2 item 3: only an intent-bearing own entry is
		// excluded; an own entry without intent owns the base against the run.
		{"own live entry without intent (A2 item 3)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedEntry(me, "main", StateLive, time.Minute)
			return "main"
		}, true},
		{"own held entry without intent (A2 item 3)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedEntry(me, "main", StateHeld, time.Minute)
			return "main"
		}, true},
		{"own live entry with intent, nothing else (A2 item 3)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnA2Intent(f.baseOwnSeedEntry(me, "main", StateLive, time.Minute))
			return "main"
		}, false},
		{"own held entry with intent, nothing else (A2 item 3)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnA2Intent(f.baseOwnSeedEntry(me, "main", StateHeld, time.Minute))
			return "main"
		}, false},
		{"own live entry with intent still owned by another run's held entry (A2 item 3)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnA2Intent(f.baseOwnSeedEntry(me, "main", StateLive, time.Minute))
			f.baseOwnSeedEntry(f.run(), "main", StateHeld, time.Second)
			return "main"
		}, true},
		{"own live on another base while another run owns this one (R5)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedEntry(me, "release", StateLive, time.Minute)
			f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute)
			return "main"
		}, true},
		// ADR-152 Amendment A2 item 2: an occupant re-claims inline only on an
		// otherwise empty base; another run's held entry (yielded included)
		// owns the base against it, so it enqueues instead.
		{"occupant does not re-claim past another run's held entry (A2 item 2)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedOccupancy(me, "main", true)
			f.baseOwnSeedEntry(f.run(), "main", StateHeld, time.Minute)
			return "main"
		}, true},
		{"occupant does not re-claim past another run's yielded entry (A2 item 2)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedOccupancy(me, "main", true)
			f.markYielded(f.baseOwnSeedEntry(f.run(), "main", StateHeld, time.Minute), "approval_wait", time.Second)
			return "main"
		}, true},
		{"occupant re-claims on an otherwise empty base (A2 item 2)", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedOccupancy(me, "main", true)
			return "main"
		}, false},
		{"occupant behind another live entry", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedOccupancy(me, "main", true)
			f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute)
			return "main"
		}, true},
		{"another account's live entry on the same repo and base", func(f *fixture, me uuid.UUID) string {
			acct := uuid.New()
			f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "mq-"+acct.String())
			other := f.run()
			f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, other)
			f.baseOwnSeedEntry(other, "main", StateLive, time.Minute)
			return "main"
		}, false},
		{"empty base reads every base", func(f *fixture, me uuid.UUID) string {
			f.baseOwnSeedEntry(f.run(), "release", StateLive, time.Minute)
			return ""
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			me := f.run()
			base := tc.setup(f, me)
			snap := f.baseOwnSnapshot(me, base)
			if got := snap.Owned(); got != tc.want {
				t.Fatalf("Owned() = %v, want %v; snapshot %+v", got, tc.want, snap)
			}
		})
	}
}

// TestBaseOwnBaseOwnership_WritesNothing (T0b): the pre-check commits no row
// anywhere it reads, owned or not.
func TestBaseOwnBaseOwnership_WritesNothing(t *testing.T) {
	f := newFixture(t)
	me, other := f.run(), f.run()
	f.baseOwnSeedEntry(other, "main", StateLive, time.Minute)
	f.baseOwnSeedOccupancy(f.run(), "main", true)
	counts := func() [3]int {
		return [3]int{f.countWhere("merge_dispatch_claims", "true"), f.countWhere("merge_base_occupancies", "true"),
			f.countWhere("merge_candidate_queue_entries", "true")}
	}
	before := counts()
	for _, base := range []string{"main", ""} {
		if snap := f.baseOwnSnapshot(me, base); !snap.Owned() || len(snap.OtherLive) != 1 || snap.OtherLive[0] != other {
			t.Fatalf("BaseOwnership(%q) = %+v, want owned by %s", base, snap, other)
		}
	}
	if after := counts(); after != before {
		t.Fatalf("row counts after the pre-check = %v, want unchanged %v", after, before)
	}
}

// TestBaseOwnClaimAt_RefusesWhenBaseOwned (T0c): each owner shape refuses a
// RequireBaseFree claim with *BaseOwnedError, and NO claim and NO occupancy
// commit.
func TestBaseOwnClaimAt_RefusesWhenBaseOwned(t *testing.T) {
	shapes := map[string]func(f *fixture){
		"live":        func(f *fixture) { f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute) },
		"held":        func(f *fixture) { f.baseOwnSeedEntry(f.run(), "main", StateHeld, time.Minute) },
		"occupancy":   func(f *fixture) { f.baseOwnSeedOccupancy(f.run(), "main", false) },
		"reservation": func(f *fixture) { f.baseOwnSeedReservation(f.run(), mainBase()) },
	}
	for name, setup := range shapes {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			me := f.run()
			setup(f)
			_, err := f.store.ClaimMergeDispatchAt(context.Background(), baseOwnInline(me, "main"))
			var owned *BaseOwnedError
			if !errors.Is(err, ErrBaseOwned) || !errors.As(err, &owned) || !owned.Snapshot.Owned() {
				t.Fatalf("ClaimMergeDispatchAt = %v, want *BaseOwnedError", err)
			}
			if n, o := f.baseOwnCount("merge_dispatch_claims", me), f.baseOwnOccupancy(me); n != 0 || o != nil {
				t.Fatalf("after the refusal: %d claims, occupancy %+v; want none", n, o)
			}
		})
	}
}

// TestBaseOwnClaimAt_OccupantExemption (T0d, ADR-152 Amendment A2 item 2):
// an occupant with no standing claim re-claims inline ONLY on an otherwise
// empty base; another run's held (or live) entry owns the base against it,
// and a re-claim writes nothing. CF: rule 6's occupant exemption restored
// (OtherHeld owned only when OwnOccupancy is nil) → fixture 1 claims, RED.
func TestBaseOwnClaimAt_OccupantExemption(t *testing.T) {
	ctx := context.Background()
	t.Run("fixture 1: held entry refuses the re-claim (A2 item 2)", func(t *testing.T) {
		f := newFixture(t)
		a := f.run()
		c, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main"))
		if err != nil {
			t.Fatalf("first claim: %v", err)
		}
		if err := f.store.ReleaseMergeDispatch(ctx, c); err != nil {
			t.Fatalf("release: %v", err)
		}
		other := f.run()
		f.baseOwnSeedEntry(other, "main", StateHeld, time.Minute)
		_, err = f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main"))
		var owned *BaseOwnedError
		if !errors.As(err, &owned) || !slices.Equal(owned.Snapshot.OtherHeld, []uuid.UUID{other}) {
			t.Fatalf("occupant re-claim past a held entry = %v, want *BaseOwnedError naming the held run", err)
		}
		if n := f.baseOwnCount("merge_dispatch_claims", a); n != 0 {
			t.Fatalf("claims = %d, want 0", n)
		}
	})
	t.Run("fixture 1b: otherwise empty base admits the re-claim (A2 item 2)", func(t *testing.T) {
		f := newFixture(t)
		a := f.run()
		c, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main"))
		if err != nil {
			t.Fatalf("first claim: %v", err)
		}
		if err := f.store.ReleaseMergeDispatch(ctx, c); err != nil {
			t.Fatalf("release: %v", err)
		}
		if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main")); err != nil {
			t.Fatalf("occupant re-claim on an empty base = %v, want claimed", err)
		}
		if n := f.baseOwnCount("merge_dispatch_claims", a); n != 1 {
			t.Fatalf("claims = %d, want 1", n)
		}
	})
	t.Run("fixture 2: live", func(t *testing.T) {
		f := newFixture(t)
		a := f.run()
		f.baseOwnSeedOccupancy(a, "main", false)
		f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute)
		if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(a, "main")); !errors.Is(err, ErrBaseOwned) {
			t.Fatalf("occupant re-claim behind a live entry = %v, want ErrBaseOwned", err)
		}
		if n := f.baseOwnCount("merge_dispatch_claims", a); n != 0 {
			t.Fatalf("claims = %d, want 0", n)
		}
	})
}

// TestBaseOwnClaimAt_QueueEntryMustBeLive (T0e, Q1).
func TestBaseOwnClaimAt_QueueEntryMustBeLive(t *testing.T) {
	ctx := context.Background()
	queue := func(runID, entry uuid.UUID, epoch int64) ClaimRequest {
		return ClaimRequest{RunID: runID, Path: DispatchPathQueue, HeadSHA: "h", BaseRef: "main", QueueEntry: &QueueEntryRef{ID: entry, Epoch: epoch}}
	}
	cases := []struct {
		name  string
		setup func(f *fixture, me uuid.UUID) ClaimRequest
	}{
		{"entry settled", func(f *fixture, me uuid.UUID) ClaimRequest {
			id := f.baseOwnSeedEntry(me, "main", StateLive, time.Minute)
			f.exec(`UPDATE merge_candidate_queue_entries SET state = 'merged', phase = NULL, settled_at = clock_timestamp() WHERE id = $1`, id)
			return queue(me, id, 0)
		}},
		{"stale epoch", func(f *fixture, me uuid.UUID) ClaimRequest {
			id := f.baseOwnSeedEntry(me, "main", StateLive, time.Minute)
			f.exec(`UPDATE merge_candidate_queue_entries SET admission_epoch = 3 WHERE id = $1`, id)
			return queue(me, id, 2)
		}},
		{"another entry live", func(f *fixture, me uuid.UUID) ClaimRequest {
			id := f.baseOwnSeedEntry(me, "main", StateHeld, time.Minute)
			f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute)
			return queue(me, id, 0)
		}},
		{"live entry of another run named", func(f *fixture, me uuid.UUID) ClaimRequest {
			return queue(me, f.baseOwnSeedEntry(f.run(), "main", StateLive, time.Minute), 0)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			me := f.run()
			req := tc.setup(f, me)
			if _, err := f.store.ClaimMergeDispatchAt(ctx, req); !errors.Is(err, ErrClaimEntryNotLive) {
				t.Fatalf("ClaimMergeDispatchAt = %v, want ErrClaimEntryNotLive", err)
			}
			if n, o := f.baseOwnCount("merge_dispatch_claims", me), f.baseOwnOccupancy(me); n != 0 || o != nil {
				t.Fatalf("after the refusal: %d claims, occupancy %+v; want none", n, o)
			}
		})
	}
	t.Run("matching live entry at its epoch", func(t *testing.T) {
		f := newFixture(t)
		me := f.run()
		id := f.baseOwnSeedEntry(me, "main", StateLive, time.Minute)
		f.exec(`UPDATE merge_candidate_queue_entries SET admission_epoch = 4 WHERE id = $1`, id)
		c, err := f.store.ClaimMergeDispatchAt(ctx, queue(me, id, 4))
		if err != nil || c.Path != DispatchPathQueue {
			t.Fatalf("ClaimMergeDispatchAt = %+v, %v; want a queue claim", c, err)
		}
		if o := f.baseOwnOccupancy(me); o == nil || o.BaseRef != "main" || o.Path != DispatchPathQueue {
			t.Fatalf("occupancy = %+v, want main/queue", o)
		}
	})
}

// TestBaseOwnClaimAt_Validation (T0f, P6 qq): every validation arm refuses
// with ErrInvalidRequest before any SQL, writing nothing.
func TestBaseOwnClaimAt_Validation(t *testing.T) {
	f := newFixture(t)
	me := f.run()
	cases := map[string]ClaimRequest{
		"nil QueueEntry on path queue": {RunID: me, Path: DispatchPathQueue, HeadSHA: "h", BaseRef: "main"},
		"nil run":                      {Path: DispatchPathInline, HeadSHA: "h", BaseRef: "main"},
		"empty head":                   {RunID: me, Path: DispatchPathInline, BaseRef: "main"},
		"unknown path":                 {RunID: me, Path: "auto_merge_stage", HeadSHA: "h", BaseRef: "main"},
		"queue path with empty base":   {RunID: me, Path: DispatchPathQueue, HeadSHA: "h", QueueEntry: &QueueEntryRef{ID: uuid.New()}},
	}
	for name, req := range cases {
		if _, err := f.store.ClaimMergeDispatchAt(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	if _, err := f.store.BaseOwnership(context.Background(), OwnershipRequest{}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("BaseOwnership(nil run) = %v, want ErrInvalidRequest", err)
	}
	if n := f.countWhere("merge_dispatch_claims", "true") + f.countWhere("merge_base_occupancies", "true"); n != 0 {
		t.Fatalf("rows written by refused requests: %d", n)
	}
}

// TestBaseOwnClaimAt_ExistingClaim (T0g): a standing claim in either state
// answers ErrAlreadyDispatched with that claim, and nothing else is written.
func TestBaseOwnClaimAt_ExistingClaim(t *testing.T) {
	for _, state := range []string{"dispatched", "dispatch_failed"} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			me := f.run()
			f.exec(`INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha) VALUES ($1, $2, 'delegated', 'old')`, me, state)
			c, err := f.store.ClaimMergeDispatchAt(context.Background(), baseOwnInline(me, "main"))
			if !errors.Is(err, ErrAlreadyDispatched) || c.RunID != me || string(c.State) != state || c.HeadSHA != "old" {
				t.Fatalf("ClaimMergeDispatchAt = %+v, %v; want the existing %s claim", c, err, state)
			}
			if o := f.baseOwnOccupancy(me); o != nil {
				t.Fatalf("occupancy = %+v, want none", o)
			}
		})
	}
}

// TestBaseOwnClaimAt_WritesOccupancyAtomically (T0h): the claim and the
// occupancy commit together, the account comes from runs (tenanted and
// untenanted), and occupied_since survives a re-arm DELETE plus re-claim.
func TestBaseOwnClaimAt_WritesOccupancyAtomically(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "mq-"+acct.String())
	tenanted, untenanted := f.run(), f.run()
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, tenanted)
	for runID, wantAcct := range map[uuid.UUID]string{tenanted: acct.String(), untenanted: ""} {
		c, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(runID, "main"))
		if err != nil {
			t.Fatalf("claim %s: %v", runID, err)
		}
		o := f.baseOwnOccupancy(runID)
		if o == nil || o.AccountID != wantAcct || o.Repo != testRepo || o.BaseRef != "main" || o.HeadSHA != c.HeadSHA ||
			!o.ClaimedAt.Equal(c.ClaimedAt) || o.UncertainAt != nil {
			t.Fatalf("occupancy of %s = %+v, want account %q on main at the claim", runID, o, wantAcct)
		}
	}
	first := f.baseOwnOccupancy(untenanted).OccupiedSince
	f.exec(`DELETE FROM merge_dispatch_claims WHERE run_id = $1`, untenanted) // the operator re-arm
	if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(untenanted, "main")); err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if got := f.baseOwnOccupancy(untenanted).OccupiedSince; !got.Equal(first) {
		t.Fatalf("occupied_since after re-claim = %v, want kept %v", got, first)
	}
	// A certain occupancy that moves base restarts its clock.
	f.exec(`DELETE FROM merge_dispatch_claims WHERE run_id = $1`, untenanted)
	if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(untenanted, "release")); err != nil {
		t.Fatalf("claim on another base: %v", err)
	}
	if o := f.baseOwnOccupancy(untenanted); o.BaseRef != "release" || !o.OccupiedSince.After(first) {
		t.Fatalf("moved certain occupancy = %+v, want release with a later occupied_since", o)
	}
	// A base-less claim with no uncertain occupancy writes no occupancy.
	legacy := f.run()
	if _, err := f.store.ClaimMergeDispatchAt(ctx, ClaimRequest{RunID: legacy, Path: DispatchPathDelegated, HeadSHA: "h"}); err != nil {
		t.Fatalf("base-less claim: %v", err)
	}
	if n, o := f.baseOwnCount("merge_dispatch_claims", legacy), f.baseOwnOccupancy(legacy); n != 1 || o != nil {
		t.Fatalf("base-less claim: %d claims, occupancy %+v; want 1 and none", n, o)
	}
}

// TestBaseOwnClaimAt_UncertainOccupancyNeverMoves (T0i, P5): after a re-arm,
// a claim on another base, another repo or no base rolls back entirely.
func TestBaseOwnClaimAt_UncertainOccupancyNeverMoves(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(f *fixture, me uuid.UUID) ClaimRequest{
		"another base": func(f *fixture, me uuid.UUID) ClaimRequest { return baseOwnInline(me, "release") },
		"another repo": func(f *fixture, me uuid.UUID) ClaimRequest {
			f.exec(`UPDATE runs SET repo = 'kuhlman-labs/other' WHERE id = $1`, me)
			return baseOwnInline(me, "main")
		},
		"no base": func(f *fixture, me uuid.UUID) ClaimRequest {
			return ClaimRequest{RunID: me, Path: DispatchPathInline, HeadSHA: "h"}
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			me := f.run()
			if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(me, "main")); err != nil {
				t.Fatalf("first claim: %v", err)
			}
			f.exec(`UPDATE merge_base_occupancies SET uncertain_at = clock_timestamp() WHERE run_id = $1`, me)
			f.exec(`DELETE FROM merge_dispatch_claims WHERE run_id = $1`, me) // the operator re-arm
			req := mk(f, me)
			req.RequireBaseFree = false
			_, err := f.store.ClaimMergeDispatchAt(ctx, req)
			var mm *OccupancyBaseMismatchError
			if !errors.Is(err, ErrOccupancyBaseMismatch) || !errors.As(err, &mm) || mm.Occupied == nil ||
				mm.Occupied.Repo != testRepo || mm.Occupied.BaseRef != "main" || mm.ClaimBaseRef != req.BaseRef {
				t.Fatalf("ClaimMergeDispatchAt = %v (%+v), want *OccupancyBaseMismatchError naming the occupancy on main", err, mm)
			}
			o := f.baseOwnOccupancy(me)
			if n := f.baseOwnCount("merge_dispatch_claims", me); n != 0 || o == nil || o.Repo != testRepo || o.BaseRef != "main" || o.UncertainAt == nil {
				t.Fatalf("after the refusal: %d claims, occupancy %+v; want no claim and the uncertain occupancy on main", n, o)
			}
		})
	}
	t.Run("same base keeps uncertain_at", func(t *testing.T) {
		f := newFixture(t)
		me := f.run()
		if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(me, "main")); err != nil {
			t.Fatalf("first claim: %v", err)
		}
		f.exec(`UPDATE merge_base_occupancies SET uncertain_at = clock_timestamp() WHERE run_id = $1`, me)
		f.exec(`DELETE FROM merge_dispatch_claims WHERE run_id = $1`, me)
		if _, err := f.store.ClaimMergeDispatchAt(ctx, baseOwnInline(me, "main")); err != nil {
			t.Fatalf("re-claim on the same base: %v", err)
		}
		if o := f.baseOwnOccupancy(me); o == nil || o.UncertainAt == nil {
			t.Fatalf("occupancy = %+v, want uncertain_at kept", o)
		}
	})
}

// TestBaseOwnClaimAt_BaseLockSerializesEnqueue (T0j, ADR-152 D2) observes
// Enqueue waiting on the same base lock while the claim is parked after its
// ownership read. pg_advisory_xact_lock is transaction-scoped, so the
// successful claim holds it until commit. Goroutine scheduling after each
// call returns can reverse the order of the result notifications.
func TestBaseOwnClaimAt_BaseLockSerializesEnqueue(t *testing.T) {
	f := newFixture(t)
	me, other := f.run(), f.run()
	req := baseOwnInline(me, "main")
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
	parked, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unpark := func() { releaseOnce.Do(func() { close(release) }) }
	afterOwnershipReadHook = func() {
		close(parked)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}

	claimStopped := make(chan struct{})
	var enqStopped chan struct{}
	t.Cleanup(func() {
		unpark()
		cancel()
		cleanupCtx, stopCleanup := context.WithTimeout(context.Background(), timescale.D(5*time.Second))
		defer stopCleanup()
		join := func(name string, stopped <-chan struct{}) bool {
			select {
			case <-stopped:
				return true
			case <-cleanupCtx.Done():
				t.Errorf("cleanup: join %s worker: %v", name, cleanupCtx.Err())
				return false
			}
		}
		if join("claim", claimStopped) {
			afterOwnershipReadHook = nil
		}
		if enqStopped != nil {
			join("enqueue", enqStopped)
		}
	})

	type claimResult struct {
		value DispatchClaim
		err   error
	}
	claimDone := make(chan claimResult, 1)
	go func() {
		defer close(claimStopped)
		value, err := f.store.ClaimMergeDispatchAt(ctx, req)
		claimDone <- claimResult{value, err}
	}()
	select {
	case <-parked:
	case result := <-claimDone:
		t.Fatalf("park claim: ClaimMergeDispatchAt returned (%+v, %v) before the hook", result.value, result.err)
	case <-ctx.Done():
		t.Fatalf("park claim: %v", ctx.Err())
	}

	type enqueueResult struct {
		value EnqueueResult
		err   error
	}
	enqDone := make(chan enqueueResult, 1)
	enqStopped = make(chan struct{})
	go func() {
		defer close(enqStopped)
		value, err := f.store.Enqueue(ctx, EnqueueRequest{RunID: other, BaseRef: req.BaseRef, HeadSHA: "h2", BaseSHA: "b2"})
		enqDone <- enqueueResult{value, err}
	}()

	key := uint64(lockKey("", testRepo, req.BaseRef))
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	var holder, waiter int32
	for {
		// The claim and Enqueue are the only contenders for this key in the fixture database.
		var observedHolder, observedWaiter int32
		err := f.pool.QueryRow(ctx, `SELECT COALESCE(max(pid) FILTER (WHERE granted), 0),
       COALESCE(max(pid) FILTER (WHERE NOT granted), 0)
FROM pg_locks
WHERE database = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND locktype = 'advisory' AND mode = 'ExclusiveLock' AND objsubid = 1
  AND classid = $1::bigint::oid AND objid = $2::bigint::oid`,
			int64(key>>32), int64(key&0xffffffff)).Scan(&observedHolder, &observedWaiter)
		if err != nil {
			t.Fatalf("observe base lock: query pg_locks: %v (last holder PID %d, waiter PID %d)", err, holder, waiter)
		}
		holder, waiter = observedHolder, observedWaiter
		if holder != 0 && waiter != 0 && holder != waiter {
			break
		}
		select {
		case result := <-enqDone:
			t.Fatalf("observe base lock: Enqueue returned (%+v, %v) while the claim was parked (holder PID %d, waiter PID %d)",
				result.value, result.err, holder, waiter)
		case <-ctx.Done():
			t.Fatalf("observe base lock: no distinct holder and waiter (holder PID %d, waiter PID %d): %v", holder, waiter, ctx.Err())
		case <-poll.C:
		}
	}
	unpark()

	var claim claimResult
	var enq enqueueResult
	claimPending, enqPending := claimDone, enqDone
	for range 2 {
		select {
		case claim = <-claimPending:
			claimPending = nil
		case enq = <-enqPending:
			enqPending = nil
		case <-ctx.Done():
			t.Fatalf("collect results after releasing claim (holder PID %d, waiter PID %d): %v", holder, waiter, ctx.Err())
		}
	}
	if c := claim.value; claim.err != nil || c.RunID != me || c.State != DispatchDispatched || c.Path != req.Path || c.HeadSHA != req.HeadSHA {
		t.Errorf("ClaimMergeDispatchAt = (%+v, %v), want dispatched %s at %s for %s", c, claim.err, req.Path, req.HeadSHA, me)
	}
	if e := enq.value.Entry; enq.err != nil || enq.value.Outcome != EnqueueInserted ||
		e.RunID != other || e.State != StateHeld || e.AccountID != "" || e.Repo != testRepo || e.BaseRef != req.BaseRef {
		t.Errorf("Enqueue = (%+v, %v), want inserted held entry for %s on %s/%s", enq.value, enq.err, other, testRepo, req.BaseRef)
	}

	snap, err := f.store.BaseOwnership(ctx, OwnershipRequest{RunID: me, BaseRef: req.BaseRef})
	if err != nil {
		t.Fatalf("read committed base ownership: %v", err)
	}
	if c := snap.OwnClaim; c == nil || c.RunID != me || c.State != DispatchDispatched || c.Path != req.Path || c.HeadSHA != req.HeadSHA {
		t.Errorf("committed OwnClaim = %+v, want dispatched %s at %s for %s", c, req.Path, req.HeadSHA, me)
	}
	if o := snap.OwnOccupancy; o == nil || o.RunID != me || o.AccountID != "" || o.Repo != testRepo ||
		o.BaseRef != req.BaseRef || o.Path != req.Path || o.HeadSHA != req.HeadSHA {
		t.Errorf("committed OwnOccupancy = %+v, want %s at %s for %s on %s/%s", o, req.Path, req.HeadSHA, me, testRepo, req.BaseRef)
	}
	if !slices.Equal(snap.OtherHeld, []uuid.UUID{other}) {
		t.Errorf("committed OtherHeld = %v, want [%s]", snap.OtherHeld, other)
	}
}

// baseOwnFailAtTx delegates to a real transaction and fails only the n-th
// Exec/QueryRow (1-based) with err, so every later arm is reachable.
type baseOwnFailAtTx struct {
	pgx.Tx
	failAt int
	n      *int
	err    error
}

func (tx baseOwnFailAtTx) hit() bool { *tx.n++; return *tx.n == tx.failAt }

func (tx baseOwnFailAtTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if tx.hit() {
		return pgconn.CommandTag{}, tx.err
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx baseOwnFailAtTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if tx.hit() {
		return failingRow{err: tx.err}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

// baseOwnInTx runs fn on a real transaction that is always rolled back.
func (f *fixture) baseOwnInTx(fn func(tx pgx.Tx)) {
	f.t.Helper()
	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		f.t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	fn(tx)
}

// TestBaseOwnStoreA_ErrorArms (T0k): every fail-closed return in
// store_ownership.go and store_ownership_claim.go, each by its own identity.
func TestBaseOwnStoreA_ErrorArms(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	f := newFixture(t)
	me := f.run()
	sc := runScope{runID: me, repo: testRepo}
	wantWrap := func(t *testing.T, name string, err error, prefix string) {
		t.Helper()
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), prefix) {
			t.Errorf("%s: err = %v, want boom wrapped with %q", name, err, prefix)
		}
	}

	// (b) no-row arms.
	if _, err := runScopeTx(ctx, failingTx{err: pgx.ErrNoRows}, me); !errors.Is(err, ErrNotFound) {
		t.Errorf("runScopeTx no row = %v, want ErrNotFound", err)
	}
	if err := confirmLiveEntryTx(ctx, failingTx{err: pgx.ErrNoRows}, sc, "main", QueueEntryRef{ID: uuid.New()}); !errors.Is(err, ErrClaimEntryNotLive) {
		t.Errorf("confirmLiveEntryTx no row = %v, want ErrClaimEntryNotLive", err)
	}
	if err := occupyTx(ctx, failingTx{err: pgx.ErrNoRows}, sc, baseOwnInline(me, "main"), DispatchClaim{}); !errors.Is(err, ErrOccupancyBaseMismatch) {
		t.Errorf("occupyTx no row = %v, want ErrOccupancyBaseMismatch", err)
	}

	// (c) database-error wraps, first statement of each helper.
	ftx := failingTx{err: boom}
	_, err := runScopeTx(ctx, ftx, me)
	wantWrap(t, "runScopeTx", err, "mergequeue: read run scope:")
	_, _, err = ownClaimTx(ctx, ftx, me)
	wantWrap(t, "ownClaimTx", err, "mergequeue: read own dispatch claim:")
	_, err = occupancyTx(ctx, ftx, me)
	wantWrap(t, "occupancyTx", err, "mergequeue: read own occupancy:")
	_, _, _, err = ownEntryTx(ctx, ftx, sc, "main")
	wantWrap(t, "ownEntryTx", err, "mergequeue: read own entry:")
	_, _, _, err = otherEntriesTx(ctx, ftx, sc, "main")
	wantWrap(t, "otherEntriesTx", err, "mergequeue: read other entries:")
	_, err = otherOccupanciesTx(ctx, ftx, sc, "main")
	wantWrap(t, "otherOccupanciesTx", err, "mergequeue: read other occupancies:")
	_, err = otherReservationsTx(ctx, ftx, sc, "main")
	wantWrap(t, "otherReservationsTx", err, "mergequeue: read other landing reservations:")
	err = confirmLiveEntryTx(ctx, ftx, sc, "main", QueueEntryRef{})
	wantWrap(t, "confirmLiveEntryTx", err, "mergequeue: read base live entry:")
	_, err = insertClaimTx(ctx, ftx, baseOwnInline(me, "main"))
	wantWrap(t, "insertClaimTx", err, "mergequeue: claim merge dispatch at base:")
	err = occupyTx(ctx, ftx, sc, baseOwnInline(me, "main"), DispatchClaim{})
	wantWrap(t, "occupyTx", err, "mergequeue: occupy base:")

	// (d) every later statement of snapshotTx (6 reads) and claimAtTx.
	for n := 1; n <= 6; n++ {
		f.baseOwnInTx(func(tx pgx.Tx) {
			count := 0
			_, err := snapshotTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: n, n: &count, err: boom}, sc, "main")
			if !errors.Is(err, boom) {
				t.Errorf("snapshotTx failing statement %d = %v, want boom", n, err)
			}
		})
	}
	// claimAtTx inline with RequireBaseFree: scope, lock, own claim, then the
	// 6 snapshot reads, insert, occupy = 11 statements.
	for n := 1; n <= 11; n++ {
		f.baseOwnInTx(func(tx pgx.Tx) {
			count := 0
			_, err := claimAtTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: n, n: &count, err: boom}, baseOwnInline(me, "main"))
			if !errors.Is(err, boom) {
				t.Errorf("claimAtTx failing statement %d = %v, want boom", n, err)
			}
		})
	}
	// Queue path: scope, lock, own claim, live-entry read; base-less: scope,
	// own claim, occupancy read.
	queueReq := ClaimRequest{RunID: me, Path: DispatchPathQueue, HeadSHA: "h", BaseRef: "main", QueueEntry: &QueueEntryRef{ID: uuid.New()}}
	baseless := ClaimRequest{RunID: me, Path: DispatchPathInline, HeadSHA: "h"}
	for _, tc := range []struct {
		name string
		req  ClaimRequest
		n    int
	}{{"queue live-entry read", queueReq, 4}, {"base-less occupancy read", baseless, 3}} {
		f.baseOwnInTx(func(tx pgx.Tx) {
			count := 0
			_, err := claimAtTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: tc.n, n: &count, err: boom}, tc.req)
			if !errors.Is(err, boom) {
				t.Errorf("claimAtTx %s = %v, want boom", tc.name, err)
			}
		})
	}
	// BaseOwnership's base lock is its second statement; claimAtTx's
	// unknown run is ErrNotFound.
	f.baseOwnInTx(func(tx pgx.Tx) {
		count := 0
		if _, err := claimAtTx(ctx, baseOwnFailAtTx{Tx: tx, failAt: 99, n: &count}, baseOwnInline(uuid.New(), "main")); !errors.Is(err, ErrNotFound) {
			t.Errorf("claimAtTx unknown run = %v, want ErrNotFound", err)
		}
	})
	if _, err := f.store.BaseOwnership(ctx, OwnershipRequest{RunID: uuid.New(), BaseRef: "main"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("BaseOwnership unknown run = %v, want ErrNotFound", err)
	}

	// 23505 and 23503 on the insert, raced in through the hook.
	t.Run("23505 concurrent claim", func(t *testing.T) {
		racer := f.run()
		afterOwnershipReadHook = func() {
			f.exec(`INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha) VALUES ($1, 'dispatched', 'delegated', 'x')`, racer)
		}
		t.Cleanup(func() { afterOwnershipReadHook = nil })
		c, err := f.store.ClaimMergeDispatchAt(ctx, ClaimRequest{RunID: racer, Path: DispatchPathDelegated, HeadSHA: "h"})
		if !errors.Is(err, ErrAlreadyDispatched) || c.State != DispatchUnknown {
			t.Fatalf("raced claim = %+v, %v; want ErrAlreadyDispatched with unknown fields", c, err)
		}
	})
	t.Run("23503 run deleted", func(t *testing.T) {
		gone := f.run()
		afterOwnershipReadHook = func() { f.exec(`DELETE FROM runs WHERE id = $1`, gone) }
		t.Cleanup(func() { afterOwnershipReadHook = nil })
		if _, err := f.store.ClaimMergeDispatchAt(ctx, ClaimRequest{RunID: gone, Path: DispatchPathDelegated, HeadSHA: "h"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("claim for a deleted run = %v, want ErrNotFound", err)
		}
	})

	// (e) cancelled context per public method.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.store.BaseOwnership(cctx, OwnershipRequest{RunID: me, BaseRef: "main"}); !errors.Is(err, context.Canceled) {
		t.Errorf("BaseOwnership canceled = %v, want context.Canceled", err)
	}
	if _, err := f.store.ClaimMergeDispatchAt(cctx, baseOwnInline(me, "main")); !errors.Is(err, context.Canceled) {
		t.Errorf("ClaimMergeDispatchAt canceled = %v, want context.Canceled", err)
	}
	if n := f.baseOwnCount("merge_dispatch_claims", me); n != 0 {
		t.Fatalf("claims after the error arms = %d, want 0", n)
	}
}

// TestBaseOwnBaseOwnedError: the typed refusal names its counts and matches
// ErrBaseOwned only.
func TestBaseOwnBaseOwnedError(t *testing.T) {
	err := error(&BaseOwnedError{Snapshot: OwnershipSnapshot{Repo: "o/r", BaseRef: "main", OtherLive: []uuid.UUID{uuid.New()}}})
	if !errors.Is(err, ErrBaseOwned) || errors.Is(err, ErrAlreadyDispatched) || !strings.Contains(err.Error(), "o/r main (live 1, held 0") {
		t.Fatalf("BaseOwnedError = %q", err)
	}
}

// TestOwnership_WindowInEffectOwnsBase: an operator merge window IN EFFECT
// owns the base against every run (ADR-156 D5) after the own-claim leg; a
// waiting window owns nothing.
func TestOwnership_WindowInEffectOwnsBase(t *testing.T) {
	id := uuid.New()
	if !(OwnershipSnapshot{MergeWindowInEffect: &id}).Owned() {
		t.Fatal("Owned() with an in-effect window = false, want true")
	}
	if (OwnershipSnapshot{MergeWindowInEffect: &id, OwnClaim: &DispatchClaim{}}).Owned() {
		t.Fatal("Owned() with the run's own claim = true, want false (the claim answers first)")
	}
	f := newFixture(t)
	runID := f.run()
	w := f.openWindow(mainBase(), 1)
	if snap := f.baseOwnSnapshot(runID, "main"); snap.MergeWindowInEffect != nil || snap.Owned() {
		t.Fatalf("snapshot under a waiting window = %+v, want not owned", snap)
	}
	f.exec(`UPDATE merge_windows SET effective_at = clock_timestamp() WHERE id = $1`, w.ID)
	snap := f.baseOwnSnapshot(runID, "main")
	if snap.MergeWindowInEffect == nil || *snap.MergeWindowInEffect != w.ID || !snap.Owned() {
		t.Fatalf("snapshot under an in-effect window = %+v, want owned by %s", snap, w.ID)
	}
	if !strings.Contains((&BaseOwnedError{Snapshot: snap}).Error(), w.ID.String()) {
		t.Fatal("BaseOwnedError does not name the in-effect window")
	}
	if other := f.baseOwnSnapshot(runID, "release"); other.MergeWindowInEffect != nil {
		t.Fatalf("snapshot on another base = %+v, want no window", other)
	}
}
