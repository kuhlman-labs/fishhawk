package watchseat

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const (
	acctX = "6f1c2d3e-4a5b-4c6d-8e7f-90a1b2c3d4e5"
	acctY = "7a2d3e4f-5b6c-4d7e-9f80-a1b2c3d4e5f6"
	repoR = "kuhlman-labs/fishhawk"
)

func attachParams(account, repo string) AttachParams {
	return AttachParams{
		AccountID: account, Repository: repo, Grants: []string{},
		TokenID: uuid.NewString(), AttachedBy: "github:captain", CaptainSubject: "github:captain",
		CaptainSequence: 10, Unproven: true, ProofBasis: ProofBasisInterimCaptainCredential,
	}
}

var human = RetireParams{Reason: ReasonRetiredByHuman, By: "github:bob", Note: "end of watch"}

// exerciseRepository is the contract both repositories must meet; it runs
// against Postgres and against MemoryRepository.
func exerciseRepository(t *testing.T, repo Repository) {
	t.Helper()
	ctx := context.Background()

	// Non-default parameters round-trip.
	capUSD, delay := 12.5, 90
	p1 := attachParams(acctX, repoR)
	p1.Grants = []string{GrantVerificationJobs, GrantHoldDispatch, GrantAllStop, GrantMaintenanceWindow}
	p1.SpendCapUSD, p1.DelayThresholdMinutes = &capUSD, &delay
	s1, err := repo.Attach(ctx, p1)
	if err != nil {
		t.Fatalf("Attach #1: %v", err)
	}
	if s1.Generation != 1 || !s1.Live() || s1.TokenID != p1.TokenID || s1.Subject() != "watch/"+repoR {
		t.Fatalf("Attach #1 = %+v, want generation 1, live, its token", s1)
	}
	if !reflect.DeepEqual(s1.Grants, p1.Grants) || s1.SpendCapUSD == nil || *s1.SpendCapUSD != capUSD ||
		s1.DelayThresholdMinutes == nil || *s1.DelayThresholdMinutes != delay {
		t.Errorf("Attach #1 parameters = %v %v %v, want %v %v %v", s1.Grants, s1.SpendCapUSD, s1.DelayThresholdMinutes, p1.Grants, capUSD, delay)
	}
	if !s1.Unproven || s1.ProofBasis != ProofBasisInterimCaptainCredential || s1.CaptainSequence != 10 || s1.AttachedAt.IsZero() {
		t.Errorf("Attach #1 attach facts = %+v", s1)
	}
	got, err := repo.GetByToken(ctx, acctX, p1.TokenID)
	if err != nil || !reflect.DeepEqual(got, s1) {
		t.Errorf("GetByToken = %+v, %v; want %+v", got, err, s1)
	}
	if live, err := repo.GetLive(ctx, acctX, repoR); err != nil || live.ID != s1.ID {
		t.Errorf("GetLive = %+v, %v; want seat %s", live, err, s1.ID)
	}

	// A second live attach is ErrSeatExists and writes nothing.
	p2 := attachParams(acctX, repoR)
	if _, err := repo.Attach(ctx, p2); !errors.Is(err, ErrSeatExists) {
		t.Fatalf("second live Attach: err = %v, want ErrSeatExists", err)
	}
	if _, err := repo.GetByToken(ctx, acctX, p2.TokenID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetByToken(refused attach token) = %v, want ErrNotFound", err)
	}

	// An invalid attach is a typed error before any write.
	bad := attachParams(acctX, "other/repo")
	bad.Grants = []string{GrantMaintenanceWindow}
	var ge *GrantError
	if _, err := repo.Attach(ctx, bad); !errors.As(err, &ge) || !errors.Is(err, ErrGrantDependencyUnmet) {
		t.Errorf("Attach(maintenance_window alone) = %v, want a GrantError dependency refusal", err)
	}
	if _, err := repo.GetLive(ctx, acctX, "other/repo"); !errors.Is(err, ErrNotFound) {
		t.Errorf("refused attach wrote a seat: GetLive = %v", err)
	}
	if _, err := repo.Retire(ctx, acctX, s1.ID, RetireParams{Reason: "bored", By: "x"}); err == nil {
		t.Error("Retire with an unknown reason succeeded")
	}
	if _, err := repo.Retire(ctx, acctX, s1.ID, RetireParams{Reason: ReasonRetiredByHuman}); err == nil {
		t.Error("Retire without the retiring actor succeeded")
	}

	// Retire once; a second retire returns the retired seat and ErrSeatRetired.
	r1, err := repo.Retire(ctx, acctX, s1.ID, human)
	if err != nil || r1.Live() || r1.RetiredReason != ReasonRetiredByHuman || r1.RetiredBy != "github:bob" || r1.RetireNote != "end of watch" || r1.TokenID != p1.TokenID {
		t.Fatalf("Retire = %+v, %v", r1, err)
	}
	r1b, err := repo.Retire(ctx, acctX, s1.ID, RetireParams{Reason: ReasonCaptainChanged, By: "system"})
	if !errors.Is(err, ErrSeatRetired) || r1b.RetiredReason != ReasonRetiredByHuman || !r1b.RetiredAt.Equal(*r1.RetiredAt) {
		t.Errorf("second Retire = %+v, %v; want the unchanged retired seat and ErrSeatRetired", r1b, err)
	}
	if got, err := repo.GetByToken(ctx, acctX, p1.TokenID); err != nil || got.Live() {
		t.Errorf("GetByToken after retire = %+v, %v; want the retired seat", got, err)
	}
	if _, err := repo.GetLive(ctx, acctX, repoR); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetLive after retire = %v, want ErrNotFound", err)
	}
	if err := repo.WithLiveSeat(ctx, acctX, s1.ID, func(context.Context, pgx.Tx, Seat) error {
		t.Error("WithLiveSeat ran fn on a retired seat")
		return nil
	}); !errors.Is(err, ErrSeatRetired) {
		t.Errorf("WithLiveSeat(retired) = %v, want ErrSeatRetired", err)
	}

	// Re-attach takes the next generation.
	s2, err := repo.Attach(ctx, attachParams(acctX, repoR))
	if err != nil || s2.Generation != 2 {
		t.Fatalf("re-Attach = %+v, %v; want generation 2", s2, err)
	}
	if got, err := repo.GetByToken(ctx, acctX, p1.TokenID); err != nil || got.ID != s1.ID || got.Live() {
		t.Errorf("generation 1's token resolved %+v, %v; want the retired generation-1 seat, never generation 2", got, err)
	}

	// Account partitions are exact: the same repository string lives once per
	// account and once untenanted; no read or retire crosses a partition.
	sy, err := repo.Attach(ctx, attachParams(acctY, repoR))
	if err != nil || sy.Generation != 1 {
		t.Fatalf("Attach under account Y = %+v, %v; want generation 1 (own partition)", sy, err)
	}
	su, err := repo.Attach(ctx, attachParams("", repoR))
	if err != nil || su.Generation != 1 {
		t.Fatalf("untenanted Attach = %+v, %v; want generation 1", su, err)
	}
	if _, err := repo.Attach(ctx, attachParams("", repoR)); !errors.Is(err, ErrSeatExists) {
		t.Errorf("second untenanted Attach = %v, want ErrSeatExists (NULL accounts collide)", err)
	}
	for _, c := range []struct{ acct, token string }{{acctY, s2.TokenID}, {"", sy.TokenID}, {acctX, su.TokenID}} {
		if _, err := repo.GetByToken(ctx, c.acct, c.token); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetByToken(%q, another partition's token) = %v, want ErrNotFound", c.acct, err)
		}
	}
	if _, err := repo.Retire(ctx, acctY, s2.ID, human); !errors.Is(err, ErrNotFound) {
		t.Errorf("Retire(account Y, account X's seat) = %v, want ErrNotFound", err)
	}
	if _, err := repo.Retire(ctx, "", sy.ID, human); !errors.Is(err, ErrNotFound) {
		t.Errorf("Retire(untenanted, account Y's seat) = %v, want ErrNotFound", err)
	}
	if err := repo.WithLiveSeat(ctx, acctX, sy.ID, func(context.Context, pgx.Tx, Seat) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("WithLiveSeat(account X, account Y's seat) = %v, want ErrNotFound", err)
	}

	// RetireLive retires only a seat attached BEFORE the event.
	if _, err := repo.RetireLive(ctx, acctY, repoR, 10, RetireParams{Reason: ReasonCaptainClaimed, By: "system"}); !errors.Is(err, ErrSeatNewerThanEvent) {
		t.Errorf("RetireLive(event 10, seat captain_sequence 10) = %v, want ErrSeatNewerThanEvent", err)
	}
	if live, err := repo.GetLive(ctx, acctY, repoR); err != nil || live.ID != sy.ID {
		t.Fatalf("seat after a non-retiring RetireLive = %+v, %v; want still live", live, err)
	}
	ry, err := repo.RetireLive(ctx, acctY, repoR, 11, RetireParams{Reason: ReasonCaptainClaimed, By: "system"})
	if err != nil || ry.ID != sy.ID || ry.RetiredReason != ReasonCaptainClaimed || ry.TokenID != sy.TokenID {
		t.Fatalf("RetireLive(event 11) = %+v, %v; want account Y's seat retired captain_claimed", ry, err)
	}
	if _, err := repo.RetireLive(ctx, acctY, repoR, 12, RetireParams{Reason: ReasonCaptainClaimed, By: "system"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("RetireLive with no live seat = %v, want ErrNotFound", err)
	}
	for _, c := range []struct {
		acct string
		id   string
	}{{acctX, s2.ID}, {"", su.ID}} {
		if live, err := repo.GetLive(ctx, c.acct, repoR); err != nil || live.ID != c.id {
			t.Errorf("account %q seat after account Y's RetireLive = %+v, %v; want still live", c.acct, live, err)
		}
	}

	// WithLiveSeat on a live seat runs fn with the locked seat.
	ran := false
	if err := repo.WithLiveSeat(ctx, acctX, s2.ID, func(_ context.Context, _ pgx.Tx, seat Seat) error {
		ran = seat.ID == s2.ID && seat.Live()
		return nil
	}); err != nil || !ran {
		t.Errorf("WithLiveSeat(live) = %v, ran = %v", err, ran)
	}
	sentinel := errors.New("act refused")
	if err := repo.WithLiveSeat(ctx, acctX, s2.ID, func(context.Context, pgx.Tx, Seat) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Errorf("WithLiveSeat fn error = %v, want it returned", err)
	}
	if err := repo.WithLiveSeat(ctx, acctX, uuid.NewString(), func(context.Context, pgx.Tx, Seat) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("WithLiveSeat(unknown) = %v, want ErrNotFound", err)
	}
}

func TestPostgresRepository_Contract(t *testing.T) {
	exerciseRepository(t, NewPostgresRepository(pgtest.NewPool(t)))
}

func TestMemoryRepository_Contract(t *testing.T) {
	exerciseRepository(t, NewMemoryRepository())
}

// TestPostgresRepository_GenerationRaceIsSeatExists isolates the generation
// index: attach A reads generation 1 and pauses; attach B takes generation 1
// and is retired; A's insert then collides ONLY on watch_seats_generation_idx
// (no live seat remains), which must still map to ErrSeatExists. A second
// live attach collides on watch_seats_live_idx (the contract test).
func TestPostgresRepository_GenerationRaceIsSeatExists(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	paused, release := make(chan struct{}), make(chan struct{})
	a := NewPostgresRepository(pool)
	a.afterGeneration = func() {
		close(paused)
		<-release
	}
	b := NewPostgresRepository(pool)

	pa := attachParams(acctX, repoR)
	done := make(chan error, 1)
	go func() {
		_, err := a.Attach(ctx, pa)
		done <- err
	}()
	<-paused
	sb, err := b.Attach(ctx, attachParams(acctX, repoR))
	if err != nil || sb.Generation != 1 {
		t.Fatalf("attach B = %+v, %v; want generation 1", sb, err)
	}
	if _, err := b.Retire(ctx, acctX, sb.ID, human); err != nil {
		t.Fatalf("retire B: %v", err)
	}
	close(release)
	err = <-done
	if !errors.Is(err, ErrSeatExists) {
		t.Fatalf("attach A after B took generation 1: err = %v, want ErrSeatExists", err)
	}
	if want := "(" + generationIndex + ")"; err.Error() != ErrSeatExists.Error()+" "+want {
		t.Errorf("attach A err = %q, want it to name %s", err, generationIndex)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM watch_seats WHERE token_id = $1`, pa.TokenID).Scan(&n); err != nil || n != 0 {
		t.Errorf("attach A wrote %d rows (%v), want 0", n, err)
	}
}

// TestPostgresRepository_WithLiveSeatRetireRace is the ADR-151 D1 retirement
// race: an act committed under WithLiveSeat commits before retired_at, and no
// act starts after a retire commits. A slow act holds the share lock while
// Retire is called; N goroutines hammer WithLiveSeat across the retire.
func TestPostgresRepository_WithLiveSeatRetireRace(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `CREATE TABLE watch_markers (seat_id UUID NOT NULL, at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp())`); err != nil {
		t.Fatalf("create marker table: %v", err)
	}
	repo := NewPostgresRepository(pool)
	seat, err := repo.Attach(ctx, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	mark := func(ctx context.Context, tx pgx.Tx, s Seat) error {
		_, err := tx.Exec(ctx, `INSERT INTO watch_markers (seat_id) VALUES ($1)`, s.ID)
		return err
	}

	var (
		successes, refused, fnAfterRetire atomic.Int64
		retired                           atomic.Bool
		wg                                sync.WaitGroup
	)
	// The slow act: inside fn (share lock held) it signals, waits 300ms, then
	// inserts its marker. Retire is called during that wait.
	inside := make(chan struct{})
	slowErr := make(chan error, 1)
	go func() {
		slowErr <- repo.WithLiveSeat(ctx, acctX, seat.ID, func(ctx context.Context, tx pgx.Tx, s Seat) error {
			close(inside)
			time.Sleep(300 * time.Millisecond)
			return mark(ctx, tx, s)
		})
	}()
	// Each hammerer runs until it is refused (bounded), with gaps between
	// acts so the markers interleave with the retire. Starvation by gapless
	// acts is TestPostgresRepository_RetireIsNotStarvedByOverlappingActs.
	const hammerers = 4
	for i := 0; i < hammerers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				err := repo.WithLiveSeat(ctx, acctX, seat.ID, func(ctx context.Context, tx pgx.Tx, s Seat) error {
					if retired.Load() {
						fnAfterRetire.Add(1)
					}
					return mark(ctx, tx, s)
				})
				switch {
				case err == nil:
					successes.Add(1)
				case errors.Is(err, ErrSeatRetired):
					refused.Add(1)
					return
				default:
					t.Errorf("WithLiveSeat: %v", err)
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
		}()
	}
	<-inside
	r, err := repo.Retire(ctx, acctX, seat.ID, human)
	retired.Store(true)
	if err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if err := <-slowErr; err != nil {
		t.Fatalf("slow act: %v", err)
	}
	wg.Wait()

	if err := repo.WithLiveSeat(ctx, acctX, seat.ID, func(context.Context, pgx.Tx, Seat) error {
		fnAfterRetire.Add(1)
		return nil
	}); !errors.Is(err, ErrSeatRetired) {
		t.Errorf("WithLiveSeat after Retire returned = %v, want ErrSeatRetired", err)
	}
	if n := refused.Load(); n != hammerers {
		t.Errorf("%d hammerers were refused, want all %d (each runs until ErrSeatRetired)", n, hammerers)
	}
	if n := fnAfterRetire.Load(); n != 0 {
		t.Errorf("%d acts ran after Retire returned, want 0", n)
	}
	var markers, late int
	if err := pool.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE at >= $2) FROM watch_markers WHERE seat_id = $1`,
		seat.ID, *r.RetiredAt).Scan(&markers, &late); err != nil {
		t.Fatalf("read markers: %v", err)
	}
	if late != 0 {
		t.Errorf("%d of %d markers were written at or after retired_at %s; an act must commit before retirement or be refused", late, markers, r.RetiredAt)
	}
	if want := int(successes.Load()) + 1; markers != want {
		t.Errorf("markers = %d, want %d (one per successful act, the slow act included; a refused act writes none)", markers, want)
	}
	t.Logf("race: %d acts committed, %d refused after retirement", successes.Load()+1, refused.Load())
}

// TestPostgresRepository_RetireIsNotStarvedByOverlappingActs pins the stop's
// liveness: workers keep overlapping WithLiveSeat acts in flight with NO gap
// (staggered, each holding its share lock for actHold), so some act always
// holds the row FOR SHARE. Row locks alone let each new FOR SHARE join the
// holders while the retire's FOR UPDATE waits, so the retire would wait for
// the workers' own deadline; the fair seat gate queues new acts behind the
// waiting retire, which then completes within a few act lengths. Retire and
// RetireLive both take the gate.
func TestPostgresRepository_RetireIsNotStarvedByOverlappingActs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retire func(ctx context.Context, repo *PostgresRepository, seat Seat) error
	}{
		{"Retire", func(ctx context.Context, repo *PostgresRepository, seat Seat) error {
			_, err := repo.Retire(ctx, acctX, seat.ID, human)
			return err
		}},
		{"RetireLive", func(ctx context.Context, repo *PostgresRepository, seat Seat) error {
			_, err := repo.RetireLive(ctx, acctX, repoR, seat.CaptainSequence+1,
				RetireParams{Reason: "captain_assigned", By: "system"})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			repo := NewPostgresRepository(pool)
			seat, err := repo.Attach(ctx, attachParams(acctX, repoR))
			if err != nil {
				t.Fatalf("Attach: %v", err)
			}
			const (
				workers   = 4
				actHold   = 100 * time.Millisecond
				workerCap = 8 * time.Second // without the gate the retire waits this long
				bound     = 3 * time.Second
			)
			stopAt := time.Now().Add(workerCap)
			var (
				wg      sync.WaitGroup
				refused atomic.Int64
				acts    atomic.Int64
			)
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					time.Sleep(time.Duration(i) * actHold / workers)
					for time.Now().Before(stopAt) {
						err := repo.WithLiveSeat(ctx, acctX, seat.ID, func(context.Context, pgx.Tx, Seat) error {
							acts.Add(1)
							time.Sleep(actHold)
							return nil
						})
						if errors.Is(err, ErrSeatRetired) {
							refused.Add(1)
							return
						}
						if err != nil {
							t.Errorf("WithLiveSeat: %v", err)
							return
						}
					}
				}(i)
			}
			// Let every worker reach its steady overlapping loop first.
			time.Sleep(3 * actHold)
			start := time.Now()
			err = tc.retire(ctx, repo, seat)
			elapsed := time.Since(start)
			wg.Wait()
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if elapsed > bound {
				t.Errorf("%s took %s under continuously overlapping acts, want <= %s: the stop was starved by share locks", tc.name, elapsed, bound)
			}
			if n := refused.Load(); n != workers {
				t.Errorf("%d workers were refused ErrSeatRetired, want all %d", n, workers)
			}
			t.Logf("%s returned after %s; %d acts ran", tc.name, elapsed, acts.Load())
		})
	}
}

// TestPostgresRepository_RetiredAtIsTakenUnderTheLock pins the clock domain:
// retired_at is read after Retire holds the row lock, so a retire that
// waited on a share lock records a time after the holder's commit.
func TestPostgresRepository_RetiredAtIsTakenUnderTheLock(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	repo := NewPostgresRepository(pool)
	seat, err := repo.Attach(ctx, attachParams("", repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	var committedAt time.Time
	inside := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- repo.WithLiveSeat(ctx, "", seat.ID, func(ctx context.Context, tx pgx.Tx, _ Seat) error {
			close(inside)
			time.Sleep(200 * time.Millisecond)
			return tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&committedAt)
		})
	}()
	<-inside
	r, err := repo.Retire(ctx, "", seat.ID, human)
	if err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("WithLiveSeat: %v", err)
	}
	if !r.RetiredAt.After(committedAt) {
		t.Errorf("retired_at %s is not after the share holder's last statement %s", r.RetiredAt, committedAt)
	}
}

// exerciseAttachRefusals pins validateAttach's typed refusals (each a Go twin
// of a 0123 CHECK): every one is refused before any write, on both stores.
func exerciseAttachRefusals(t *testing.T, repo Repository) {
	t.Helper()
	ctx := context.Background()
	capUSD := 1.0
	cases := []struct {
		name   string
		mutate func(*AttachParams)
		want   error // nil: any non-nil, non-ErrSeatExists error
	}{
		{"account not a UUID", func(p *AttachParams) { p.AccountID = "not-a-uuid" }, nil},
		{"empty repository", func(p *AttachParams) { p.Repository = "" }, ErrInvalidRepository},
		{"unknown grant", func(p *AttachParams) { p.Grants = []string{"warp_drive"} }, ErrUnknownGrant},
		{"spend cap without its grant", func(p *AttachParams) { p.SpendCapUSD = &capUSD }, ErrParameterNotGranted},
		{"token id not a UUID", func(p *AttachParams) { p.TokenID = "tok" }, nil},
		{"no attached_by", func(p *AttachParams) { p.AttachedBy = "" }, nil},
		{"no captain_subject", func(p *AttachParams) { p.CaptainSubject = "" }, nil},
		{"no proof_basis", func(p *AttachParams) { p.ProofBasis = "" }, nil},
	}
	for _, c := range cases {
		p := attachParams(acctX, "refused/"+strings.ReplaceAll(c.name, " ", "-"))
		c.mutate(&p)
		_, err := repo.Attach(ctx, p)
		switch {
		case err == nil:
			t.Errorf("Attach(%s) succeeded, want a refusal", c.name)
		case errors.Is(err, ErrSeatExists):
			t.Errorf("Attach(%s) = %v, want a validation refusal, not ErrSeatExists", c.name, err)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("Attach(%s) = %v, want %v", c.name, err, c.want)
		}
		if _, err := repo.GetByToken(ctx, acctX, p.TokenID); !errors.Is(err, ErrNotFound) {
			t.Errorf("Attach(%s) wrote a seat: GetByToken = %v", c.name, err)
		}
	}
	if _, err := repo.RetireLive(ctx, acctX, repoR, 1, RetireParams{Reason: "bored", By: "system"}); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("RetireLive with an unknown reason = %v, want a validation refusal", err)
	}
}

func TestPostgresRepository_AttachRefusals(t *testing.T) {
	exerciseAttachRefusals(t, NewPostgresRepository(pgtest.NewPool(t)))
}

func TestMemoryRepository_AttachRefusals(t *testing.T) {
	exerciseAttachRefusals(t, NewMemoryRepository())
}

// TestPostgresRepository_MalformedIDs: a malformed account id is a typed
// refusal on every method (never a silent untenanted read), and a seat or
// token id that is not a UUID can bind no row, so it is ErrNotFound.
func TestPostgresRepository_MalformedIDs(t *testing.T) {
	repo := NewPostgresRepository(pgtest.NewPool(t))
	ctx := context.Background()
	noop := func(context.Context, pgx.Tx, Seat) error {
		t.Error("fn ran for a malformed id")
		return nil
	}
	refusals := map[string]error{}
	_, refusals["GetByToken"] = repo.GetByToken(ctx, "bad", uuid.NewString())
	_, refusals["GetLive"] = repo.GetLive(ctx, "bad", repoR)
	_, refusals["Retire"] = repo.Retire(ctx, "bad", uuid.NewString(), human)
	_, refusals["RetireLive"] = repo.RetireLive(ctx, "bad", repoR, 1, human)
	refusals["WithLiveSeat"] = repo.WithLiveSeat(ctx, "bad", uuid.NewString(), noop)
	for name, err := range refusals {
		if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "not a UUID") {
			t.Errorf("%s(malformed account) = %v, want a not-a-UUID refusal", name, err)
		}
	}
	if _, err := repo.GetByToken(ctx, acctX, "tok"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetByToken(non-UUID token) = %v, want ErrNotFound", err)
	}
	if _, err := repo.Retire(ctx, acctX, "seat", human); !errors.Is(err, ErrNotFound) {
		t.Errorf("Retire(non-UUID seat) = %v, want ErrNotFound", err)
	}
	if err := repo.WithLiveSeat(ctx, acctX, "seat", noop); !errors.Is(err, ErrNotFound) {
		t.Errorf("WithLiveSeat(non-UUID seat) = %v, want ErrNotFound", err)
	}
}

// TestPostgresRepository_DatabaseErrorsAreWrapped: a database failure (here a
// cancelled context) is a wrapped error carrying the cause, never one of the
// store sentinels a caller would act on.
func TestPostgresRepository_DatabaseErrorsAreWrapped(t *testing.T) {
	repo := NewPostgresRepository(pgtest.NewPool(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	errs := map[string]error{}
	_, errs["Attach"] = repo.Attach(ctx, attachParams(acctX, repoR))
	_, errs["GetByToken"] = repo.GetByToken(ctx, acctX, uuid.NewString())
	_, errs["GetLive"] = repo.GetLive(ctx, acctX, repoR)
	_, errs["Retire"] = repo.Retire(ctx, acctX, uuid.NewString(), human)
	_, errs["RetireLive"] = repo.RetireLive(ctx, acctX, repoR, 1, human)
	prefixes := map[string]string{
		"Attach": "watchseat: attach: ", "GetByToken": "watchseat: read: ", "GetLive": "watchseat: read: ",
		"Retire": "watchseat: retire: ", "RetireLive": "watchseat: retire: ",
	}
	for name, err := range errs {
		if !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), prefixes[name]) {
			t.Errorf("%s(cancelled) = %v, want %q wrapping context.Canceled", name, err, prefixes[name])
		}
		for _, s := range []error{ErrNotFound, ErrSeatExists, ErrSeatRetired, ErrSeatNewerThanEvent} {
			if errors.Is(err, s) {
				t.Errorf("%s(cancelled) = %v, must not be %v", name, err, s)
			}
		}
	}
}

func TestSeat_Holds(t *testing.T) {
	s := Seat{Grants: []string{GrantHoldDispatch, GrantAllStop}}
	if !s.Holds(GrantAllStop) || s.Holds(GrantPromotion) {
		t.Errorf("Holds over %v: all_stop=%v promotion=%v, want true false", s.Grants, s.Holds(GrantAllStop), s.Holds(GrantPromotion))
	}
}

func TestMemoryRepository_PutAndSeats(t *testing.T) {
	m := NewMemoryRepository()
	// Put stores a state the API refuses (two live seats) and assigns ids.
	b2 := m.Put(Seat{AccountID: acctX, Repository: "b/r", Generation: 2, Grants: []string{GrantAllStop}})
	a1 := m.Put(Seat{AccountID: acctX, Repository: "a/r", Generation: 1})
	b1 := m.Put(Seat{AccountID: acctX, Repository: "b/r", Generation: 1})
	u1 := m.Put(Seat{Repository: "z/r", Generation: 1})
	for _, s := range []Seat{b2, a1, b1, u1} {
		if _, err := uuid.Parse(s.ID); err != nil {
			t.Fatalf("Put assigned id %q: %v", s.ID, err)
		}
	}
	// Put with a known ID replaces the row.
	at := time.Unix(1_700_000_000, 0).UTC()
	b2r := m.Put(Seat{ID: b2.ID, AccountID: acctX, Repository: "b/r", Generation: 2, RetiredAt: &at, RetiredReason: ReasonRetiredByHuman})
	if b2r.Live() || len(m.Seats()) != 4 {
		t.Fatalf("replacing Put = %+v with %d rows, want the retired seat and 4 rows", b2r, len(m.Seats()))
	}
	var order []string
	for _, s := range m.Seats() {
		order = append(order, s.ID)
	}
	if want := []string{u1.ID, a1.ID, b1.ID, b2.ID}; !reflect.DeepEqual(order, want) {
		t.Errorf("Seats order = %v, want %v (account, repository, generation)", order, want)
	}
	got := m.Seats()[3]
	*got.RetiredAt = got.RetiredAt.Add(time.Hour)
	if again := m.Seats()[3]; !again.RetiredAt.Equal(at) {
		t.Errorf("Seats leaked a mutable RetiredAt: stored %s, want %s", again.RetiredAt, at)
	}
}

func TestMemoryRepository_ZeroValueClockAndDuplicateToken(t *testing.T) {
	m := &MemoryRepository{}
	ctx := context.Background()
	p := attachParams(acctX, repoR)
	s, err := m.Attach(ctx, p)
	if err != nil || s.AttachedAt.IsZero() || s.AttachedAt.Location() != time.UTC {
		t.Fatalf("Attach on a zero-value repository = %+v, %v; want a UTC wall-clock attached_at", s, err)
	}
	dup := attachParams(acctX, "other/repo")
	dup.TokenID = p.TokenID
	if _, err := m.Attach(ctx, dup); err == nil || errors.Is(err, ErrSeatExists) {
		t.Errorf("Attach reusing a token = %v, want a token-uniqueness refusal", err)
	}
}

func TestMemoryRepository_InjectedErrors(t *testing.T) {
	ctx := context.Background()
	m := NewMemoryRepository()
	seat, err := m.Attach(ctx, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	injected := errors.New("injected")
	m.AttachErr, m.GetByTokenErr, m.GetLiveErr, m.RetireErr = injected, injected, injected, injected
	errs := map[string]error{}
	_, errs["Attach"] = m.Attach(ctx, attachParams(acctY, repoR))
	_, errs["GetByToken"] = m.GetByToken(ctx, acctX, seat.TokenID)
	_, errs["GetLive"] = m.GetLive(ctx, acctX, repoR)
	_, errs["Retire"] = m.Retire(ctx, acctX, seat.ID, human)
	_, errs["RetireLive"] = m.RetireLive(ctx, acctX, repoR, 99, human)
	for name, err := range errs {
		if !errors.Is(err, injected) {
			t.Errorf("%s = %v, want the injected error", name, err)
		}
	}
	m.AttachErr, m.GetByTokenErr, m.GetLiveErr, m.RetireErr = nil, nil, nil, nil
	if live, err := m.GetLive(ctx, acctX, repoR); err != nil || live.ID != seat.ID {
		t.Errorf("injected failures wrote state: GetLive = %+v, %v; want the untouched live seat", live, err)
	}
	if n := len(m.Seats()); n != 1 {
		t.Errorf("rows after injected failures = %d, want 1", n)
	}
}

// ---- The watch clearance lock (E5717.1, #6036) ----

const repoS = "kuhlman-labs/other"

// clearancePool opens one more pool on dbURL: a second "replica" whose
// pglock budget is its own, so a lock test never lets one pool's budget
// mask the advisory lock.
func clearancePool(t *testing.T, dbURL string, maxConns int32) *pgxpool.Pool {
	t.Helper()
	return probedClearancePool(t, dbURL, maxConns, nil)
}

// probedClearancePool is clearancePool watched by probe when probe is non-nil.
func probedClearancePool(t *testing.T, dbURL string, maxConns int32, probe *checkoutProbe) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	if probe != nil {
		cfg.ConnConfig.Tracer = probe
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(func() {
		// Close waits for every checkout, so a leaked one would hang the package
		// and hide the test's own failure. A caller still finishing gets time.
		if probe != nil {
			for deadline := time.Now().Add(timescale.D(5 * time.Second)); probe.held.Load() != 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Errorf("pool not closed: %d checkouts were never released", probe.held.Load())
					return
				}
			}
		}
		pool.Close()
	})
	return pool
}

// checkoutProbe watches a pool from the CALLER's side: held falls when Release
// is called. The pool's own AcquiredConns falls later for a closed connection,
// because puddle drops it on a goroutine after Release returned, so that count
// alone cannot tell a caller that kept a connection from a pool still cleaning up.
type checkoutProbe struct {
	held, lockTries atomic.Int64
	// onSecondTry, when set, runs in the caller's goroutine as its second lock
	// try starts: the first try found the lock held, and a connection is checked
	// out.
	onSecondTry func()
}

func (p *checkoutProbe) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "pg_try_advisory_lock") && p.lockTries.Add(1) == 2 && p.onSecondTry != nil {
		p.onSecondTry()
	}
	return ctx
}

func (p *checkoutProbe) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (p *checkoutProbe) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return ctx
}

func (p *checkoutProbe) TraceAcquireEnd(_ context.Context, _ *pgxpool.Pool, d pgxpool.TraceAcquireEndData) {
	if d.Err == nil {
		p.held.Add(1)
	}
}

func (p *checkoutProbe) TraceRelease(*pgxpool.Pool, pgxpool.TraceReleaseData) { p.held.Add(-1) }

// inSection counts fn bodies running at once and keeps the maximum.
type inSection struct {
	cur, peak, entered atomic.Int64
}

func (s *inSection) enter() {
	s.entered.Add(1)
	n := s.cur.Add(1)
	for {
		p := s.peak.Load()
		if n <= p || s.peak.CompareAndSwap(p, n) {
			return
		}
	}
}

func (s *inSection) leave() { s.cur.Add(-1) }

// TestClearanceLockKey (W3): the Go-computed key is deterministic, separates
// accounts (an untenanted call hashes its own literal, never a NULL key) and
// repositories, and is disjoint from the seat gate key, which a clearance
// holder's own transaction takes shared while it holds this key.
func TestClearanceLockKey(t *testing.T) {
	x, y := uuid.MustParse(acctX), uuid.MustParse(acctY)
	x2 := uuid.MustParse(acctX)
	if clearanceLockKey(&x, repoR) != clearanceLockKey(&x2, repoR) {
		t.Fatal("key is not deterministic")
	}
	keys := map[int64]string{}
	for name, k := range map[string]int64{
		"tenanted X, R":        clearanceLockKey(&x, repoR),
		"tenanted Y, R":        clearanceLockKey(&y, repoR),
		"untenanted, R":        clearanceLockKey(nil, repoR),
		"tenanted X, S":        clearanceLockKey(&x, repoS),
		"untenanted, S":        clearanceLockKey(nil, repoS),
		"seat gate X, R":       seatGateKey(&x, repoR),
		"seat gate untenanted": seatGateKey(nil, repoR),
	} {
		if prev, ok := keys[k]; ok {
			t.Errorf("key %d shared by %q and %q", k, prev, name)
		}
		keys[k] = name
	}
}

// TestWithLiveSeatClearance_SerializesPerRepository (S1, W3): concurrent
// clearances on one (account, repository), split across TWO pools on one
// database, never overlap in fn, for a tenanted and an untenanted account;
// a clearance in another repository does overlap.
func TestWithLiveSeatClearance_SerializesPerRepository(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	stores := []*PostgresRepository{
		NewPostgresRepository(clearancePool(t, dbURL, 10)),
		NewPostgresRepository(clearancePool(t, dbURL, 10)),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, account := range []string{acctX, ""} {
		name := "tenanted"
		if account == "" {
			name = "untenanted"
		}
		t.Run(name, func(t *testing.T) {
			seat, err := stores[0].Attach(ctx, attachParams(account, repoR))
			if err != nil {
				t.Fatalf("Attach: %v", err)
			}
			var sec inSection
			var wg sync.WaitGroup
			errs := make(chan error, 8)
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func(store *PostgresRepository) {
					defer wg.Done()
					errs <- store.WithLiveSeatClearance(ctx, account, seat.ID, repoR, func(ctx context.Context, tx pgx.Tx, s Seat) error {
						sec.enter()
						defer sec.leave()
						time.Sleep(30 * time.Millisecond)
						_, err := tx.Exec(ctx, `SELECT 1`)
						return err
					})
				}(stores[i%2])
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Errorf("clearance: %v", err)
				}
			}
			if sec.peak.Load() != 1 || sec.entered.Load() != 8 {
				t.Fatalf("peak in-section = %d over %d entries, want 1 over 8 (the clearance lock serializes)", sec.peak.Load(), sec.entered.Load())
			}

			// Another repository is another lock: it runs while R is held.
			other, err := stores[0].Attach(ctx, attachParams(account, repoS))
			if err != nil {
				t.Fatalf("Attach S: %v", err)
			}
			held, release := make(chan struct{}), make(chan struct{})
			releaseAll := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseAll) // a failed assertion never strands the holder
			holdErr := make(chan error, 1)
			go func() {
				holdErr <- stores[0].WithLiveSeatClearance(ctx, account, seat.ID, repoR, func(context.Context, pgx.Tx, Seat) error {
					close(held)
					<-release
					return nil
				})
			}()
			<-held
			if err := stores[1].WithLiveSeatClearance(ctx, account, other.ID, repoS, func(context.Context, pgx.Tx, Seat) error { return nil }); err != nil {
				t.Errorf("clearance in another repository while R is held: %v", err)
			}
			releaseAll()
			if err := <-holdErr; err != nil {
				t.Errorf("holder: %v", err)
			}
		})
	}
}

// TestWithLiveSeatClearance_RetiredSeat: a retired seat is ErrSeatRetired,
// fn never runs, and the lock is released for the next clearance.
func TestWithLiveSeatClearance_RetiredSeat(t *testing.T) {
	for name, repo := range map[string]Repository{
		"postgres": NewPostgresRepository(pgtest.NewPool(t)),
		"memory":   NewMemoryRepository(),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seat, err := repo.Attach(ctx, attachParams(acctX, repoR))
			if err != nil {
				t.Fatalf("Attach: %v", err)
			}
			if _, err := repo.Retire(ctx, acctX, seat.ID, human); err != nil {
				t.Fatalf("Retire: %v", err)
			}
			ran := false
			err = repo.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(context.Context, pgx.Tx, Seat) error {
				ran = true
				return nil
			})
			if !errors.Is(err, ErrSeatRetired) || ran {
				t.Fatalf("retired seat: err = %v, fn ran = %v; want ErrSeatRetired, not run", err, ran)
			}
			next, err := repo.Attach(ctx, attachParams(acctX, repoR))
			if err != nil {
				t.Fatalf("re-attach: %v", err)
			}
			start := time.Now()
			if err := repo.WithLiveSeatClearance(ctx, acctX, next.ID, repoR, func(context.Context, pgx.Tx, Seat) error { return nil }); err != nil || time.Since(start) > 2*time.Second {
				t.Fatalf("next clearance = %v after %s, want nil promptly (the lock was released)", err, time.Since(start))
			}
		})
	}
}

// TestWithLiveSeatClearance_RepositoryMismatch: a clearance naming another
// repository than the seat's took another repository's lock, so fn is
// refused with ErrClearanceRepositoryMismatch and never runs.
func TestWithLiveSeatClearance_RepositoryMismatch(t *testing.T) {
	for name, repo := range map[string]Repository{
		"postgres": NewPostgresRepository(pgtest.NewPool(t)),
		"memory":   NewMemoryRepository(),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seat, err := repo.Attach(ctx, attachParams(acctX, repoR))
			if err != nil {
				t.Fatalf("Attach: %v", err)
			}
			ran := false
			err = repo.WithLiveSeatClearance(ctx, acctX, seat.ID, repoS, func(context.Context, pgx.Tx, Seat) error {
				ran = true
				return nil
			})
			if !errors.Is(err, ErrClearanceRepositoryMismatch) || ran {
				t.Fatalf("err = %v, fn ran = %v; want ErrClearanceRepositoryMismatch, not run", err, ran)
			}
		})
	}
}

// TestWithLiveSeatClearance_LockRefusals: a call pglock refuses before the
// lock is held (a pool below pglock.MinPoolConns, a call nested inside a
// pglock fn) wraps both ErrClearanceLockUnavailable and pglock's error, and
// fn never runs.
func TestWithLiveSeatClearance_LockRefusals(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	ctx := context.Background()
	big := clearancePool(t, dbURL, 10)
	seat, err := NewPostgresRepository(big).Attach(ctx, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	ran := false
	fn := func(context.Context, pgx.Tx, Seat) error { ran = true; return nil }

	small := NewPostgresRepository(clearancePool(t, dbURL, pglock.MinPoolConns-1))
	if err := small.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, fn); !errors.Is(err, ErrClearanceLockUnavailable) || !errors.Is(err, pglock.ErrPoolTooSmall) || ran {
		t.Errorf("small pool: err = %v, ran = %v; want ErrClearanceLockUnavailable wrapping ErrPoolTooSmall, not run", err, ran)
	}

	var nested error
	if err := pglock.WithSessionLock(ctx, big, pglock.BudgetFor(big), 42, pglock.Options{Name: "outer", FnTimeout: 5 * time.Second}, func(lctx context.Context) error {
		nested = NewPostgresRepository(big).WithLiveSeatClearance(lctx, acctX, seat.ID, repoR, fn)
		return nil
	}); err != nil {
		t.Fatalf("outer lock: %v", err)
	}
	if !errors.Is(nested, ErrClearanceLockUnavailable) || !errors.Is(nested, pglock.ErrNestedLock) || ran {
		t.Errorf("nested: err = %v, ran = %v; want ErrClearanceLockUnavailable wrapping ErrNestedLock, not run", nested, ran)
	}
}

// TestWithLiveSeatClearance_CancelledWaiterReleases (U3): a waiter on pool B
// queued behind a holder on pool A, cancelled during a lock try, returns within
// 1s of the cancel holding no connection, and the next waiter proceeds once the
// holder commits.
func TestWithLiveSeatClearance_CancelledWaiterReleases(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	var holderProbe, probe checkoutProbe
	poolA, poolB := probedClearancePool(t, dbURL, 10, &holderProbe), probedClearancePool(t, dbURL, 10, &probe)
	a, b := NewPostgresRepository(poolA), NewPostgresRepository(poolB)
	ctx, cancel := context.WithTimeout(context.Background(), timescale.D(60*time.Second))
	defer cancel()
	seat, err := a.Attach(ctx, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	releaseAll := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseAll) // a failed assertion never strands the holder
	holdErr := make(chan error, 1)
	go func() {
		holdErr <- a.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(context.Context, pgx.Tx, Seat) error {
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-holdErr:
		t.Fatalf("the holder ended before it held the lock: %v", err)
	}
	baseline := poolB.Stat().AcquiredConns()

	type waiterResult struct {
		err         error
		sinceCancel time.Duration
		held        int64
	}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	var cancelledAt time.Time
	probe.onSecondTry = func() { cancelledAt = time.Now(); wcancel() }
	waited := make(chan waiterResult, 1)
	var waiterRan atomic.Bool
	go func() {
		err := b.WithLiveSeatClearance(wctx, acctX, seat.ID, repoR, func(context.Context, pgx.Tx, Seat) error {
			waiterRan.Store(true)
			return nil
		})
		waited <- waiterResult{err, time.Since(cancelledAt), probe.held.Load()}
	}()
	select {
	case w := <-waited:
		if !errors.Is(w.err, ErrClearanceLockUnavailable) || !errors.Is(w.err, context.Canceled) || waiterRan.Load() {
			t.Fatalf("cancelled waiter = %v, ran = %v; want ErrClearanceLockUnavailable wrapping context.Canceled, not run", w.err, waiterRan.Load())
		}
		if w.sinceCancel > timescale.D(time.Second) {
			t.Errorf("cancelled waiter returned %v after its cancel, want within 1s", w.sinceCancel)
		}
		// Read as the call returned, so this needs no wait.
		if w.held != 0 {
			t.Errorf("the cancelled waiter returned holding %d checkouts, want 0", w.held)
		}
	case <-time.After(timescale.D(10 * time.Second)):
		t.Fatal("the waiter did not return")
	}

	thirdErr := make(chan error, 1)
	var thirdRan atomic.Bool
	go func() {
		thirdErr <- b.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(context.Context, pgx.Tx, Seat) error {
			thirdRan.Store(true)
			return nil
		})
	}()
	time.Sleep(100 * time.Millisecond)
	releaseAll()
	if err := <-holdErr; err != nil {
		t.Fatalf("holder: %v", err)
	}
	if err := <-thirdErr; err != nil || !thirdRan.Load() {
		t.Fatalf("third waiter = %v, ran = %v; want nil, run", err, thirdRan.Load())
	}

	// The pool drops the cancelled waiter's closed connection on its own
	// goroutine (#6315). This waits last, because the holder's budget runs while
	// it is blocked. A connection that is never given back stays counted.
	for deadline := time.Now().Add(timescale.D(5 * time.Second)); poolB.Stat().AcquiredConns() != baseline; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("pool B acquired connections after the cancel = %d, want baseline %d", poolB.Stat().AcquiredConns(), baseline)
		}
	}
}

// TestWithLiveSeatClearance_FnDeadlineDetached (U1d): fn's context carries
// the ClearanceFnBudget deadline, not the caller's shorter one, so fn keeps
// running and its statements succeed after the caller's deadline passes.
func TestWithLiveSeatClearance_FnDeadlineDetached(t *testing.T) {
	repo := NewPostgresRepository(pgtest.NewPool(t))
	seat, err := repo.Attach(context.Background(), attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	callerDeadline, _ := ctx.Deadline()
	var fnDeadline time.Time
	start := time.Now()
	err = repo.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(fctx context.Context, tx pgx.Tx, _ Seat) error {
		fnDeadline, _ = fctx.Deadline()
		<-ctx.Done() // the caller's deadline passes while fn runs
		if fctx.Err() != nil {
			return fmt.Errorf("fn ctx ended with the caller's: %w", fctx.Err())
		}
		_, err := tx.Exec(fctx, `SELECT 1`)
		return err
	})
	if err != nil {
		t.Fatalf("clearance after the caller's deadline: %v", err)
	}
	if !fnDeadline.After(callerDeadline.Add(time.Second)) || fnDeadline.After(start.Add(ClearanceFnBudget+time.Second)) {
		t.Fatalf("fn deadline = %s after start, want about ClearanceFnBudget (%s), independent of the caller's %s",
			fnDeadline.Sub(start), ClearanceFnBudget, callerDeadline.Sub(start))
	}
}

// TestWithLiveSeatClearance_CommitSurvivesCallerCancel (V7): fn writes, the
// caller is cancelled, fn returns nil: the call returns nil and the write is
// READ back, so a nil return means COMMIT succeeded.
func TestWithLiveSeatClearance_CommitSurvivesCallerCancel(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := NewPostgresRepository(pool)
	bg := context.Background()
	if _, err := pool.Exec(bg, `CREATE TABLE clearance_probe (seat_id UUID NOT NULL)`); err != nil {
		t.Fatalf("create probe table: %v", err)
	}
	seat, err := repo.Attach(bg, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	ctx, cancel := context.WithCancel(bg)
	err = repo.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(fctx context.Context, tx pgx.Tx, s Seat) error {
		if _, err := tx.Exec(fctx, `INSERT INTO clearance_probe (seat_id) VALUES ($1)`, s.ID); err != nil {
			return err
		}
		cancel()
		<-ctx.Done()
		return nil
	})
	if err != nil {
		t.Fatalf("clearance with the caller cancelled mid-fn = %v, want nil (the commit ignores the caller's cancel)", err)
	}
	var n int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM clearance_probe WHERE seat_id = $1`, seat.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("committed rows = %d (%v), want 1", n, err)
	}
}

// clearanceOutcome is one concurrent clearance's result.
type clearanceOutcome struct {
	err     error
	elapsed time.Duration
}

// TestWithLiveSeatClearance_SaturationProgressesOrRefuses (X2/U1): N =
// MaxConns+2 concurrent clearances on one repository of a production-sized
// pool (MaxConns 10, pglock HolderLimit 4), each holding the lock 700ms. Every
// call returns within ClearanceLockWait + ClearanceFnBudget + 2s, either
// committed or refused ErrClearanceLockUnavailable on its wait deadline; at
// least one commits; fn never overlaps; the pool's acquired connections never
// exceed the pglock budget's 2*HolderLimit; and an unrelated query completes
// within 300ms meanwhile.
func TestWithLiveSeatClearance_SaturationProgressesOrRefuses(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	pool := clearancePool(t, dbURL, 10)
	repo := NewPostgresRepository(pool)
	ctx := context.Background()
	seat, err := repo.Attach(ctx, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	n := int(pool.Config().MaxConns) + 2
	bound := ClearanceLockWait + ClearanceFnBudget + 2*time.Second

	var sec inSection
	var peakConns atomic.Int32
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				if c := pool.Stat().AcquiredConns(); c > peakConns.Load() {
					peakConns.Store(c)
				}
			}
		}
	}()
	out := make(chan clearanceOutcome, n)
	for i := 0; i < n; i++ {
		go func() {
			start := time.Now()
			err := repo.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(fctx context.Context, tx pgx.Tx, _ Seat) error {
				sec.enter()
				defer sec.leave()
				time.Sleep(700 * time.Millisecond)
				_, err := tx.Exec(fctx, `SELECT 1`)
				return err
			})
			out <- clearanceOutcome{err, time.Since(start)}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	qctx, qcancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, qerr := pool.Exec(qctx, `SELECT 1`)
	qcancel()
	if qerr != nil {
		t.Errorf("unrelated query during saturation: %v (want completion within 300ms)", qerr)
	}

	committed := 0
	for i := 0; i < n; i++ {
		o := <-out
		switch {
		case o.elapsed > bound:
			t.Errorf("a clearance returned after %s, want within %s", o.elapsed, bound)
		case o.err == nil:
			committed++
		case errors.Is(o.err, ErrClearanceLockUnavailable) && errors.Is(o.err, context.DeadlineExceeded):
		default:
			t.Errorf("clearance = %v, want nil or ErrClearanceLockUnavailable on its wait deadline", o.err)
		}
	}
	close(stop)
	if committed == 0 {
		t.Error("no clearance committed")
	}
	if sec.peak.Load() != 1 {
		t.Errorf("peak in-section = %d, want 1", sec.peak.Load())
	}
	if limit := int32(2 * pglock.HolderLimit(pool)); peakConns.Load() > limit {
		t.Errorf("peak acquired connections = %d, want at most the pglock budget's %d", peakConns.Load(), limit)
	}
	t.Logf("%d of %d committed", committed, n)
}

// TestWithLiveSeatClearance_PglockHoldersShareTheBudget (W2): four other
// pglock holders on the pool's ONE budget (MaxConns 10, HolderLimit 4) each
// hold a pooled transaction open, taking every slot and 8 connections. Six
// clearances on one repository start meanwhile: none enters fn while the
// holders keep the slots, an unrelated query completes within 300ms, and once
// the holders release, every clearance commits, one at a time.
func TestWithLiveSeatClearance_PglockHoldersShareTheBudget(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	pool := clearancePool(t, dbURL, 10)
	repo := NewPostgresRepository(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	seat, err := repo.Attach(ctx, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	holders := pglock.HolderLimit(pool)
	release := make(chan struct{})
	releaseAll := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseAll) // a failed assertion never strands the holders
	var holding sync.WaitGroup
	holderErrs := make(chan error, holders)
	for i := 0; i < holders; i++ {
		holding.Add(1)
		go func(key int64) {
			holderErrs <- pglock.WithSessionLock(ctx, pool, pglock.BudgetFor(pool), key, pglock.Options{Name: "foreign", FnTimeout: 30 * time.Second}, func(lctx context.Context) error {
				tx, err := pool.Begin(lctx)
				holding.Done()
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback(context.Background()) }()
				<-release
				return nil
			})
		}(int64(9000 + i))
	}
	holding.Wait()

	var sec inSection
	out := make(chan error, 6)
	for i := 0; i < 6; i++ {
		go func() {
			out <- repo.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(fctx context.Context, tx pgx.Tx, _ Seat) error {
				sec.enter()
				defer sec.leave()
				time.Sleep(20 * time.Millisecond)
				_, err := tx.Exec(fctx, `SELECT 1`)
				return err
			})
		}()
	}
	time.Sleep(300 * time.Millisecond)
	qctx, qcancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, qerr := pool.Exec(qctx, `SELECT 1`)
	qcancel()
	if qerr != nil {
		t.Errorf("unrelated query beside 4 pglock holders and 6 clearances: %v (want completion within 300ms)", qerr)
	}
	if got := sec.entered.Load(); got != 0 {
		t.Errorf("%d clearance(s) entered fn while the pglock holders kept every budget slot, want 0", got)
	}
	releaseAll()
	for i := 0; i < holders; i++ {
		if err := <-holderErrs; err != nil {
			t.Errorf("foreign holder: %v", err)
		}
	}
	for i := 0; i < 6; i++ {
		if err := <-out; err != nil {
			t.Errorf("clearance after the holders released: %v", err)
		}
	}
	if sec.entered.Load() != 6 || sec.peak.Load() != 1 {
		t.Errorf("entered %d, peak %d; want 6, 1", sec.entered.Load(), sec.peak.Load())
	}
}

// TestMemoryWithLiveSeatClearance_Serializes: the memory store serializes one
// (account, repository), lets another repository overlap, refuses a
// cancelled waiter with ErrClearanceLockUnavailable, and runs fn on a context
// the caller's cancel does not reach.
func TestMemoryWithLiveSeatClearance_Serializes(t *testing.T) {
	ctx := context.Background()
	m := NewMemoryRepository()
	seat, err := m.Attach(ctx, attachParams(acctX, repoR))
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	other, err := m.Attach(ctx, attachParams(acctX, repoS))
	if err != nil {
		t.Fatalf("Attach S: %v", err)
	}
	var sec inSection
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.WithLiveSeatClearance(ctx, acctX, seat.ID, repoR, func(context.Context, pgx.Tx, Seat) error {
				sec.enter()
				defer sec.leave()
				time.Sleep(5 * time.Millisecond)
				return nil
			}); err != nil {
				t.Errorf("clearance: %v", err)
			}
		}()
	}
	wg.Wait()
	if sec.peak.Load() != 1 || sec.entered.Load() != 8 {
		t.Fatalf("peak %d over %d, want 1 over 8", sec.peak.Load(), sec.entered.Load())
	}

	held, release := make(chan struct{}), make(chan struct{})
	holdErr := make(chan error, 1)
	cctx, ccancel := context.WithCancel(ctx)
	go func() {
		holdErr <- m.WithLiveSeatClearance(cctx, acctX, seat.ID, repoR, func(fctx context.Context, _ pgx.Tx, _ Seat) error {
			close(held)
			<-release
			return fctx.Err() // the caller's cancel must not reach fn
		})
	}()
	<-held
	if err := m.WithLiveSeatClearance(ctx, acctX, other.ID, repoS, func(context.Context, pgx.Tx, Seat) error { return nil }); err != nil {
		t.Errorf("another repository while R is held: %v", err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	waitErr := make(chan error, 1)
	go func() {
		waitErr <- m.WithLiveSeatClearance(wctx, acctX, seat.ID, repoR, func(context.Context, pgx.Tx, Seat) error { return nil })
	}()
	time.Sleep(50 * time.Millisecond)
	wcancel()
	select {
	case err := <-waitErr:
		if !errors.Is(err, ErrClearanceLockUnavailable) || !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled waiter = %v, want ErrClearanceLockUnavailable wrapping context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter did not return within 1s")
	}
	ccancel()
	close(release)
	if err := <-holdErr; err != nil {
		t.Errorf("holder whose caller was cancelled mid-fn = %v, want nil", err)
	}
}
