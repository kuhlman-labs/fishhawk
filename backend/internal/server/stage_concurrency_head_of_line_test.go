package server

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Head-of-line admission (ADR-094 A7, #5683) through the real host-dispatch
// marker, concurrency store and audit chain on Postgres. The merge queue is
// the real store with ActiveForRun scripted per run (headOfLineAdmitQueue),
// so a pass's entry can be live, held or unreadable without seeding a whole
// queue episode. Every verdict is read back from committed slot and audit
// rows.

// headOfLineAdmitQueue scripts ActiveForRun over the real merge-queue store.
type headOfLineAdmitQueue struct {
	mergequeue.Store
	mu    sync.Mutex
	state map[uuid.UUID]mergequeue.State
	err   error
}

func (q *headOfLineAdmitQueue) ActiveForRun(_ context.Context, runID uuid.UUID) (mergequeue.Status, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return mergequeue.Status{}, false, q.err
	}
	st, ok := q.state[runID]
	if !ok {
		return mergequeue.Status{}, false, nil
	}
	return mergequeue.Status{Entry: mergequeue.Entry{ID: uuid.New(), RunID: runID, State: st}}, true, nil
}

func (q *headOfLineAdmitQueue) set(runID uuid.UUID, st mergequeue.State) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.state[runID] = st
}

// headOfLineAdmitStore wraps the real concurrency store: it counts the
// PlaceBehindPromoted promotes that reach the store and, when noPlacement
// or promoteErr is set, answers them with that error without a transaction.
// status, when set, rewrites every StatusForStages answer (a read error, or
// a stale status standing in for a read that races another promote).
type headOfLineAdmitStore struct {
	concurrency.Store
	mu          sync.Mutex
	behind      int
	noPlacement bool
	promoteErr  error
	status      func(map[uuid.UUID]concurrency.Status) (map[uuid.UUID]concurrency.Status, error)
}

func (s *headOfLineAdmitStore) Promote(ctx context.Context, req concurrency.PromoteRequest) (concurrency.Promotion, error) {
	if req.Placement == concurrency.PlaceBehindPromoted {
		s.mu.Lock()
		s.behind++
		np, perr := s.noPlacement, s.promoteErr
		s.mu.Unlock()
		if np {
			return concurrency.Promotion{}, concurrency.ErrNoPlacement
		}
		if perr != nil {
			return concurrency.Promotion{}, perr
		}
	}
	return s.Store.Promote(ctx, req)
}

func (s *headOfLineAdmitStore) StatusForStages(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]concurrency.Status, error) {
	got, err := s.Store.StatusForStages(ctx, ids)
	s.mu.Lock()
	hook := s.status
	s.mu.Unlock()
	if err != nil || hook == nil {
		return got, err
	}
	return hook(got)
}

func (s *headOfLineAdmitStore) behindCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behind
}

type headOfLineAdmitPG struct {
	*holdPG
	q     *headOfLineAdmitQueue
	store *headOfLineAdmitStore
}

// newHeadOfLineAdmitPG builds the marker fixture; capacity > 0 sets
// fishhawkd's default host capacity.
func newHeadOfLineAdmitPG(t *testing.T, capacity int) *headOfLineAdmitPG {
	t.Helper()
	f := &headOfLineAdmitPG{}
	base := newSCPGWith(t, func(pool *pgxpool.Pool) concurrency.Store {
		f.store = &headOfLineAdmitStore{Store: concurrency.NewPostgresStore(pool)}
		return f.store
	}, func(cfg *Config, pool *pgxpool.Pool) {
		if capacity > 0 {
			cfg.DefaultHostCapacity = capacity
		}
		f.q = &headOfLineAdmitQueue{Store: mergequeue.NewPostgresStore(pool), state: map[uuid.UUID]mergequeue.State{}}
		cfg.MergeQueue = f.q
	})
	f.holdPG = &holdPG{scPG: base, crepo: campaign.NewPostgresRepository(base.pool)}
	f.srv.cfg.CampaignRepo = f.crepo
	f.now = time.Now().UTC().Truncate(time.Microsecond)
	f.srv.nowFunc = func() time.Time { return f.now }
	return f
}

// pass creates an implement stage carrying a LIVE merge-candidate verify
// trigger; live also makes its run's merge-queue entry live.
func (f *headOfLineAdmitPG) pass(live bool) *run.Stage {
	f.t.Helper()
	st := f.impl()
	f.triggerPass(st, "5683aaaa")
	if live {
		f.q.set(st.RunID, mergequeue.StateLive)
	}
	return st
}

// headOfLineRows returns the head_of_line promote rows.
func (f *headOfLineAdmitPG) headOfLineRows() []promotedRow {
	f.t.Helper()
	var out []promotedRow
	for _, r := range f.promotedRows() {
		if r.payload["reason"] == headOfLineAdmitReason {
			out = append(out, r)
		}
	}
	return out
}

// position re-POSTs st and returns its queued binding position.
func (f *headOfLineAdmitPG) position(st *run.Stage) int {
	f.t.Helper()
	d, _, _ := f.queued(st, hostBody("h1"))
	return d.Position
}

// orderKeys reads every slot row's order_key of st in group order (nil =
// NULL).
func (f *headOfLineAdmitPG) orderKeys(id uuid.UUID) []*time.Time {
	f.t.Helper()
	var out []*time.Time
	rows, err := f.pool.Query(context.Background(), `SELECT order_key FROM stage_concurrency_slots WHERE stage_id = $1 ORDER BY group_key`, id)
	if err != nil {
		f.t.Fatalf("read order keys: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k *time.Time
		if err := rows.Scan(&k); err != nil {
			f.t.Fatalf("scan order key: %v", err)
		}
		out = append(out, k)
	}
	return out
}

func (f *headOfLineAdmitPG) assertUnkeyed(id uuid.UUID) {
	f.t.Helper()
	for _, k := range f.orderKeys(id) {
		if k != nil {
			f.t.Fatalf("stage %s order_key = %v, want NULL on every row", id, *k)
		}
	}
}

func (f *headOfLineAdmitPG) assertHeadOfLineRow(r promotedRow, stageID uuid.UUID, oldPos, newPos int) {
	f.t.Helper()
	if r.stageID == nil || *r.stageID != stageID || r.actorKind != string(audit.ActorSystem) || r.actorSubject != headOfLineAdmitSubject ||
		r.payload["old_position"] != float64(oldPos) || r.payload["new_position"] != float64(newPos) {
		f.t.Fatalf("head_of_line row = %+v, want stage %s system %s %d -> %d", r, stageID, headOfLineAdmitSubject, oldPos, newPos)
	}
}

// TestHostDispatchMarker_HeadOfLineAdmitAheadOfCapacityWaiters (a1,
// done-means 2): host:h1:capacity at limit 2 is HELD by implements H1 and
// H2; older capacity-bound waiters W2 (implement) and W3 (plan) are fresh;
// local-verify:h1 is free. The live head's pass P answers 409 at position 1
// with one head_of_line row from position 3. Once H1 releases, W2 and W3
// stay queued and P is admitted. Without the call site P's key is its own
// enqueued_at, the newest, and W2 takes the freed slot.
func TestHostDispatchMarker_HeadOfLineAdmitAheadOfCapacityWaiters(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 2)
	doc := mustParseSpec(t, specDoc(specStage(run.StageTypeImplement, "\n          limit: 3")))
	h1, h2 := f.specStageOf(fhRepo, run.StageTypeImplement, doc), f.specStageOf(fhRepo, run.StageTypeImplement, doc)
	f.admitted(h1, hostBody("h1"))
	f.admitted(h2, hostBody("h1"))
	w2 := f.specStageOf(fhRepo, run.StageTypeImplement, doc)
	w3 := f.stage(fhRepo, run.StageTypePlan)
	f.queued(w2, hostBody("h1"))
	f.queued(w3, hostBody("h1"))
	p := f.pass(true)
	d, _, raw := f.queued(p, hostBody("h1"))
	if g, ok := groupStateOf(queuedGroups(t, raw), "host:h1:capacity"); !ok || g.Position != 1 || d.Position != 1 {
		t.Fatalf("pass 409 = %s, want position 1 with host:h1:capacity at position 1", raw)
	}
	rows := f.headOfLineRows()
	if len(rows) != 1 {
		t.Fatalf("head_of_line rows = %+v, want exactly one", rows)
	}
	f.assertHeadOfLineRow(rows[0], p.ID, 3, 1)

	f.to(h1.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.queued(w2, hostBody("h1"))
	f.queued(w3, hostBody("h1"))
	f.admitted(p, hostBody("h1"))
	if got := f.state(h2.ID); got != run.StageStateDispatched {
		t.Fatalf("H2 reads %s, want dispatched (no holder preempted)", got)
	}
}

// verifyHolder admits a non-live pass F into local-verify:h1 (limit 1).
func (f *headOfLineAdmitPG) verifyHolder() *run.Stage {
	f.t.Helper()
	fan := f.pass(false)
	f.admitted(fan, hostBody("h1"))
	return fan
}

// TestHostDispatchMarker_HeadOfLineAdmitAheadOfVerifyWaiter (a2):
// local-verify:h1 is held by fan-in pass F and a non-live pass W1 queued
// first. P is promoted to 1; once F releases, W1 stays queued and P is
// admitted.
func TestHostDispatchMarker_HeadOfLineAdmitAheadOfVerifyWaiter(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	fan := f.verifyHolder()
	w1 := f.pass(false)
	f.queued(w1, hostBody("h1"))
	p := f.pass(true)
	if pos := f.position(p); pos != 1 {
		t.Fatalf("pass position = %d, want 1", pos)
	}
	f.to(fan.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.queued(w1, hostBody("h1"))
	f.admitted(p, hostBody("h1"))
}

// TestHostDispatchMarker_HeadOfLineAdmitHeldEntryNotPromoted (a3): P's run
// is HELD in the merge queue (not the head): no promote row, P keeps its
// FIFO position 2, order_key NULL.
func TestHostDispatchMarker_HeadOfLineAdmitHeldEntryNotPromoted(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	w1 := f.pass(false)
	f.queued(w1, hostBody("h1"))
	p := f.pass(false)
	f.q.set(p.RunID, mergequeue.StateHeld)
	if pos := f.position(p); pos != 2 {
		t.Fatalf("held-entry pass position = %d, want 2 (FIFO)", pos)
	}
	if rows := f.headOfLineRows(); len(rows) != 0 {
		t.Fatalf("head_of_line rows = %+v, want none", rows)
	}
	f.assertUnkeyed(p.ID)
}

// TestHostDispatchMarker_HeadOfLineAdmitBehindEarlierOperatorPromote (a4):
// the operator promotes W2 BEFORE P queues; P lands at position 2, behind W2
// and ahead of W3. The default placement would put P ahead of W2.
func TestHostDispatchMarker_HeadOfLineAdmitBehindEarlierOperatorPromote(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	w3, w2 := f.pass(false), f.pass(false)
	f.queued(w3, hostBody("h1"))
	f.queued(w2, hostBody("h1"))
	if w := f.promote(w2.ID.String(), promoteBody("unblocks the release"), &promoteOperator); w.Code != http.StatusOK {
		t.Fatalf("operator promote = %d %s", w.Code, w.Body.String())
	}
	p := f.pass(true)
	if pos := f.position(p); pos != 2 {
		t.Fatalf("pass position = %d, want 2 (behind the operator's promote)", pos)
	}
	if pos := f.position(w2); pos != 1 {
		t.Fatalf("W2 position = %d, want 1", pos)
	}
	if pos := f.position(w3); pos != 3 {
		t.Fatalf("W3 position = %d, want 3", pos)
	}
}

// TestHostDispatchMarker_HeadOfLineAdmitLaterOperatorPromoteWins (a5): P is
// promoted first, then the operator promotes W3, then P re-POSTs: W3 is
// first, P second, and no second head_of_line promote reaches the store (the
// StatusForStages Promoted pre-check, approval condition 4).
func TestHostDispatchMarker_HeadOfLineAdmitLaterOperatorPromoteWins(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	w3 := f.pass(false)
	f.queued(w3, hostBody("h1"))
	p := f.pass(true)
	if pos := f.position(p); pos != 1 {
		t.Fatalf("pass position = %d, want 1", pos)
	}
	if w := f.promote(w3.ID.String(), promoteBody("operator choice"), &promoteOperator); w.Code != http.StatusOK {
		t.Fatalf("operator promote = %d %s", w.Code, w.Body.String())
	}
	if pos := f.position(p); pos != 2 {
		t.Fatalf("pass position after the operator's promote = %d, want 2", pos)
	}
	if rows := f.headOfLineRows(); len(rows) != 1 {
		t.Fatalf("head_of_line rows = %+v, want exactly one", rows)
	}
	if n := f.store.behindCalls(); n != 1 {
		t.Fatalf("PlaceBehindPromoted store calls = %d, want 1 (the Promoted pre-check skips the transaction)", n)
	}
}

// TestHostDispatchMarker_HeadOfLineAdmitNotAheadOfOtherPass (a6): two live
// heads on two bases, P1 promoted before P2: P2 lands behind P1 and ahead
// of the unpromoted W.
func TestHostDispatchMarker_HeadOfLineAdmitNotAheadOfOtherPass(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	w := f.pass(false)
	f.queued(w, hostBody("h1"))
	p1 := f.pass(true)
	if pos := f.position(p1); pos != 1 {
		t.Fatalf("P1 position = %d, want 1", pos)
	}
	p2 := f.pass(true)
	if pos := f.position(p2); pos != 2 {
		t.Fatalf("P2 position = %d, want 2 (behind P1)", pos)
	}
	if pos := f.position(w); pos != 3 {
		t.Fatalf("W position = %d, want 3", pos)
	}
}

// TestHostDispatchMarker_HeadOfLineAdmitInPlaceFirstKeyed (a6b, plan
// constraint 8): P1 queues FIRST with nothing promoted and is keyed in place
// (one row, 1 -> 1). W then P2 queue: P2 lands at 2, so the order is P1, P2,
// W. Unkeyed, P1 would sit at its enqueued_at and P2 would be keyed ahead
// of it.
func TestHostDispatchMarker_HeadOfLineAdmitInPlaceFirstKeyed(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	p1 := f.pass(true)
	if pos := f.position(p1); pos != 1 {
		t.Fatalf("P1 position = %d, want 1", pos)
	}
	rows := f.headOfLineRows()
	if len(rows) != 1 {
		t.Fatalf("head_of_line rows = %+v, want one for P1", rows)
	}
	f.assertHeadOfLineRow(rows[0], p1.ID, 1, 1)
	w := f.pass(false)
	f.queued(w, hostBody("h1"))
	p2 := f.pass(true)
	if pos := f.position(p2); pos != 2 {
		t.Fatalf("P2 position = %d, want 2 (behind the in-place P1)", pos)
	}
	if pos := f.position(p1); pos != 1 {
		t.Fatalf("P1 position = %d, want 1", pos)
	}
	if pos := f.position(w); pos != 3 {
		t.Fatalf("W position = %d, want 3", pos)
	}
}

// TestHostDispatchMarker_HeadOfLineAdmitHotfixRunsFirst (a7): an expedited
// campaign item's live-head pass queued behind W is auto-promoted by the
// hotfix first; A7 then skips it (already promoted). Exactly one row, with
// the hotfix reason.
func TestHostDispatchMarker_HeadOfLineAdmitHotfixRunsFirst(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	w := f.pass(false)
	f.queued(w, hostBody("h1"))
	p := f.pass(true)
	c, _ := f.campaignWith(nil, p, "", false)
	if pos := f.position(p); pos != 1 {
		t.Fatalf("hotfix pass position = %d, want 1", pos)
	}
	rows := f.promotedRows()
	if len(rows) != 1 || rows[0].actorSubject != campaignHotfixPromoteSubject || rows[0].payload["reason"] != expectedPromoteReason(c) {
		t.Fatalf("promoted rows = %+v, want exactly one hotfix row", rows)
	}
}

// TestHostDispatchMarker_HeadOfLineAdmitHotfixAtFirstKeyedInPlace (approval
// condition 5): an expedited live-head pass queued at position 1 is keyed in
// place by A7 (the hotfix acts only behind another waiter). A later
// operator promote of W puts W first; P's re-POST is neither re-promoted by
// the hotfix nor by A7 (both see the promotion), so P stays second.
func TestHostDispatchMarker_HeadOfLineAdmitHotfixAtFirstKeyedInPlace(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	p := f.pass(true)
	f.campaignWith(nil, p, "", false)
	if pos := f.position(p); pos != 1 {
		t.Fatalf("pass position = %d, want 1", pos)
	}
	rows := f.promotedRows()
	if len(rows) != 1 || rows[0].payload["reason"] != headOfLineAdmitReason {
		t.Fatalf("promoted rows = %+v, want one head_of_line row (in-place keying)", rows)
	}
	f.assertHeadOfLineRow(rows[0], p.ID, 1, 1)
	w := f.pass(false)
	f.queued(w, hostBody("h1"))
	if resp := f.promote(w.ID.String(), promoteBody("operator choice"), &promoteOperator); resp.Code != http.StatusOK {
		t.Fatalf("operator promote = %d %s", resp.Code, resp.Body.String())
	}
	if pos := f.position(p); pos != 2 {
		t.Fatalf("pass position after the operator's promote = %d, want 2 (not re-promoted)", pos)
	}
	if rows := f.promotedRows(); len(rows) != 2 {
		t.Fatalf("promoted rows = %+v, want 2 (A7 in place + the operator's), no hotfix row", rows)
	}
}

// TestHostDispatchMarker_HeadOfLineAdmitFailsOpen (a8): each ADR-094 A7 item
// 4 failure mode answers the 409 at the FIFO position 2 with order_key NULL,
// no promote row and no 5xx.
func TestHostDispatchMarker_HeadOfLineAdmitFailsOpen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *headOfLineAdmitPG, p *run.Stage)
	}{
		{"queue entry read error", func(f *headOfLineAdmitPG, _ *run.Stage) {
			f.q.err = errors.New("merge queue unavailable")
		}},
		{"promote audit append fails", func(f *headOfLineAdmitPG, _ *run.Stage) {
			f.srv.promoteAuditAppendOverride = func(context.Context, pgx.Tx, audit.ChainAppendParams) (*audit.Entry, error) {
				return nil, errors.New("audit chain unavailable")
			}
		}},
		{"store answers ErrNoPlacement", func(f *headOfLineAdmitPG, _ *run.Stage) {
			f.store.noPlacement = true
		}},
		{"pass status read error", func(f *headOfLineAdmitPG, _ *run.Stage) {
			f.store.status = func(map[uuid.UUID]concurrency.Status) (map[uuid.UUID]concurrency.Status, error) {
				return nil, errors.New("slot status unavailable")
			}
		}},
		{"promote error", func(f *headOfLineAdmitPG, _ *run.Stage) {
			f.store.promoteErr = errors.New("promote transaction failed")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeadOfLineAdmitPG(t, 0)
			f.verifyHolder()
			w := f.pass(false)
			f.queued(w, hostBody("h1"))
			p := f.pass(true)
			tc.setup(f, p)
			if pos := f.position(p); pos != 2 {
				t.Fatalf("pass position = %d, want 2 (FIFO)", pos)
			}
			f.assertUnkeyed(p.ID)
			if rows := f.promotedRows(); len(rows) != 0 {
				t.Fatalf("promoted rows = %+v, want none", rows)
			}
		})
	}

	// An unreadable trigger routes the stage as an ordinary implement
	// (local-implement:h1, no local-verify group), so A7 is not attempted
	// even though the run's entry is live.
	t.Run("unreadable trigger", func(t *testing.T) {
		f := newHeadOfLineAdmitPG(t, 0)
		h := f.impl()
		f.admitted(h, hostBody("h1"))
		w := f.impl()
		f.queued(w, hostBody("h1"))
		p := f.impl()
		f.appendStageAudit(p, CategoryStageMergeCandidateVerifyTriggered, map[string]any{"branch": ""})
		f.q.set(p.RunID, mergequeue.StateLive)
		d, _, _ := f.queued(p, hostBody("h1"))
		if d.Group != "local-implement:h1" || d.Position != 2 {
			t.Fatalf("pass 409 = %+v, want FIFO position 2 in local-implement:h1", d)
		}
		f.assertUnkeyed(p.ID)
		if rows := f.promotedRows(); len(rows) != 0 || f.store.behindCalls() != 0 {
			t.Fatalf("promoted rows = %+v (store calls %d), want none", rows, f.store.behindCalls())
		}
	})
}

// TestHostDispatchMarker_HeadOfLineAdmitStaleStatus covers the two answers
// of the StatusForStages pre-check that a single-threaded fixture cannot
// reach without a read racing another writer, by rewriting the status read.
// "not queued": the pass reads as held, so no promote reaches the store and
// the pass keeps FIFO position 2. "promoted elsewhere": P was keyed, the
// operator then promoted W ahead of it, and the read misses P's promotion, so
// the promote reaches the store, the store's in-transaction ErrAlreadyPromoted
// refuses it, and P stays second with ONE head_of_line row and its key
// unchanged.
func TestHostDispatchMarker_HeadOfLineAdmitStaleStatus(t *testing.T) {
	t.Run("not queued", func(t *testing.T) {
		f := newHeadOfLineAdmitPG(t, 0)
		f.verifyHolder()
		w := f.pass(false)
		f.queued(w, hostBody("h1"))
		p := f.pass(true)
		f.store.status = func(got map[uuid.UUID]concurrency.Status) (map[uuid.UUID]concurrency.Status, error) {
			st := got[p.ID]
			st.State = concurrency.SlotHeld
			got[p.ID] = st
			return got, nil
		}
		if pos := f.position(p); pos != 2 {
			t.Fatalf("pass position = %d, want 2 (FIFO)", pos)
		}
		f.assertUnkeyed(p.ID)
		if rows, n := f.promotedRows(), f.store.behindCalls(); len(rows) != 0 || n != 0 {
			t.Fatalf("promoted rows = %+v (store calls %d), want none", rows, n)
		}
	})
	t.Run("promoted elsewhere", func(t *testing.T) {
		f := newHeadOfLineAdmitPG(t, 0)
		f.verifyHolder()
		w := f.pass(false)
		f.queued(w, hostBody("h1"))
		p := f.pass(true)
		if pos := f.position(p); pos != 1 {
			t.Fatalf("pass position = %d, want 1", pos)
		}
		if resp := f.promote(w.ID.String(), promoteBody("operator choice"), &promoteOperator); resp.Code != http.StatusOK {
			t.Fatalf("operator promote = %d %s", resp.Code, resp.Body.String())
		}
		before := f.orderKeys(p.ID)
		f.store.status = func(got map[uuid.UUID]concurrency.Status) (map[uuid.UUID]concurrency.Status, error) {
			st := got[p.ID]
			st.Promoted = false
			got[p.ID] = st
			return got, nil
		}
		if pos := f.position(p); pos != 2 {
			t.Fatalf("pass position = %d, want 2 (the operator's later promote wins)", pos)
		}
		if n := f.store.behindCalls(); n != 2 {
			t.Fatalf("PlaceBehindPromoted store calls = %d, want 2 (the stale read lets the second reach the store)", n)
		}
		if rows := f.headOfLineRows(); len(rows) != 1 {
			t.Fatalf("head_of_line rows = %+v, want exactly one (ErrAlreadyPromoted writes none)", rows)
		}
		after := f.orderKeys(p.ID)
		if len(before) == 0 || len(after) != len(before) {
			t.Fatalf("P order_key rows %v -> %v, want the same non-empty set", before, after)
		}
		for i := range before {
			if before[i] == nil || after[i] == nil || !after[i].Equal(*before[i]) {
				t.Fatalf("P order_key %v -> %v, want unchanged", before, after)
			}
		}
	})
}
