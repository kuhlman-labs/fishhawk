package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Tests for the watch all-stop decision-point notice audience (#6185 slice
// 3): unit tests over the seams first, then Postgres fixtures (the pg tests
// of this package carry no build tag). Tests that change a seam or bound are
// NOT parallel: every parallel test of the package resumes only after the
// sequential ones finish, so a restored package variable is never read
// concurrently.

// ---- Unit fakes ----

// fakeAudienceTx is a pgx.Tx double for the audience's savepoint: it records
// Exec statements and Rollback calls (with the context each rollback got).
// Every other method is the nil embedded interface and panics if reached.
type fakeAudienceTx struct {
	pgx.Tx
	execs           []string
	execErr         error
	rollbacks       int
	commits         int
	rollbackCtxErr  error
	rollbackHasDL   bool
	rollbackDLAfter time.Duration
	// rollbackErr is what Rollback returns (a closed connection, a cleanup
	// deadline): the cleanup was ATTEMPTED but did not succeed.
	rollbackErr error
}

func (f *fakeAudienceTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, sql)
	return pgconn.CommandTag{}, f.execErr
}

func (f *fakeAudienceTx) Rollback(ctx context.Context) error {
	f.rollbacks++
	f.rollbackCtxErr = ctx.Err()
	if dl, ok := ctx.Deadline(); ok {
		f.rollbackHasDL = true
		f.rollbackDLAfter = time.Until(dl)
	}
	return f.rollbackErr
}

func (f *fakeAudienceTx) Commit(context.Context) error {
	f.commits++
	return nil
}

// stubAudienceSeams restores every audience seam and bound when t ends.
func stubAudienceSeams(t *testing.T) {
	t.Helper()
	timeout, cleanup, limit, every := watchAllStopAudienceTimeout, watchAudienceCleanupTimeout, watchAudiencePageLimit, watchAudienceCheckEvery
	begin, guc, list, live, after := watchAudienceBeginSavepoint, watchAudienceTenantGUC, watchAudienceListRunsTx, watchAudienceLiveIDsTx, watchAudienceAfterPage
	rowSecurity := watchAudienceRowSecurity
	t.Cleanup(func() {
		watchAllStopAudienceTimeout, watchAudienceCleanupTimeout, watchAudiencePageLimit, watchAudienceCheckEvery = timeout, cleanup, limit, every
		watchAudienceBeginSavepoint, watchAudienceTenantGUC, watchAudienceListRunsTx, watchAudienceLiveIDsTx, watchAudienceAfterPage = begin, guc, list, live, after
		watchAudienceRowSecurity = rowSecurity
	})
}

// audienceUnit wires the seams to fakes: sp is the savepoint, src the
// non-terminal runs the pages return (in order), live the decision-point
// statement's answer.
type audienceUnit struct {
	outer     *fakeAudienceTx
	sp        *fakeAudienceTx
	filters   []run.ListRunsFilter
	liveCalls int
	liveAcct  []string
	gucCalls  int
	hooks     []string
	// rowSecurity is what the row_security reads answer, in call order (the
	// last value repeats); rowSecurityReads counts the reads.
	rowSecurity      []string
	rowSecurityErr   error
	rowSecurityReads int
}

func newAudienceUnit(t *testing.T, src, live []uuid.UUID) *audienceUnit {
	t.Helper()
	stubAudienceSeams(t)
	u := &audienceUnit{outer: &fakeAudienceTx{}, sp: &fakeAudienceTx{}}
	watchAudienceBeginSavepoint = func(context.Context, pgx.Tx) (pgx.Tx, error) { return u.sp, nil }
	watchAudienceTenantGUC = func(context.Context, pgx.Tx) (string, error) {
		u.gucCalls++
		return "", nil
	}
	watchAudienceListRunsTx = func(_ context.Context, _ pgx.Tx, f run.ListRunsFilter) ([]*run.Run, error) {
		u.filters = append(u.filters, f)
		// The terminal filter must be applied in SQL (before LIMIT/OFFSET):
		// a scan that pages every run and skips terminal ones in Go is
		// refused here, which is what separates the two.
		if !f.NonTerminal {
			return nil, errors.New("fake lister: NonTerminal not set; the terminal filter must be in SQL")
		}
		var out []*run.Run
		for i := f.Offset; i < len(src) && i < f.Offset+f.Limit; i++ {
			out = append(out, &run.Run{ID: src[i]})
		}
		return out, nil
	}
	watchAudienceLiveIDsTx = func(_ context.Context, _ pgx.Tx, _ string, acct string) ([]uuid.UUID, error) {
		u.liveCalls++
		u.liveAcct = append(u.liveAcct, acct)
		return slices.Clone(live), nil
	}
	watchAudienceAfterPage = func(_ context.Context, page int, last bool) {
		u.hooks = append(u.hooks, fmt.Sprintf("%d:%v", page, last))
	}
	u.rowSecurity = []string{"on"}
	watchAudienceRowSecurity = func(context.Context, pgx.Tx) (string, error) {
		i := min(u.rowSecurityReads, len(u.rowSecurity)-1)
		u.rowSecurityReads++
		if u.rowSecurityErr != nil && u.rowSecurityReads > 1 {
			return "", u.rowSecurityErr
		}
		return u.rowSecurity[i], nil
	}
	return u
}

func newIDs(n int) []uuid.UUID {
	out := make([]uuid.UUID, n)
	for i := range out {
		out[i] = uuid.New()
	}
	return out
}

const audienceTestRepo = "acme/audience"

// ---- Unit tests ----

func TestWatchAudience_PagesFilterNonTerminalInSQL(t *testing.T) {
	ids := newIDs(5)
	u := newAudienceUnit(t, ids, ids)
	watchAudiencePageLimit = 2

	aud, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	if !slices.Equal(aud.Runs, ids) || len(aud.Rescued) != 0 || len(aud.Dropped) != 0 {
		t.Fatalf("audience = %+v, want Runs = every paged run in page order, nothing rescued or dropped", aud)
	}
	if len(u.filters) != 3 {
		t.Fatalf("pages read = %d, want 3 (2, 2, then a short page of 1)", len(u.filters))
	}
	for i, f := range u.filters {
		if !f.NonTerminal || f.Repo != audienceTestRepo || f.AccountID != "" || f.Limit != 2 || f.Offset != 2*i {
			t.Errorf("page %d filter = %+v, want NonTerminal, repo %q, every account, limit 2, offset %d", i+1, f, audienceTestRepo, 2*i)
		}
	}
	if want := []string{"1:false", "2:false", "3:true"}; !slices.Equal(u.hooks, want) {
		t.Errorf("after-page hooks = %v, want %v", u.hooks, want)
	}
	if want := []string{"SET LOCAL row_security = off"}; !slices.Equal(u.sp.execs, want) {
		t.Errorf("untenanted savepoint statements = %v, want %v", u.sp.execs, want)
	}
	if u.gucCalls != 0 {
		t.Errorf("untenanted scope read the tenant GUC %d times, want 0", u.gucCalls)
	}
	if u.sp.rollbacks != 1 || u.sp.commits != 0 || u.outer.rollbacks != 0 {
		t.Errorf("savepoint rollbacks/commits = %d/%d, outer rollbacks = %d; want the audience savepoint always rolled back once, the act's tx untouched", u.sp.rollbacks, u.sp.commits, u.outer.rollbacks)
	}
}

func TestWatchAudience_PagesDeduplicateShiftedRuns(t *testing.T) {
	ids := newIDs(3)
	// Page 1 = [0 1]; page 2 = [1 2]: an insert between pages pushed run 1
	// onto the next page.
	u := newAudienceUnit(t, nil, ids)
	watchAudiencePageLimit = 2
	pages := [][]uuid.UUID{{ids[0], ids[1]}, {ids[1], ids[2]}, {}}
	watchAudienceListRunsTx = func(_ context.Context, _ pgx.Tx, f run.ListRunsFilter) ([]*run.Run, error) {
		p := pages[f.Offset/2]
		out := make([]*run.Run, 0, len(p))
		for _, id := range p {
			out = append(out, &run.Run{ID: id})
		}
		return out, nil
	}
	aud, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	if !slices.Equal(aud.Runs, ids) {
		t.Fatalf("Runs = %v, want %v once each", aud.Runs, ids)
	}
}

func TestWatchAudience_TenantGUCAbsentRefuses(t *testing.T) {
	partition := uuid.New()
	for _, c := range []struct {
		name   string
		guc    string
		gucErr error
	}{
		{"guc unset", "", nil},
		{"guc another account", uuid.NewString(), nil},
		{"guc read fails", "", errors.New("guc read failed")},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := newAudienceUnit(t, newIDs(1), nil)
			watchAudienceTenantGUC = func(context.Context, pgx.Tx) (string, error) {
				u.gucCalls++
				return c.guc, c.gucErr
			}
			_, err := watchAllStopAudienceTx(context.Background(), u.outer, &partition, audienceTestRepo)
			if !errors.Is(err, errWatchAudienceUnverifiable) {
				t.Fatalf("err = %v, want errWatchAudienceUnverifiable", err)
			}
			if c.gucErr != nil && !errors.Is(err, c.gucErr) {
				t.Errorf("err = %v, want the GUC read error wrapped", err)
			}
			if len(u.filters) != 0 || u.liveCalls != 0 {
				t.Errorf("pages read = %d, live statements = %d; want 0 and 0 (refused before any run read)", len(u.filters), u.liveCalls)
			}
			if u.gucCalls != 1 || u.sp.rollbacks != 1 {
				t.Errorf("GUC reads = %d, savepoint rollbacks = %d; want 1 and 1", u.gucCalls, u.sp.rollbacks)
			}
		})
	}
}

func TestWatchAudience_TenantedScopeReadsPartition(t *testing.T) {
	partition := uuid.New()
	ids := newIDs(2)
	u := newAudienceUnit(t, ids, ids)
	watchAudienceTenantGUC = func(context.Context, pgx.Tx) (string, error) { return partition.String(), nil }
	aud, err := watchAllStopAudienceTx(context.Background(), u.outer, &partition, audienceTestRepo)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	if !slices.Equal(aud.Runs, ids) {
		t.Fatalf("Runs = %v, want %v", aud.Runs, ids)
	}
	if len(u.sp.execs) != 0 {
		t.Errorf("tenanted scope issued %v, want no row_security change", u.sp.execs)
	}
	if u.filters[0].AccountID != partition.String() || !slices.Equal(u.liveAcct, []string{partition.String()}) {
		t.Errorf("page account = %q, live account = %v; want the stop's partition on both", u.filters[0].AccountID, u.liveAcct)
	}
}

func TestWatchAudience_ScopeSetupFailuresRefuse(t *testing.T) {
	t.Run("nil tx", func(t *testing.T) {
		u := newAudienceUnit(t, newIDs(1), nil)
		begun := 0
		watchAudienceBeginSavepoint = func(context.Context, pgx.Tx) (pgx.Tx, error) { begun++; return u.sp, nil }
		if _, err := watchAllStopAudienceTx(context.Background(), nil, nil, audienceTestRepo); !errors.Is(err, errWatchAudienceUnverifiable) {
			t.Fatalf("err = %v, want errWatchAudienceUnverifiable", err)
		}
		if begun != 0 || len(u.filters) != 0 {
			t.Errorf("savepoints = %d, pages = %d; want 0 and 0", begun, len(u.filters))
		}
	})
	t.Run("empty repo", func(t *testing.T) {
		// ListRunsFilter treats an empty Repo as every repository: refused
		// before any read rather than widened.
		u := newAudienceUnit(t, newIDs(1), nil)
		if _, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, ""); !errors.Is(err, errWatchAudienceUnverifiable) {
			t.Fatalf("err = %v, want errWatchAudienceUnverifiable", err)
		}
		if len(u.filters) != 0 || u.liveCalls != 0 || u.sp.rollbacks != 0 {
			t.Errorf("pages = %d, live = %d, savepoint rollbacks = %d; want nothing opened or read", len(u.filters), u.liveCalls, u.sp.rollbacks)
		}
	})
	t.Run("savepoint fails", func(t *testing.T) {
		u := newAudienceUnit(t, newIDs(1), nil)
		cause := errors.New("savepoint failed")
		watchAudienceBeginSavepoint = func(context.Context, pgx.Tx) (pgx.Tx, error) { return nil, cause }
		_, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
		if !errors.Is(err, errWatchAudienceUnverifiable) || !errors.Is(err, cause) {
			t.Fatalf("err = %v, want errWatchAudienceUnverifiable wrapping the savepoint error", err)
		}
		if len(u.filters) != 0 {
			t.Errorf("pages = %d, want 0", len(u.filters))
		}
	})
	t.Run("row_security off fails", func(t *testing.T) {
		u := newAudienceUnit(t, newIDs(1), nil)
		u.sp.execErr = errors.New("set failed")
		_, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
		if !errors.Is(err, errWatchAudienceUnverifiable) || !errors.Is(err, u.sp.execErr) {
			t.Fatalf("err = %v, want errWatchAudienceUnverifiable wrapping the SET error", err)
		}
		if len(u.filters) != 0 || u.sp.rollbacks != 1 {
			t.Errorf("pages = %d, savepoint rollbacks = %d; want 0 and 1", len(u.filters), u.sp.rollbacks)
		}
	})
}

func TestWatchAudience_ReadErrorRefuses(t *testing.T) {
	cause := errors.New("read failed")
	t.Run("page", func(t *testing.T) {
		u := newAudienceUnit(t, newIDs(5), newIDs(5))
		watchAudiencePageLimit = 2
		inner := watchAudienceListRunsTx
		watchAudienceListRunsTx = func(ctx context.Context, tx pgx.Tx, f run.ListRunsFilter) ([]*run.Run, error) {
			if f.Offset == 2 {
				return nil, cause
			}
			return inner(ctx, tx, f)
		}
		_, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
		if !errors.Is(err, errWatchAudienceUnverifiable) || !errors.Is(err, cause) {
			t.Fatalf("err = %v, want errWatchAudienceUnverifiable wrapping the page error", err)
		}
		if u.liveCalls != 0 || u.sp.rollbacks != 1 {
			t.Errorf("live statements = %d, savepoint rollbacks = %d; want 0 and 1", u.liveCalls, u.sp.rollbacks)
		}
	})
	t.Run("decision-point statement", func(t *testing.T) {
		u := newAudienceUnit(t, newIDs(1), nil)
		watchAudienceLiveIDsTx = func(context.Context, pgx.Tx, string, string) ([]uuid.UUID, error) { return nil, cause }
		_, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
		if !errors.Is(err, errWatchAudienceUnverifiable) || !errors.Is(err, cause) {
			t.Fatalf("err = %v, want errWatchAudienceUnverifiable wrapping the statement error", err)
		}
		if u.sp.rollbacks != 1 {
			t.Errorf("savepoint rollbacks = %d, want 1", u.sp.rollbacks)
		}
	})
}

func TestWatchAudience_DeadlineRefuses(t *testing.T) {
	u := newAudienceUnit(t, nil, nil)
	watchAllStopAudienceTimeout = 50 * time.Millisecond
	watchAudienceCleanupTimeout = 3 * time.Second
	watchAudienceListRunsTx = func(ctx context.Context, _ pgx.Tx, _ run.ListRunsFilter) ([]*run.Run, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	// The parent context is cancel-only: without the audience's own
	// deadline the scan ends only at this 2s cancel, with context.Canceled.
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(2*time.Second, cancel)
	defer timer.Stop()

	start := time.Now()
	_, err := watchAllStopAudienceTx(parent, u.outer, nil, audienceTestRepo)
	elapsed := time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("audience returned after %v, want within 1s of its 50ms bound", elapsed)
	}
	if !errors.Is(err, errWatchAudienceUnverifiable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want errWatchAudienceUnverifiable wrapping context.DeadlineExceeded", err)
	}
	// The savepoint rollback runs on a cleanup context that the scan's
	// deadline did not cancel, and that carries its own short deadline.
	if u.sp.rollbacks != 1 || u.sp.rollbackCtxErr != nil {
		t.Fatalf("savepoint rollbacks = %d, rollback ctx err = %v; want 1 on a live context", u.sp.rollbacks, u.sp.rollbackCtxErr)
	}
	if !u.sp.rollbackHasDL || u.sp.rollbackDLAfter > watchAudienceCleanupTimeout {
		t.Fatalf("rollback ctx deadline set = %v (in %v), want a deadline within the %v cleanup bound", u.sp.rollbackHasDL, u.sp.rollbackDLAfter, watchAudienceCleanupTimeout)
	}
}

// TestWatchAudience_FailedCleanupRefuses (6be6c2e9): after every read
// succeeded, a savepoint rollback that fails, or (untenanted) a row_security
// read after it that fails or does not match the value before the scan,
// refuses with errWatchAudienceUnverifiable and no audience. A clean cleanup
// still succeeds, and a tenanted scan never reads row_security.
// Counterfactual: discard the rollback error (`_ = sp.Rollback`) -> the
// "rollback fails" row returns a full audience; drop the comparison -> the
// "row_security not restored" row does.
func TestWatchAudience_FailedCleanupRefuses(t *testing.T) {
	ids := newIDs(3)
	cause := errors.New("conn closed during savepoint rollback")
	for _, tc := range []struct {
		name   string
		setup  func(u *audienceUnit)
		refuse bool
		cause  error
	}{
		{name: "clean cleanup", setup: func(*audienceUnit) {}},
		{name: "rollback fails", setup: func(u *audienceUnit) { u.sp.rollbackErr = cause }, refuse: true, cause: cause},
		{name: "row_security not restored", setup: func(u *audienceUnit) { u.rowSecurity = []string{"on", "off"} }, refuse: true},
		{name: "row_security read fails", setup: func(u *audienceUnit) { u.rowSecurityErr = cause }, refuse: true, cause: cause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newAudienceUnit(t, ids, ids)
			tc.setup(u)
			aud, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
			if u.sp.rollbacks != 1 || u.liveCalls != 1 {
				t.Fatalf("setup: rollbacks = %d, live statements = %d; want 1 and 1 (every read succeeded)", u.sp.rollbacks, u.liveCalls)
			}
			if !tc.refuse {
				if err != nil || len(aud.Runs) != len(ids) || u.rowSecurityReads != 2 {
					t.Fatalf("aud = %v, err = %v, row_security reads = %d; want %d runs, nil, 2 reads", aud.Runs, err, u.rowSecurityReads, len(ids))
				}
				return
			}
			if !errors.Is(err, errWatchAudienceUnverifiable) || len(aud.Runs) != 0 {
				t.Fatalf("aud = %v, err = %v; want errWatchAudienceUnverifiable and no audience", aud.Runs, err)
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("err = %v, want it to wrap %v", err, tc.cause)
			}
		})
	}
	t.Run("tenanted scan reads no row_security", func(t *testing.T) {
		u := newAudienceUnit(t, ids, ids)
		part := uuid.New()
		watchAudienceTenantGUC = func(context.Context, pgx.Tx) (string, error) { return part.String(), nil }
		if _, err := watchAllStopAudienceTx(context.Background(), u.outer, &part, audienceTestRepo); err != nil || u.rowSecurityReads != 0 {
			t.Fatalf("err = %v, row_security reads = %d; want nil and 0", err, u.rowSecurityReads)
		}
		u.sp.rollbackErr = cause
		if _, err := watchAllStopAudienceTx(context.Background(), u.outer, &part, audienceTestRepo); !errors.Is(err, errWatchAudienceUnverifiable) || !errors.Is(err, cause) {
			t.Fatalf("tenanted rollback failure: err = %v, want errWatchAudienceUnverifiable wrapping it", err)
		}
	})
}

// TestWatchAudience_DeadlineDuringReconcileRefuses (0a2a2ef0): the scan
// deadline expires after the decision-point statement returned its rows, so
// only the reconciliation walk is left to observe it. It stops and refuses
// with errWatchAudienceUnverifiable wrapping context.DeadlineExceeded.
// Counterfactual: make tick return nil -> a full audience comes back after
// the deadline.
func TestWatchAudience_DeadlineDuringReconcileRefuses(t *testing.T) {
	ids := newIDs(10)
	u := newAudienceUnit(t, ids, ids)
	watchAllStopAudienceTimeout = 50 * time.Millisecond
	watchAudienceCheckEvery = 4
	watchAudienceLiveIDsTx = func(ctx context.Context, _ pgx.Tx, _ string, _ string) ([]uuid.UUID, error) {
		u.liveCalls++
		<-ctx.Done() // the statement returns its rows just as the deadline fires
		return slices.Clone(ids), nil
	}
	aud, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
	if u.liveCalls != 1 {
		t.Fatalf("setup: live statements = %d, want 1", u.liveCalls)
	}
	if !errors.Is(err, errWatchAudienceUnverifiable) || !errors.Is(err, context.DeadlineExceeded) || len(aud.Runs) != 0 {
		t.Fatalf("aud = %v, err = %v; want errWatchAudienceUnverifiable wrapping context.DeadlineExceeded and no audience", aud.Runs, err)
	}
	if !strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("err = %v, want the refusal to name the reconcile step", err)
	}
}

func TestWatchAudience_TurnedTerminalExcluded(t *testing.T) {
	ids := newIDs(3)
	// Every page saw all three; the decision-point statement no longer lists
	// ids[1] (it turned terminal after its page).
	u := newAudienceUnit(t, ids, []uuid.UUID{ids[0], ids[2]})
	aud, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	if want := []uuid.UUID{ids[0], ids[2]}; !slices.Equal(aud.Runs, want) {
		t.Fatalf("Runs = %v, want %v", aud.Runs, want)
	}
	if !slices.Equal(aud.Dropped, []uuid.UUID{ids[1]}) || len(aud.Rescued) != 0 {
		t.Fatalf("Dropped = %v, Rescued = %v; want [%v] and none", aud.Dropped, aud.Rescued, ids[1])
	}
}

func TestWatchAudience_CreatedBeforeRescanIncluded(t *testing.T) {
	ids := newIDs(2)
	created := uuid.New()
	// No page saw `created`; the decision-point statement lists it first
	// (newest).
	u := newAudienceUnit(t, ids, []uuid.UUID{created, ids[0], ids[1]})
	aud, err := watchAllStopAudienceTx(context.Background(), u.outer, nil, audienceTestRepo)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	if want := []uuid.UUID{ids[0], ids[1], created}; !slices.Equal(aud.Runs, want) {
		t.Fatalf("Runs = %v, want paged order then rescued: %v", aud.Runs, want)
	}
	if !slices.Equal(aud.Rescued, []uuid.UUID{created}) || len(aud.Dropped) != 0 {
		t.Fatalf("Rescued = %v, Dropped = %v; want [%v] and none", aud.Rescued, aud.Dropped, created)
	}
}

// ---- Postgres fixtures ----

// audiencePG is a per-test database with one repository of runs.
type audiencePG struct {
	ctx  context.Context
	pool *pgxpool.Pool
	runs run.Repository
	repo string
}

func newAudiencePGOn(t *testing.T, pool *pgxpool.Pool) *audiencePG {
	t.Helper()
	return &audiencePG{
		ctx:  context.Background(),
		pool: pool,
		runs: run.NewPostgresRepository(pool),
		repo: "audience-org/repo-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
	}
}

// createRuns creates n runs of f.repo (repo when non-empty) in state st,
// owned by acct (nil = untenanted), in creation order.
func (f *audiencePG) createRuns(t *testing.T, n int, acct *uuid.UUID, st run.State) []uuid.UUID {
	t.Helper()
	return f.createRunsIn(t, f.repo, n, acct, st)
}

func (f *audiencePG) createRunsIn(t *testing.T, repo string, n int, acct *uuid.UUID, st run.State) []uuid.UUID {
	t.Helper()
	ids := make([]uuid.UUID, 0, n)
	for range n {
		r, err := f.runs.CreateRun(f.ctx, run.CreateRunParams{
			Repo: repo, WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
			TriggerSource: run.TriggerCLI, RunnerKind: run.RunnerKindLocal,
		})
		if err != nil {
			t.Fatalf("setup: CreateRun: %v", err)
		}
		if _, err := f.pool.Exec(f.ctx, `UPDATE runs SET account_id = $1, state = $2 WHERE id = $3`, acct, string(st), r.ID); err != nil {
			t.Fatalf("setup: set run account/state: %v", err)
		}
		ids = append(ids, r.ID)
	}
	return ids
}

func (f *audiencePG) setState(t *testing.T, id uuid.UUID, st run.State) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE runs SET state = $1 WHERE id = $2`, string(st), id); err != nil {
		t.Errorf("hook: set run state: %v", err)
	}
}

// newestFirst returns ids in the scan's order (created_at DESC, id DESC).
func (f *audiencePG) newestFirst(t *testing.T, ids []uuid.UUID) []uuid.UUID {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT id FROM runs WHERE id = ANY($1) ORDER BY created_at DESC, id DESC`, ids)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// boundNonTerminal is the INDEPENDENT expectation: every run of f.repo whose
// state is not terminal (run.State.IsTerminal) and that a stop in partition
// binds (allstop.Binds), read with no filter in SQL.
func (f *audiencePG) boundNonTerminal(t *testing.T, partition *uuid.UUID) map[uuid.UUID]bool {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT id, state, account_id FROM runs WHERE repo = $1`, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID]bool{}
	for rows.Next() {
		var (
			id    uuid.UUID
			state string
			acct  *uuid.UUID
		)
		if err := rows.Scan(&id, &state, &acct); err != nil {
			t.Fatal(err)
		}
		if !run.State(state).IsTerminal() && allstop.Binds(partition, acct) {
			out[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// assertAudienceIs fails unless runs is exactly want, each run once.
func assertAudienceIs(t *testing.T, runs []uuid.UUID, want map[uuid.UUID]bool) {
	t.Helper()
	got := map[uuid.UUID]bool{}
	for _, id := range runs {
		if got[id] {
			t.Errorf("audience lists %v twice", id)
		}
		got[id] = true
	}
	for id := range want {
		if !got[id] {
			t.Errorf("audience misses non-terminal bound run %v", id)
		}
	}
	for id := range got {
		if !want[id] {
			t.Errorf("audience lists %v, which is terminal or not bound", id)
		}
	}
	if t.Failed() {
		t.Fatalf("audience (%d runs) != the bound non-terminal set (%d runs)", len(got), len(want))
	}
}

// applyAudience runs the audience exactly as the watch verbs do: as
// allstop.Store.Apply's InLock on the act's transaction (tenant set to the
// partition), under the record lock, then a real engage decide and COMMIT.
func (f *audiencePG) applyAudience(t *testing.T, partition *uuid.UUID) (watchAudience, error) {
	t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if partition != nil {
		if err := postgres.SetTenant(f.ctx, tx, partition.String()); err != nil {
			t.Fatal(err)
		}
	}
	var aud watchAudience
	_, err = allstop.NewStore(f.pool).Apply(f.ctx, audienceApplyParams(partition, f.repo, tx, func(ctx context.Context, ltx pgx.Tx) error {
		var aerr error
		aud, aerr = watchAllStopAudienceTx(ctx, ltx, partition, f.repo)
		return aerr
	}), audienceEngage(partition, f.repo))
	if err != nil {
		return aud, err
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatalf("commit the act: %v", err)
	}
	return aud, nil
}

func audienceApplyParams(partition *uuid.UUID, repo string, tx pgx.Tx, inLock func(context.Context, pgx.Tx) error) allstop.ApplyParams {
	return allstop.ApplyParams{Partition: partition, Repo: repo, Actor: "github:captain", ActorKind: audit.ActorUser,
		Timestamp: time.Now().UTC(), Tx: tx, InLock: inLock}
}

func audienceEngage(partition *uuid.UUID, repo string) func(allstop.State) (allstop.Event, error) {
	return func(s allstop.State) (allstop.Event, error) {
		return allstop.Engage(s, allstop.EngageInput{Repo: repo, Actor: "github:captain", ActorKind: "user",
			Partition: partition, Reason: "audience fixture", Now: time.Now()})
	}
}

// F0: more runs than any page, live and terminal interleaved across three
// accounts and another repository.
func TestWatchAudiencePG_MoreThan200Runs(t *testing.T) {
	stubAudienceSeams(t)
	watchAudiencePageLimit = 50
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	a, b := seedPGAccount(t, f.pool), seedPGAccount(t, f.pool)
	for i := range 10 {
		f.createRuns(t, 10, nil, run.StatePending)
		f.createRuns(t, 8, &a, run.StateRunning)
		f.createRuns(t, 5, &b, run.StatePending)
		f.createRuns(t, 2, []*uuid.UUID{nil, &a}[i%2], []run.State{run.StateSucceeded, run.StateFailed, run.StateCancelled}[i%3])
	}
	f.createRunsIn(t, "audience-org/other", 3, nil, run.StatePending)
	pages := 0
	watchAudienceAfterPage = func(_ context.Context, _ int, _ bool) { pages++ }

	aud, err := f.applyAudience(t, nil)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	want := f.boundNonTerminal(t, nil)
	if len(want) != 230 {
		t.Fatalf("setup: %d live bound runs, want 230", len(want))
	}
	assertAudienceIs(t, aud.Runs, want)
	if len(aud.Rescued) != 0 || len(aud.Dropped) != 0 || pages != 5 {
		t.Fatalf("Rescued %d, Dropped %d, pages %d; want 0, 0 and 5 (4 full pages of 50, then 30)", len(aud.Rescued), len(aud.Dropped), pages)
	}

	// The tenanted stop of account A binds A's and the untenanted runs only.
	audA, err := f.applyAudience(t, &a)
	if err != nil {
		t.Fatalf("tenanted audience: %v", err)
	}
	assertAudienceIs(t, audA.Runs, f.boundNonTerminal(t, &a))
}

// F0b: an open run behind more newer terminal runs than a page holds is
// still on the first page, because the terminal filter runs in SQL before
// LIMIT/OFFSET; nothing is paged only to be dropped.
func TestWatchAudiencePG_LiveRunBehindNewerTerminalPage(t *testing.T) {
	stubAudienceSeams(t)
	watchAudiencePageLimit = 2
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	old := f.createRuns(t, 1, nil, run.StatePending)
	f.createRuns(t, 5, nil, run.StateSucceeded)

	aud, err := f.applyAudience(t, nil)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	if !slices.Equal(aud.Runs, old) || len(aud.Rescued) != 0 || len(aud.Dropped) != 0 {
		t.Fatalf("audience = %+v, want Runs = [%v] from the first page, nothing rescued or dropped", aud, old[0])
	}
}

// F1: a run created after the LAST page (from another connection, before
// the decision-point statement) is in the audience, as rescued: no page saw
// it.
func TestWatchAudiencePG_CreatedBeforeRescanIncluded(t *testing.T) {
	stubAudienceSeams(t)
	watchAudiencePageLimit = 2
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	f.createRuns(t, 3, nil, run.StatePending)
	var created []uuid.UUID
	watchAudienceAfterPage = func(_ context.Context, _ int, last bool) {
		if last && created == nil {
			created = f.createRuns(t, 1, nil, run.StatePending)
		}
	}

	aud, err := f.applyAudience(t, nil)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	if len(created) != 1 {
		t.Fatal("setup: the last-page hook never ran")
	}
	assertAudienceIs(t, aud.Runs, f.boundNonTerminal(t, nil))
	if !slices.Equal(aud.Rescued, created) || len(aud.Dropped) != 0 {
		t.Fatalf("Rescued = %v, Dropped = %v; want the created run %v rescued, nothing dropped", aud.Rescued, aud.Dropped, created[0])
	}
}

// F2: N = page size, so page 2 is empty whether or not a run turns
// terminal; a run page 1 saw turns terminal after page 1 and is dropped.
// Isolates the decision-point FILTER: nothing is rescued.
func TestWatchAudiencePG_TurnedTerminalBetweenPagesExcluded(t *testing.T) {
	stubAudienceSeams(t)
	watchAudiencePageLimit = 2
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	order := f.newestFirst(t, f.createRuns(t, 2, nil, run.StatePending))
	failed := order[1]
	watchAudienceAfterPage = func(_ context.Context, page int, _ bool) {
		if page == 1 {
			f.setState(t, failed, run.StateFailed)
		}
	}

	aud, err := f.applyAudience(t, nil)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	assertAudienceIs(t, aud.Runs, f.boundNonTerminal(t, nil))
	if !slices.Equal(aud.Dropped, []uuid.UUID{failed}) || len(aud.Rescued) != 0 {
		t.Fatalf("Dropped = %v, Rescued = %v; want the failed run %v dropped, nothing rescued", aud.Dropped, aud.Rescued, failed)
	}
}

// F3: N = page size + 1; the newest run turns terminal after page 1, so the
// OFFSET shifts and page 2 skips the oldest run. The re-scan rescues it.
func TestWatchAudiencePG_TerminalShiftRescued(t *testing.T) {
	stubAudienceSeams(t)
	watchAudiencePageLimit = 2
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	order := f.newestFirst(t, f.createRuns(t, 3, nil, run.StatePending))
	newest, oldest := order[0], order[2]
	watchAudienceAfterPage = func(_ context.Context, page int, _ bool) {
		if page == 1 {
			f.setState(t, newest, run.StateFailed)
		}
	}

	aud, err := f.applyAudience(t, nil)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	assertAudienceIs(t, aud.Runs, f.boundNonTerminal(t, nil))
	if !slices.Equal(aud.Rescued, []uuid.UUID{oldest}) || !slices.Equal(aud.Dropped, []uuid.UUID{newest}) {
		t.Fatalf("Rescued = %v, Dropped = %v; want [%v] rescued and [%v] dropped", aud.Rescued, aud.Dropped, oldest, newest)
	}
}

// newAudienceProbePool creates a per-test NOSUPERUSER NOBYPASSRLS login role
// granted SELECT and returns a pool connected as it (the restart_blockers
// and allstop probe shape).
func newAudienceProbePool(ctx context.Context, t *testing.T, admin *pgxpool.Pool, dbURL string) *pgxpool.Pool {
	t.Helper()
	role := "fh_aud_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const password = "fishhawk-aud-probe"
	for _, stmt := range []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS", role, password),
		"GRANT USAGE ON SCHEMA public TO " + role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA public TO " + role,
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup: %s: %v", strings.Fields(stmt)[0], err)
		}
	}
	t.Cleanup(func() {
		cctx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		conn, err := pgx.Connect(cctx, dbURL)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(cctx) }()
		_, _ = conn.Exec(cctx, "DROP OWNED BY "+role)
		_, _ = conn.Exec(cctx, "DROP ROLE IF EXISTS "+role)
	})
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	probe, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("setup: connect probe pool: %v", err)
	}
	t.Cleanup(probe.Close)
	var super, bypass bool
	if err := probe.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil {
		t.Fatal(err)
	}
	if super || bypass {
		t.Fatalf("setup: probe rolsuper=%v rolbypassrls=%v, RLS would not engage", super, bypass)
	}
	return probe
}

// probeFixture is an admin-seeded database plus a probe pool, with runs of
// account A, account B and untenanted runs in one repository.
type probeFixture struct {
	*audiencePG
	probe *pgxpool.Pool
	a, b  uuid.UUID
}

func newProbeFixture(t *testing.T) *probeFixture {
	t.Helper()
	ctx := context.Background()
	dbURL := pgtest.NewURL(t)
	admin, err := postgres.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("setup: connect admin pool: %v", err)
	}
	t.Cleanup(admin.Close)
	f := &probeFixture{audiencePG: newAudiencePGOn(t, admin)}
	f.a, f.b = seedPGAccount(t, admin), seedPGAccount(t, admin)
	f.createRuns(t, 2, &f.a, run.StatePending)
	f.createRuns(t, 1, nil, run.StateRunning)
	f.createRuns(t, 1, &f.b, run.StatePending)
	f.createRuns(t, 1, &f.a, run.StateSucceeded)
	f.probe = newAudienceProbePool(ctx, t, admin, dbURL)
	return f
}

// actTx opens an act transaction on pool, scoped to partition when set.
func actTx(t *testing.T, pool *pgxpool.Pool, partition *uuid.UUID) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if partition != nil {
		if err := postgres.SetTenant(ctx, tx, partition.String()); err != nil {
			t.Fatal(err)
		}
	}
	return tx
}

// countListCalls wraps the page seam to count page reads attempted.
func countListCalls() *atomic.Int32 {
	var n atomic.Int32
	inner := watchAudienceListRunsTx
	watchAudienceListRunsTx = func(ctx context.Context, tx pgx.Tx, f run.ListRunsFilter) ([]*run.Run, error) {
		n.Add(1)
		return inner(ctx, tx, f)
	}
	return &n
}

// An untenanted stop needs every account's runs. Under an RLS-enforced role
// the read RAISES (row_security = off) instead of silently returning only
// the NULL-account run, so the audience refuses.
func TestWatchAudiencePG_ProbeRoleUntenantedErrors(t *testing.T) {
	stubAudienceSeams(t)
	f := newProbeFixture(t)
	calls := countListCalls()
	tx := actTx(t, f.probe, nil)

	aud, err := watchAllStopAudienceTx(context.Background(), tx, nil, f.repo)
	if !errors.Is(err, errWatchAudienceUnverifiable) {
		t.Fatalf("audience = %+v, err = %v; want errWatchAudienceUnverifiable (the probe can see only untenanted runs)", aud, err)
	}
	if !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("err = %v, want the runs read to raise under row_security = off", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("page reads attempted = %d, want 1 (the scan started and its read raised)", calls.Load())
	}
}

// A tenanted stop binds its own partition's runs plus the untenanted ones,
// exactly what the 0057 policy shows the probe under app.account_id = A.
func TestWatchAudiencePG_ProbeRoleTenantedComplete(t *testing.T) {
	stubAudienceSeams(t)
	watchAudiencePageLimit = 2
	f := newProbeFixture(t)
	tx := actTx(t, f.probe, &f.a)

	aud, err := watchAllStopAudienceTx(context.Background(), tx, &f.a, f.repo)
	if err != nil {
		t.Fatalf("audience: %v", err)
	}
	want := f.boundNonTerminal(t, &f.a)
	if len(want) != 3 {
		t.Fatalf("setup: %d runs bound by A's stop, want 3", len(want))
	}
	assertAudienceIs(t, aud.Runs, want)
}

// A tenanted stop on a transaction not scoped to its partition is refused
// before any run is read, on a real transaction.
func TestWatchAudiencePG_NoGUCRefuses(t *testing.T) {
	stubAudienceSeams(t)
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	a, b := seedPGAccount(t, f.pool), seedPGAccount(t, f.pool)
	f.createRuns(t, 1, &a, run.StatePending)
	calls := countListCalls()
	for _, c := range []struct {
		name string
		guc  *uuid.UUID
	}{{"no tenant", nil}, {"another tenant", &b}} {
		tx := actTx(t, f.pool, c.guc)
		_, err := watchAllStopAudienceTx(context.Background(), tx, &a, f.repo)
		if !errors.Is(err, errWatchAudienceUnverifiable) {
			t.Errorf("%s: err = %v, want errWatchAudienceUnverifiable", c.name, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("page reads = %d, want 0", calls.Load())
	}
}

const rowSecuritySQL = `SELECT current_setting('row_security')`

func readRowSecurity(t *testing.T, tx pgx.Tx) string {
	t.Helper()
	var v string
	if err := tx.QueryRow(context.Background(), rowSecuritySQL).Scan(&v); err != nil {
		t.Fatalf("read row_security on the still-open act transaction: %v", err)
	}
	return v
}

// The audience's SET LOCAL row_security = off never outlives the scan: the
// value read on the STILL-OPEN act transaction after the audience returns
// equals the value before it, on success and after the probe-role error.
func TestWatchAudiencePG_SavepointRestoresRowSecurity(t *testing.T) {
	stubAudienceSeams(t)
	f := newProbeFixture(t)
	for _, c := range []struct {
		name      string
		pool      *pgxpool.Pool
		partition *uuid.UUID
		wantErr   bool
	}{
		{"admin untenanted", f.pool, nil, false},
		{"admin tenanted", f.pool, &f.a, false},
		{"probe untenanted", f.probe, nil, true},
		{"probe tenanted", f.probe, &f.a, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tx := actTx(t, c.pool, c.partition)
			before := readRowSecurity(t, tx)
			if before != "on" {
				t.Fatalf("setup: row_security = %q before the audience, want on", before)
			}
			_, err := watchAllStopAudienceTx(context.Background(), tx, c.partition, f.repo)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error = %v", err, c.wantErr)
			}
			if after := readRowSecurity(t, tx); after != before {
				t.Fatalf("row_security on the act transaction after the audience = %q, want %q (restored)", after, before)
			}
		})
	}
	// Through Apply, as the watch verbs call it: after Apply has decided and
	// appended (its own savepoint RELEASED), the still-open act transaction
	// reads row_security on.
	t.Run("admin untenanted through Apply", func(t *testing.T) {
		tx := actTx(t, f.pool, nil)
		_, err := allstop.NewStore(f.pool).Apply(context.Background(), audienceApplyParams(nil, f.repo, tx, func(ctx context.Context, ltx pgx.Tx) error {
			_, aerr := watchAllStopAudienceTx(ctx, ltx, nil, f.repo)
			return aerr
		}), audienceEngage(nil, f.repo))
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if after := readRowSecurity(t, tx); after != "on" {
			t.Fatalf("row_security on the act transaction after Apply = %q, want on", after)
		}
	})
}

// rollbackFailsTx is a real savepoint whose Rollback DOES roll back (the act
// transaction stays usable) and then reports err, as a cleanup that timed
// out after the server applied it would.
type rollbackFailsTx struct {
	pgx.Tx
	err error
}

func (r *rollbackFailsTx) Rollback(ctx context.Context) error {
	_ = r.Tx.Rollback(ctx)
	return r.err
}

// TestWatchAudiencePG_FailedCleanupNeverDecides (6be6c2e9): on a real act
// transaction through allstop.Store.Apply, every audience read succeeds,
// then the audience savepoint's rollback reports an error (or row_security
// reads back changed). Apply returns errWatchAudienceUnverifiable, decide
// never runs, and the committed act transaction holds no engage row.
// Counterfactual: discard the rollback error -> decide runs and the engage
// is appended.
func TestWatchAudiencePG_FailedCleanupNeverDecides(t *testing.T) {
	stubAudienceSeams(t)
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	f.createRuns(t, 2, nil, run.StateRunning)
	cause := errors.New("savepoint rollback: conn closed")
	for name, inject := range map[string]func(){
		"rollback fails": func() {
			watchAudienceBeginSavepoint = func(ctx context.Context, tx pgx.Tx) (pgx.Tx, error) {
				sp, err := tx.Begin(ctx)
				if err != nil {
					return nil, err
				}
				return &rollbackFailsTx{Tx: sp, err: cause}, nil
			}
		},
		"row_security not restored": func() {
			reads := 0
			watchAudienceRowSecurity = func(ctx context.Context, tx pgx.Tx) (string, error) {
				reads++
				if reads > 1 {
					return "off", nil
				}
				return readWatchAudienceRowSecurity(ctx, tx)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			stubAudienceSeams(t)
			inject()
			tx := actTx(t, f.pool, nil)
			decided := 0
			_, err := allstop.NewStore(f.pool).Apply(f.ctx, audienceApplyParams(nil, f.repo, tx, func(ctx context.Context, ltx pgx.Tx) error {
				_, aerr := watchAllStopAudienceTx(ctx, ltx, nil, f.repo)
				return aerr
			}), func(st allstop.State) (allstop.Event, error) {
				decided++
				return audienceEngage(nil, f.repo)(st)
			})
			if !errors.Is(err, errWatchAudienceUnverifiable) || decided != 0 {
				t.Fatalf("Apply err = %v, decide calls = %d; want errWatchAudienceUnverifiable and 0", err, decided)
			}
			if err := tx.Commit(f.ctx); err != nil {
				t.Fatalf("commit the act transaction: %v", err)
			}
			var n int
			if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_entries WHERE category = $1`, allstop.CategoryEngaged).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Fatalf("engage rows after a refused cleanup = %d, want 0", n)
			}
		})
	}
}

// advisoryWaiters counts ungranted advisory locks in this test's database.
func advisoryWaiters(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitAdvisoryWaiters(t *testing.T, pool *pgxpool.Pool, want int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for advisoryWaiters(t, pool) != want {
		if time.Now().After(deadline) {
			t.Fatalf("advisory lock waiters never reached %d", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Rolling the audience's savepoint back keeps the record lock, which was
// taken before it: a second Apply on the same partition and repository
// waits after the audience returns, after the first Apply returns, and
// until the act transaction COMMITs.
func TestWatchAudiencePG_SavepointKeepsRecordLock(t *testing.T) {
	stubAudienceSeams(t)
	f := newAudiencePGOn(t, pgtest.NewPool(t))
	f.createRuns(t, 2, nil, run.StatePending)
	ctx := context.Background()
	store := allstop.NewStore(f.pool)

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })

	audienceDone := make(chan struct{})
	proceed := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := store.Apply(ctx, audienceApplyParams(nil, f.repo, tx, func(ctx context.Context, ltx pgx.Tx) error {
			aud, aerr := watchAllStopAudienceTx(ctx, ltx, nil, f.repo)
			if aerr == nil && len(aud.Runs) != 2 {
				aerr = fmt.Errorf("audience = %v, want 2 runs", aud.Runs)
			}
			close(audienceDone)
			<-proceed
			return aerr
		}), audienceEngage(nil, f.repo))
		first <- err
	}()
	select {
	case <-audienceDone:
	case <-time.After(30 * time.Second):
		close(proceed)
		t.Fatal("the first Apply's audience never returned")
	}

	var secondInLock atomic.Bool
	second := make(chan error, 1)
	go func() {
		_, err := store.Apply(ctx, audienceApplyParams(nil, f.repo, nil, func(context.Context, pgx.Tx) error {
			secondInLock.Store(true)
			return nil
		}), audienceEngage(nil, f.repo))
		second <- err
	}()
	// After the audience's savepoint rollback, still inside the lock window.
	waitAdvisoryWaiters(t, f.pool, 1)
	if secondInLock.Load() {
		close(proceed)
		t.Fatal("the second Apply ran under the record lock after the audience's savepoint rollback")
	}
	close(proceed)
	if err := <-first; err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	// The first Apply returned; its transaction is still open.
	if advisoryWaiters(t, f.pool) != 1 || secondInLock.Load() {
		t.Fatal("the record lock was released before the act transaction ended")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the act: %v", err)
	}
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second Apply: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the second Apply never ran after the commit")
	}
	if !secondInLock.Load() {
		t.Fatal("the second Apply's InLock never ran")
	}
}
