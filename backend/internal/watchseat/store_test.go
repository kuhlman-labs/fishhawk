package watchseat

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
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
