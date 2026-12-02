package mergequeue

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// prNumberOfURL is the test's pull-request number parser: the number after
// "/pull/", ignoring any trailing path (the server passes
// parsePRNumberFromURL, which has the same shape).
func prNumberOfURL(url string) int {
	i := strings.Index(url, "/pull/")
	if i < 0 {
		return 0
	}
	rest := url[i+len("/pull/"):]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		rest = rest[:j]
	}
	n, _ := strconv.Atoi(rest)
	return n
}

func prURL(n int64) string {
	return "https://github.com/" + testRepo + "/pull/" + strconv.FormatInt(n, 10)
}

func (f *fixture) openReq(base Base, pr int64) OpenWindowRequest {
	return OpenWindowRequest{Base: base, PRNumber: pr, PRURL: prURL(pr), OpenedBy: "operator:alice",
		WaitBound: 30 * time.Minute, OpenBound: 15 * time.Minute, PRNumberOf: prNumberOfURL}
}

func (f *fixture) openWindow(base Base, pr int64) MergeWindow {
	f.t.Helper()
	w, err := f.store.OpenMergeWindow(context.Background(), f.openReq(base, pr))
	if err != nil {
		f.t.Fatalf("OpenMergeWindow(%s, %d): %v", base.BaseRef, pr, err)
	}
	return w
}

func (f *fixture) readWindow(id uuid.UUID) MergeWindow {
	f.t.Helper()
	w, err := scanWindow(f.pool.QueryRow(context.Background(), `SELECT `+windowCols+` FROM merge_windows WHERE id = $1`, id))
	if err != nil {
		f.t.Fatalf("read window %s: %v", id, err)
	}
	return w
}

func (f *fixture) countWindows(where string, args ...any) int {
	f.t.Helper()
	return f.countWhere("merge_windows", where, args...)
}

func (f *fixture) tryTakeEffect(id uuid.UUID) TakeEffectResult {
	f.t.Helper()
	res, err := f.store.TryTakeEffect(context.Background(), id, nil)
	if err != nil {
		f.t.Fatalf("TryTakeEffect: %v", err)
	}
	return res
}

func TestOpenMergeWindow_SecondOpenRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 7)
	if w.ID == uuid.Nil || !w.Standing() || w.InEffect() || w.OpenedBy != "operator:alice" || w.WaitBound != 30*time.Minute {
		t.Fatalf("opened window = %+v, want a standing waiting window", w)
	}
	_, err := f.store.OpenMergeWindow(ctx, f.openReq(mainBase(), 8))
	if !errors.Is(err, ErrMergeWindowExists) {
		t.Fatalf("second open err = %v, want ErrMergeWindowExists", err)
	}
	if n := f.countWindows("repo = $1 AND base_ref = 'main'", testRepo); n != 1 {
		t.Fatalf("windows on main = %d, want 1", n)
	}
	// Another base opens independently.
	f.openWindow(Base{Repo: testRepo, BaseRef: "release"}, 8)
	// A closed window frees its base.
	if _, closed, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{Repo: testRepo}, "operator:bob", nil); err != nil || !closed {
		t.Fatalf("release = closed %v, err %v", closed, err)
	}
	f.openWindow(mainBase(), 9)
}

// TestOpenMergeWindow_InstallationScope pins the persistence boundary of the
// window's credential scope: the zero scope stores NULL and reads back zero, a
// GitHub installation scope round-trips through the BIGINT column, and a
// scope that is not a positive GitHub installation id is refused before
// anything is written.
func TestOpenMergeWindow_InstallationScope(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	w := f.openWindow(mainBase(), 7)
	if !w.Installation.IsZero() {
		t.Fatalf("zero-scope window Installation = %q, want the zero scope", w.Installation.Ref())
	}
	if n := f.countWindows("id = $1 AND installation_id IS NULL", w.ID); n != 1 {
		t.Fatalf("zero-scope window installation_id IS NULL rows = %d, want 1", n)
	}
	if _, _, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{Repo: testRepo}, "operator:alice", nil); err != nil {
		t.Fatalf("release: %v", err)
	}

	req := f.openReq(mainBase(), 8)
	req.Installation = forge.FromGitHubInstallationID(12345)
	w, err := f.store.OpenMergeWindow(ctx, req)
	if err != nil {
		t.Fatalf("OpenMergeWindow with an installation scope: %v", err)
	}
	if w.Installation != forge.FromGitHubInstallationID(12345) {
		t.Fatalf("returned Installation = %q, want 12345", w.Installation.Ref())
	}
	if got := f.readWindow(w.ID).Installation; got != forge.FromGitHubInstallationID(12345) {
		t.Fatalf("re-read Installation = %q, want 12345", got.Ref())
	}
	if n := f.countWindows("id = $1 AND installation_id = 12345", w.ID); n != 1 {
		t.Fatalf("installation_id = 12345 rows = %d, want 1", n)
	}
	if _, _, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{Repo: testRepo}, "operator:alice", nil); err != nil {
		t.Fatalf("release: %v", err)
	}

	for _, ref := range []string{"gitlab:group/project", "0", "-5"} {
		req := f.openReq(mainBase(), 9)
		req.Installation = forge.FromRef(ref)
		if _, err := f.store.OpenMergeWindow(ctx, req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("open with installation ref %q err = %v, want ErrInvalidRequest", ref, err)
		}
	}
	if n := f.countWindows("closed_at IS NULL"); n != 0 {
		t.Fatalf("standing windows after refused opens = %d, want 0", n)
	}
}

func TestOpenMergeWindow_PRHasRunByNumber(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// A non-terminal run whose recorded URL differs textually from the
	// canonical one: only the parsed number matches it.
	runID := f.run()
	f.exec(`UPDATE runs SET pull_request_url = $2 WHERE id = $1`, runID, prURL(42)+"/files")
	_, err := f.store.OpenMergeWindow(ctx, f.openReq(mainBase(), 42))
	if !errors.Is(err, ErrMergeWindowPRHasRun) {
		t.Fatalf("open for PR 42 with a running run = %v, want ErrMergeWindowPRHasRun", err)
	}
	if n := f.countWindows("true"); n != 0 {
		t.Fatalf("windows after refusal = %d, want 0", n)
	}

	// Terminal with only a settled entry: admitted.
	f.exec(`UPDATE runs SET state = 'succeeded' WHERE id = $1`, runID)
	settled := uuid.New()
	f.seed(settled, runID, StateHeld, time.Minute)
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'merged', settled_at = clock_timestamp() WHERE id = $1`, settled)
	w := f.openWindow(mainBase(), 42)
	if _, _, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{Repo: testRepo}, "operator:alice", nil); err != nil {
		t.Fatalf("release: %v", err)
	}

	// Terminal with an ACTIVE entry: refused.
	active := f.run()
	f.exec(`UPDATE runs SET pull_request_url = $2, state = 'failed' WHERE id = $1`, active, prURL(43))
	f.seed(uuid.New(), active, StateHeld, time.Minute)
	if _, err := f.store.OpenMergeWindow(ctx, f.openReq(mainBase(), 43)); !errors.Is(err, ErrMergeWindowPRHasRun) {
		t.Fatalf("open for PR 43 with an active entry = %v, want ErrMergeWindowPRHasRun", err)
	}

	// A run in another repository with PR 44 does not match.
	other := f.run()
	f.exec(`UPDATE runs SET repo = 'other/repo', pull_request_url = 'https://github.com/other/repo/pull/44' WHERE id = $1`, other)
	f.openWindow(mainBase(), 44)
}

// ---- take-effect blockers: each fixture holds exactly ONE blocker ----

func (f *fixture) liveEntry(phase Phase, intent bool) uuid.UUID {
	f.t.Helper()
	id := f.seedTrainEntry(StateLive, time.Minute)
	f.exec(`UPDATE merge_candidate_queue_entries SET phase = $2,
  merge_intent_at = CASE WHEN $3::bool THEN clock_timestamp() END WHERE id = $1`, id, string(phase), intent)
	return id
}

func (f *fixture) expectBlocked(w MergeWindow, check func(TakeEffectBlockers) bool, name string) {
	f.t.Helper()
	res := f.tryTakeEffect(w.ID)
	if res.TookEffect || !check(res.Blockers) {
		f.t.Fatalf("TryTakeEffect = took %v, blockers %+v; want blocked by %s", res.TookEffect, res.Blockers, name)
	}
	if got := f.readWindow(w.ID); got.EffectiveAt != nil {
		f.t.Fatalf("effective_at = %v after a blocked take-effect, want NULL", got.EffectiveAt)
	}
}

func (f *fixture) expectEffect(w MergeWindow) {
	f.t.Helper()
	res := f.tryTakeEffect(w.ID)
	if !res.TookEffect || res.Blockers.Any() {
		f.t.Fatalf("TryTakeEffect = took %v, blockers %v; want it to take effect", res.TookEffect, res.Blockers.Names())
	}
	if got := f.readWindow(w.ID); got.EffectiveAt == nil {
		f.t.Fatal("effective_at is NULL after take-effect")
	}
}

func runningPass(b TakeEffectBlockers) bool { return b.RunningPass }

func TestMergeWindowTakeEffect_RunningPassBlocks(t *testing.T) {
	t.Run("verifying entry", func(t *testing.T) {
		f := newFixture(t)
		f.liveEntry(PhaseVerifying, false)
		f.expectBlocked(f.openWindow(mainBase(), 1), runningPass, "running_pass")
	})
	t.Run("verifying candidate with a started pass", func(t *testing.T) {
		f := newFixture(t)
		tr := f.seedTrainRow(mainBase())
		cand := f.seedCandidate(tr, f.seedTrainEntry(StateHeld, time.Minute), 1, "verifying")
		f.exec(`UPDATE merge_queue_candidates SET pass_started_at = clock_timestamp() WHERE id = $1`, cand)
		f.expectBlocked(f.openWindow(mainBase(), 1), runningPass, "running_pass")
	})
	t.Run("unsettled trigger on a passed entry", func(t *testing.T) {
		// C2: a started pass is visible from its trigger append until it
		// settles, whatever the entry's phase.
		f := newFixture(t)
		e := f.liveEntry(PhasePassed, false)
		runID := f.runOf(e)
		auditRepo := audit.NewPostgresRepository(f.pool)
		appendRow := func(category, cause string) {
			t.Helper()
			payload, _ := json.Marshal(map[string]string{"cause": cause})
			if _, err := auditRepo.Append(context.Background(), audit.AppendParams{RunID: &runID, Category: category, Payload: payload}); err != nil {
				t.Fatalf("append %s: %v", category, err)
			}
		}
		appendRow("stage_merge_candidate_verify_triggered", "base_advance")
		w := f.openWindow(mainBase(), 1)
		f.expectBlocked(w, runningPass, "running_pass (live trigger)")
		appendRow("merge_candidate_verified", "")
		f.expectEffect(w)
	})
	t.Run("fan_in trigger does not block", func(t *testing.T) {
		f := newFixture(t)
		e := f.liveEntry(PhasePassed, false)
		runID := f.runOf(e)
		payload, _ := json.Marshal(map[string]string{"cause": "fan_in"})
		if _, err := audit.NewPostgresRepository(f.pool).Append(context.Background(), audit.AppendParams{
			RunID: &runID, Category: "stage_merge_candidate_verify_triggered", Payload: payload}); err != nil {
			t.Fatalf("append: %v", err)
		}
		f.expectEffect(f.openWindow(mainBase(), 1))
	})
}

func TestMergeWindowTakeEffect_LandingHeadBlocks(t *testing.T) {
	f := newFixture(t)
	f.liveEntry(PhasePassed, true)
	f.expectBlocked(f.openWindow(mainBase(), 1), func(b TakeEffectBlockers) bool { return b.LandingHead }, "landing_head")
}

func TestMergeWindowTakeEffect_GreenPrefixBlocks(t *testing.T) {
	f := newFixture(t)
	tr := f.seedTrainRow(mainBase())
	f.seedCandidate(tr, f.seedTrainEntry(StateHeld, time.Minute), 1, "passed")
	f.expectBlocked(f.openWindow(mainBase(), 1), func(b TakeEffectBlockers) bool { return b.GreenPrefix }, "green_prefix")
}

func TestMergeWindowTakeEffect_ReservationBlocks(t *testing.T) {
	f := newFixture(t)
	tr := f.seedTrainRow(mainBase())
	// A failed candidate holds the reservation, so the reservation row is the
	// fixture's only blocker.
	cand := f.seedCandidate(tr, f.seedTrainEntry(StateHeld, time.Minute), 1, "failed")
	f.seedReservation(cand)
	f.expectBlocked(f.openWindow(mainBase(), 1), func(b TakeEffectBlockers) bool { return b.UnresolvedReservation }, "landing_reservation")
}

func TestMergeWindowTakeEffect_DispatchBlocks(t *testing.T) {
	dispatch := func(b TakeEffectBlockers) bool { return b.OutstandingDispatch }
	for _, state := range []string{"dispatched", "dispatch_failed"} {
		t.Run("ledger claim "+state, func(t *testing.T) {
			f := newFixture(t)
			runID := f.run()
			f.exec(`INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha) VALUES ($1, $2, 'inline', 'h')`, runID, state)
			f.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
VALUES ($1, NULL, $2, 'main', 'inline', 'h', clock_timestamp())`, runID, testRepo)
			f.expectBlocked(f.openWindow(mainBase(), 1), dispatch, "outstanding_dispatch")
		})
	}
	t.Run("live entry merging", func(t *testing.T) {
		f := newFixture(t)
		f.liveEntry(PhaseMerging, true)
		f.expectBlocked(f.openWindow(mainBase(), 1), dispatch, "outstanding_dispatch")
	})
}

func TestMergeWindowTakeEffect_NonBlockers(t *testing.T) {
	cases := map[string]func(f *fixture){
		"held entry": func(f *fixture) { f.seedTrainEntry(StateHeld, time.Minute) },
		"passed without intent": func(f *fixture) {
			f.liveEntry(PhasePassed, false)
		},
		"built candidate without a started pass": func(f *fixture) {
			tr := f.seedTrainRow(mainBase())
			f.seedCandidate(tr, f.seedTrainEntry(StateHeld, time.Minute), 1, "verifying")
		},
		"position 2 passed behind an unverified position 1": func(f *fixture) {
			tr := f.seedTrainRow(mainBase())
			f.seedCandidate(tr, f.seedTrainEntry(StateHeld, 2*time.Minute), 1, "building")
			f.seedCandidate(tr, f.seedTrainEntry(StateHeld, time.Minute), 2, "passed")
		},
		"yielded green head": func(f *fixture) {
			tr := f.seedTrainRow(mainBase())
			e := f.seedTrainEntry(StateHeld, time.Minute)
			f.exec(`UPDATE merge_candidate_queue_entries SET yielded_at = clock_timestamp(), yield_reason = 'merge_checks_red' WHERE id = $1`, e)
			f.seedCandidate(tr, e, 1, "passed")
		},
		"another base's blocker": func(f *fixture) {
			id := uuid.New()
			f.seed(id, f.run(), StateLive, time.Minute)
			f.exec(`UPDATE merge_candidate_queue_entries SET base_ref = 'release' WHERE id = $1`, id)
		},
	}
	for name, seed := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			seed(f)
			f.expectEffect(f.openWindow(mainBase(), 1))
		})
	}
}

func TestMergeWindowTakeEffect_Depth2LandThenEffect(t *testing.T) {
	f := newFixture(t)
	tr := f.seedTrainRow(mainBase())
	cand := f.seedCandidate(tr, f.seedTrainEntry(StateHeld, time.Minute), 1, "passed")
	f.seedReservation(cand)
	w := f.openWindow(mainBase(), 1)
	f.expectBlocked(w, func(b TakeEffectBlockers) bool { return b.GreenPrefix && b.UnresolvedReservation }, "green_prefix+reservation")
	// The candidate lands: its reservation resolves and the candidate is terminal.
	f.exec(`UPDATE merge_queue_landing_reservations SET resolved_at = clock_timestamp(), resolution = 'landed' WHERE candidate_id = $1`, cand)
	f.exec(`UPDATE merge_queue_candidates SET state = 'landed' WHERE id = $1`, cand)
	f.expectEffect(w)
}

func TestMergeWindowTakeEffect_RedResultThenEffect(t *testing.T) {
	f := newFixture(t)
	e := f.liveEntry(PhaseVerifying, false)
	w := f.openWindow(mainBase(), 1)
	f.expectBlocked(w, runningPass, "running_pass")
	f.exec(`UPDATE merge_candidate_queue_entries SET state = 'ejected', phase = NULL, settled_at = clock_timestamp(), eject_reason = 'verify_failed' WHERE id = $1`, e)
	f.expectEffect(w)
	// Already in effect: a second call stamps nothing new.
	if res := f.tryTakeEffect(w.ID); res.TookEffect || !res.Window.InEffect() {
		t.Fatalf("second TryTakeEffect = took %v, in effect %v; want unchanged in effect", res.TookEffect, res.Window.InEffect())
	}
}

func TestMergeWindowTakeEffect_RecordRunsInTransaction(t *testing.T) {
	f := newFixture(t)
	w := f.openWindow(mainBase(), 1)
	boom := errors.New("record failed")
	_, err := f.store.TryTakeEffect(context.Background(), w.ID, func(context.Context, pgx.Tx, MergeWindow) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("TryTakeEffect err = %v, want the record error", err)
	}
	if got := f.readWindow(w.ID); got.EffectiveAt != nil {
		t.Fatal("effective_at committed although its record failed")
	}
}

// ---- bounds ----

func TestMergeWindowBounds_WaitPagesOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 1)
	fresh := f.openWindow(Base{Repo: testRepo, BaseRef: "release"}, 2)
	f.exec(`UPDATE merge_windows SET opened_at = opened_at - interval '31 minutes' WHERE id = $1`, w.ID)
	var calls atomic.Int32
	record := func(_ context.Context, _ pgx.Tx, got MergeWindow) error {
		calls.Add(1)
		if got.ID != w.ID || got.WaitPagedAt == nil {
			t.Errorf("recorded %+v, want window %s with wait_paged_at set", got, w.ID)
		}
		return nil
	}
	for range 2 {
		if _, err := f.store.PageWaitOverdue(ctx, record); err != nil {
			t.Fatalf("PageWaitOverdue: %v", err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("PageWaitOverdue recorded %d times over two calls, want 1", n)
	}
	if got := f.readWindow(w.ID); !got.Standing() || got.InEffect() || got.WaitPagedAt == nil {
		t.Fatalf("overdue window = %+v, want standing, waiting, paged", got)
	}
	if got := f.readWindow(fresh.ID); got.WaitPagedAt != nil {
		t.Fatal("a window inside its wait bound was paged")
	}
}

func TestMergeWindowBounds_OpenBoundClosesOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 1)
	waiting := f.openWindow(Base{Repo: testRepo, BaseRef: "release"}, 2)
	f.exec(`UPDATE merge_windows SET opened_at = opened_at - interval '1 hour', effective_at = opened_at - interval '16 minutes' WHERE id = $1`, w.ID)
	f.exec(`UPDATE merge_windows SET opened_at = opened_at - interval '1 hour' WHERE id = $1`, waiting.ID)
	var calls atomic.Int32
	record := func(context.Context, pgx.Tx, MergeWindow) error { calls.Add(1); return nil }
	for range 2 {
		if _, err := f.store.ExpireOpenBound(ctx, record); err != nil {
			t.Fatalf("ExpireOpenBound: %v", err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("ExpireOpenBound recorded %d times, want 1", n)
	}
	if got := f.readWindow(w.ID); got.Standing() || got.CloseReason != WindowCloseOpenBoundExpired {
		t.Fatalf("expired window = closed %v reason %q, want closed open_bound_expired", got.ClosedAt, got.CloseReason)
	}
	if got := f.readWindow(waiting.ID); !got.Standing() {
		t.Fatal("a waiting window was closed by the open bound")
	}
}

// ---- close and release ----

func TestMergeWindowClose_Idempotent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 1)
	got, closed, err := f.store.CloseMergeWindow(ctx, w.ID, WindowClosePRMerged, "abc123", nil)
	if err != nil || !closed || got.CloseReason != WindowClosePRMerged || got.MergeCommitSHA != "abc123" || got.ClosedBy != "" {
		t.Fatalf("close = %+v closed %v err %v", got, closed, err)
	}
	again, closed, err := f.store.CloseMergeWindow(ctx, w.ID, WindowClosePRClosed, "", nil)
	if err != nil || closed || again.CloseReason != WindowClosePRMerged {
		t.Fatalf("second close = reason %q closed %v err %v; want the first close unchanged", again.CloseReason, closed, err)
	}
	if _, _, err := f.store.CloseMergeWindow(ctx, w.ID, WindowCloseReleased, "", nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("close with reason released = %v, want ErrInvalidRequest", err)
	}
	if _, _, err := f.store.CloseMergeWindow(ctx, uuid.New(), WindowClosePRClosed, "", nil); !errors.Is(err, ErrMergeWindowNotFound) {
		t.Fatalf("close of an unknown window = %v, want ErrMergeWindowNotFound", err)
	}
}

func TestMergeWindowRelease_AnyBaseOperator(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 1)
	if _, _, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{Repo: "other/repo"}, "operator:bob", nil); !errors.Is(err, ErrMergeWindowNotFound) {
		t.Fatalf("release from another repository = %v, want ErrMergeWindowNotFound", err)
	}
	acct := uuid.NewString()
	if _, _, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{AccountID: acct, Repo: testRepo}, "operator:bob", nil); !errors.Is(err, ErrMergeWindowNotFound) {
		t.Fatalf("release from another account = %v, want ErrMergeWindowNotFound", err)
	}
	if got := f.readWindow(w.ID); !got.Standing() {
		t.Fatal("a refused release closed the window")
	}
	// Not the opener: a different operator on the repository releases it.
	got, closed, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{Repo: testRepo}, "operator:bob", nil)
	if err != nil || !closed || got.CloseReason != WindowCloseReleased || got.ClosedBy != "operator:bob" {
		t.Fatalf("release = %+v closed %v err %v", got, closed, err)
	}
	if _, closed, err := f.store.ReleaseMergeWindow(ctx, w.ID, Base{Repo: testRepo}, "operator:bob", nil); err != nil || closed {
		t.Fatalf("second release = closed %v err %v, want closed=false", closed, err)
	}
}

func TestMergeWindowForgeError_RecordAndClear(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.openWindow(mainBase(), 1)
	// 2000 bytes ending in multi-byte runes straddling the cap.
	msg := strings.Repeat("a", 511) + strings.Repeat("é", 745)
	if err := f.store.RecordWindowForgeError(ctx, w.ID, msg); err != nil {
		t.Fatalf("RecordWindowForgeError: %v", err)
	}
	got := f.readWindow(w.ID)
	if len(got.LastForgeError) > MaxWindowForgeErrorBytes || !utf8.ValidString(got.LastForgeError) || got.LastForgeErrorAt == nil {
		t.Fatalf("stored forge error = %d bytes, valid %v, at %v", len(got.LastForgeError), utf8.ValidString(got.LastForgeError), got.LastForgeErrorAt)
	}
	if err := f.store.ClearWindowForgeError(ctx, w.ID); err != nil {
		t.Fatalf("ClearWindowForgeError: %v", err)
	}
	if got := f.readWindow(w.ID); got.LastForgeError != "" || got.LastForgeErrorAt != nil {
		t.Fatalf("after clear = %q at %v, want both NULL", got.LastForgeError, got.LastForgeErrorAt)
	}
	if err := f.store.RecordWindowForgeError(ctx, w.ID, ""); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty forge error = %v, want ErrInvalidRequest", err)
	}
}

func TestBaseOccupancies_Kinds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	runID := f.run()
	f.exec(`INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha) VALUES ($1, 'dispatched', 'inline', 'h')`, runID)
	f.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
VALUES ($1, NULL, $2, 'main', 'inline', 'h', clock_timestamp())`, runID, testRepo)
	w := f.openWindow(mainBase(), 1)
	occ, err := f.store.BaseOccupancies(ctx, mainBase())
	if err != nil || len(occ) != 1 || occ[0].Kind != OccupancyKindLedgerClaim || occ[0].RunID == nil || *occ[0].RunID != runID {
		t.Fatalf("occupancies with a waiting window = %+v (%v), want only the ledger claim", occ, err)
	}
	f.exec(`UPDATE merge_windows SET effective_at = clock_timestamp() WHERE id = $1`, w.ID)
	occ, err = f.store.BaseOccupancies(ctx, mainBase())
	if err != nil || len(occ) != 2 {
		t.Fatalf("occupancies with an in-effect window = %+v (%v), want two", occ, err)
	}
	win := occ[1]
	if win.Kind != OccupancyKindOperatorWindow || win.RunID != nil || win.WindowID == nil || *win.WindowID != w.ID || win.PRNumber != 1 {
		t.Fatalf("window occupancy = %+v", win)
	}
}

func TestMergeWindowStands_TakesBaseLock(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	base := mainBase()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if err := lockTx(ctx, tx, lockKey(base.AccountID, base.Repo, base.BaseRef)); err != nil {
		t.Fatalf("lock: %v", err)
	}
	var opened uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO merge_windows (repo, base_ref, pr_number, pr_url, opened_by, wait_bound_seconds, open_bound_seconds)
VALUES ($1, 'main', 5, 'u', 'op', 60, 60) RETURNING id`, base.Repo).Scan(&opened); err != nil {
		t.Fatalf("insert: %v", err)
	}
	type result struct {
		w   *MergeWindow
		err error
	}
	done := make(chan result, 1)
	go func() {
		w, err := f.store.MergeWindowStands(ctx, base)
		done <- result{w, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("MergeWindowStands returned %+v (%v) while the base lock was held", r.w, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	r := <-done
	if r.err != nil || r.w == nil || r.w.ID != opened {
		t.Fatalf("MergeWindowStands after commit = %+v (%v), want window %s", r.w, r.err, opened)
	}
	if inEffect, err := f.store.MergeWindowInEffect(ctx, base); err != nil || inEffect != nil {
		t.Fatalf("MergeWindowInEffect on a waiting window = %+v (%v), want nil", inEffect, err)
	}
	if forBase, err := f.store.MergeWindowForBase(ctx, base); err != nil || forBase == nil || forBase.ID != opened {
		t.Fatalf("MergeWindowForBase = %+v (%v)", forBase, err)
	}
	if standing, err := f.store.StandingMergeWindows(ctx); err != nil || len(standing) != 1 {
		t.Fatalf("StandingMergeWindows = %d (%v), want 1", len(standing), err)
	}
}

func TestOpenMergeWindow_RefusesInvalidRequest(t *testing.T) {
	f := newFixture(t)
	for name, mut := range map[string]func(*OpenWindowRequest){
		"no pr number": func(r *OpenWindowRequest) { r.PRNumber = 0 },
		"no url":       func(r *OpenWindowRequest) { r.PRURL = "" },
		"no opener":    func(r *OpenWindowRequest) { r.OpenedBy = "" },
		"zero bound":   func(r *OpenWindowRequest) { r.OpenBound = 0 },
		"no parser":    func(r *OpenWindowRequest) { r.PRNumberOf = nil },
		"no base":      func(r *OpenWindowRequest) { r.Base.BaseRef = "" },
	} {
		req := f.openReq(mainBase(), 1)
		mut(&req)
		if _, err := f.store.OpenMergeWindow(context.Background(), req); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	if n := f.countWindows("true"); n != 0 {
		t.Fatalf("windows after invalid opens = %d, want 0", n)
	}
}

// ---- refusals, propagation and seams ----

// TestMergeWindowStore_RefusesInvalidRequests pins every input refusal: each
// is ErrInvalidRequest and none touches the database.
func TestMergeWindowStore_RefusesInvalidRequests(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	bad := Base{BaseRef: "main"} // no repository
	refusals := map[string]error{}
	_, refusals["MergeWindowForBase"] = f.store.MergeWindowForBase(ctx, bad)
	_, refusals["MergeWindowStands"] = f.store.MergeWindowStands(ctx, bad)
	_, refusals["MergeWindowInEffect"] = f.store.MergeWindowInEffect(ctx, bad)
	_, refusals["BaseOccupancies"] = f.store.BaseOccupancies(ctx, bad)
	_, _, refusals["ReleaseMergeWindow"] = f.store.ReleaseMergeWindow(ctx, uuid.Nil, Base{Repo: testRepo}, "operator:alice", nil)
	_, _, refusals["CloseMergeWindow"] = f.store.CloseMergeWindow(ctx, uuid.Nil, WindowClosePRMerged, "", nil)
	_, refusals["TryTakeEffect"] = f.store.TryTakeEffect(ctx, uuid.Nil, nil)
	for name, err := range refusals {
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s with an invalid request err = %v, want ErrInvalidRequest", name, err)
		}
	}
	if _, err := f.store.TryTakeEffect(ctx, uuid.New(), nil); !errors.Is(err, ErrMergeWindowNotFound) {
		t.Errorf("TryTakeEffect on an unknown window err = %v, want ErrMergeWindowNotFound", err)
	}
}

// TestMergeWindowStore_ReadsAndSeams covers the no-window reads, the
// in-effect read, the pool identity and the take-effect test seam.
func TestMergeWindowStore_ReadsAndSeams(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if f.store.Pool() != f.pool {
		t.Fatal("Pool() is not the pool the store was built on")
	}
	if w, err := f.store.MergeWindowForBase(ctx, mainBase()); err != nil || w != nil {
		t.Fatalf("MergeWindowForBase with no window = %v, %v; want nil, nil", w, err)
	}

	w := f.openWindow(mainBase(), 7)
	var hookCalls int
	afterTakeEffectBlockerReadHook = func() { hookCalls++ }
	t.Cleanup(func() { afterTakeEffectBlockerReadHook = nil })
	if res := f.tryTakeEffect(w.ID); !res.TookEffect {
		t.Fatalf("TryTakeEffect with no blocker = %+v, want it to take effect", res)
	}
	if hookCalls != 1 {
		t.Fatalf("blocker-read hook ran %d times, want 1", hookCalls)
	}
	got, err := f.store.MergeWindowInEffect(ctx, mainBase())
	if err != nil || got == nil || got.ID != w.ID || !got.InEffect() {
		t.Fatalf("MergeWindowInEffect = %+v, %v; want window %s in effect", got, err, w.ID)
	}
}

// TestMergeWindowStore_RecordErrorsRollBack pins that a failing record
// callback rolls its transition back on open, close and the bound sweep, and
// that the sweep without a record still applies.
func TestMergeWindowStore_RecordErrorsRollBack(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	boom := errors.New("record failed")
	failing := func(context.Context, pgx.Tx, MergeWindow) error { return boom }

	req := f.openReq(mainBase(), 7)
	req.Record = failing
	if _, err := f.store.OpenMergeWindow(ctx, req); !errors.Is(err, boom) {
		t.Fatalf("OpenMergeWindow with a failing record err = %v, want the record error", err)
	}
	if n := f.countWindows("true"); n != 0 {
		t.Fatalf("windows after a failed open record = %d, want 0", n)
	}

	w := f.openWindow(mainBase(), 7)
	if _, _, err := f.store.CloseMergeWindow(ctx, w.ID, WindowClosePRClosed, "", failing); !errors.Is(err, boom) {
		t.Fatalf("CloseMergeWindow with a failing record err = %v, want the record error", err)
	}
	if got := f.readWindow(w.ID); !got.Standing() {
		t.Fatal("close committed although its record failed")
	}

	f.exec(`UPDATE merge_windows SET opened_at = opened_at - interval '1 hour' WHERE id = $1`, w.ID)
	paged, err := f.store.PageWaitOverdue(ctx, failing)
	if !errors.Is(err, boom) || len(paged) != 0 {
		t.Fatalf("PageWaitOverdue with a failing record = %d windows, %v; want 0 and the record error", len(paged), err)
	}
	if got := f.readWindow(w.ID); got.WaitPagedAt != nil {
		t.Fatal("wait page committed although its record failed")
	}
	paged, err = f.store.PageWaitOverdue(ctx, nil)
	if err != nil || len(paged) != 1 || paged[0].ID != w.ID || paged[0].WaitPagedAt == nil {
		t.Fatalf("PageWaitOverdue with no record = %+v, %v; want window %s paged", paged, err, w.ID)
	}
}

// TestMergeWindowStore_DatabaseErrorsPropagate pins that a failed database
// call surfaces as an error, never as an empty or nil answer.
func TestMergeWindowStore_DatabaseErrorsPropagate(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	errs := map[string]error{}
	_, errs["StandingMergeWindows"] = f.store.StandingMergeWindows(ctx)
	_, errs["MergeWindowForBase"] = f.store.MergeWindowForBase(ctx, mainBase())
	_, errs["MergeWindowStands"] = f.store.MergeWindowStands(ctx, mainBase())
	_, errs["BaseOccupancies"] = f.store.BaseOccupancies(ctx, mainBase())
	_, errs["PageWaitOverdue"] = f.store.PageWaitOverdue(ctx, nil)
	_, errs["ExpireOpenBound"] = f.store.ExpireOpenBound(ctx, nil)
	errs["RecordWindowForgeError"] = f.store.RecordWindowForgeError(ctx, uuid.New(), "forge read failed")
	errs["ClearWindowForgeError"] = f.store.ClearWindowForgeError(ctx, uuid.New())
	for name, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s on a cancelled context err = %v, want context.Canceled", name, err)
		}
	}
}

func TestBoundSeconds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int32
	}{
		{time.Second, 1},
		{time.Second + time.Millisecond, 2},
		{15 * time.Minute, 900},
		{time.Duration(1<<31) * time.Second, 1<<31 - 1},
	}
	for _, c := range cases {
		if got := boundSeconds(c.in); got != c.want {
			t.Errorf("boundSeconds(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}
