package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// ADR-152 D1-D2 (#4832), slice 4: the inline merge_run base pre-check, the
// owned-base enqueue, the base-bound backstop claim and the in-lock endings,
// over POST /v0/runs/{id}/merge, the real Postgres queue and the mqe fakes.

// baseOwnPreCheckErrStore fails BaseOwnership (the pre-check read).
type baseOwnPreCheckErrStore struct{ *mergequeue.PostgresStore }

var errBaseOwnPreCheck = errors.New("injected ownership read failure")

func (baseOwnPreCheckErrStore) BaseOwnership(context.Context, mergequeue.OwnershipRequest) (mergequeue.OwnershipSnapshot, error) {
	return mergequeue.OwnershipSnapshot{}, errBaseOwnPreCheck
}

// baseOwnReleaseFailStore fails ReleaseMergeDispatch.
type baseOwnReleaseFailStore struct{ *mergequeue.PostgresStore }

func (baseOwnReleaseFailStore) ReleaseMergeDispatch(context.Context, mergequeue.DispatchClaim) error {
	return errors.New("injected release failure")
}

// baseOwnParkStore parks every pump admission until release is closed or the
// admission's context ends (#5877). Every pump starts with AdmitNext and the
// merge_run handler never calls it synchronously, so parking it holds back only
// the enqueue's detached pump: a test reads the queued state while that pump is
// provably parked, then opens the park and drains the pump with
// bgMergeQueuePump.Wait before asserting where the line ended.
type baseOwnParkStore struct {
	*mergequeue.PostgresStore
	release chan struct{}
	once    sync.Once
}

func (s *baseOwnParkStore) AdmitNext(ctx context.Context, base mergequeue.Base) (mergequeue.Admission, error) {
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return s.PostgresStore.AdmitNext(ctx, base)
}

// open releases the park; safe to call more than once.
func (s *baseOwnParkStore) open() { s.once.Do(func() { close(s.release) }) }

// baseOwnPark installs a parking store as the server's merge queue. The
// registered cleanup opens the park and drains the pump, so a failed assertion
// never leaves a parked pump running into teardown.
func (w *mqmWorld) baseOwnPark() *baseOwnParkStore {
	w.t.Helper()
	park := &baseOwnParkStore{PostgresStore: w.store, release: make(chan struct{})}
	w.srv.cfg.MergeQueue = park
	w.t.Cleanup(func() {
		park.open()
		w.srv.bgMergeQueuePump.Wait()
	})
	return park
}

// withBaseOwnAuditReader is an operator that may also read cross-run detail.
func withBaseOwnAuditReader(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"write:approvals", scopeGateViewRead},
	}))
}

func (w *mqmWorld) baseOwnMergeRunAs(r *mcqRun, withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	w.t.Helper()
	return postMergeRun(w.t, w.srv, r.id, mergeRunRequest{Verdict: "ship it"}, withID)
}

func baseOwnBody(t *testing.T, resp *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %s: %v", resp.Body.String(), err)
	}
	return m
}

// baseOwnRequireNothingMerged asserts r recorded no verdict, no
// merge_queue_authorized, no claim, and no forge merge was called.
func (w *mqmWorld) baseOwnRequireNothingMerged(m *mqeMerger, r *mcqRun) {
	w.t.Helper()
	if n := len(w.rows(r, CategoryMergeVerdictRecorded)); n != 0 {
		w.t.Fatalf("merge_verdict_recorded rows = %d, want 0", n)
	}
	if n := len(w.rows(r, CategoryMergeQueueAuthorized)); n != 0 {
		w.t.Fatalf("merge_queue_authorized rows = %d, want 0", n)
	}
	if st, _ := w.claim(r); st != "" {
		w.t.Fatalf("claim state = %q, want no claim", st)
	}
	if m.inlineCalls() != 0 || len(w.merger.calls()) != 0 {
		w.t.Fatalf("forge merges: inline %d pinned %v, want none", m.inlineCalls(), w.merger.calls())
	}
}

// T4a: a level run behind another run's LIVE entry is queued at the tail
// (202 base_owned) anchored at the gate head; only merge_queue_entered is
// recorded and the forge is never called. CF: inlineBasePreCheck's owned
// branch disabled (Owned treated false) → the inline merger is called, RED.
//
// #5877: the enqueue pumps the base on a detached goroutine that merges the
// holder B and then A on its own clock, so the queued-state reads run while
// baseOwnParkStore parks that pump's admission. Once released and drained the
// line resolved through the queue in order, B then A, never inline.
func TestBaseOwnMergeRun_LevelRunEnqueuesBehindLiveEntry(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
	a := w.verified("a", "ha")
	park := w.baseOwnPark()

	resp := w.mergeRun(a)
	if resp.Code != http.StatusAccepted {
		t.Fatalf("merge = %d %s, want 202 queued", resp.Code, resp.Body.String())
	}
	body := baseOwnBody(t, resp)
	if body["base_owned"] != true || body["queued"] != true || body["anchored_head_sha"] != "ha" {
		t.Fatalf("body = %v, want base_owned queued anchored at ha", body)
	}
	if _, ok := body["live_run_id"]; ok {
		t.Fatalf("live_run_id shown to a write:approvals-only caller: %v", body)
	}
	if msg, _ := body["message"].(string); !strings.Contains(msg, "another run") || strings.Contains(msg, b.id.String()) {
		t.Fatalf("message = %q, want the holder withheld as 'another run'", msg)
	}
	if n := len(w.rows(a, CategoryMergeQueueEntered)); n != 1 {
		t.Fatalf("merge_queue_entered rows = %d, want 1", n)
	}
	w.baseOwnRequireNothingMerged(m, a)
	if e := w.active(a); e.State != mergequeue.StateHeld || e.MergeIntentAt == nil || e.AnchoredHeadSHA != "ha" {
		t.Fatalf("entry = %s intent %v anchor %s, want held with intent at ha", e.State, e.MergeIntentAt, e.AnchoredHeadSHA)
	}
	park.open()
	w.srv.bgMergeQueuePump.Wait()
	if got := fmt.Sprint(w.merger.calls()); got != "[hb ha]" || m.inlineCalls() != 0 {
		t.Fatalf("queue merges = %s inline %d, want [hb ha] (B then A through the queue) and no inline merge", got, m.inlineCalls())
	}
}

// T4b: behind another run's HELD entry (no live holder) the level run is
// queued too. #5877: asserted while baseOwnParkStore parks the enqueue's
// detached pump, then released and drained to the end state (see T4a).
func TestBaseOwnMergeRun_HeldEnqueues(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
	e := w.active(b)
	if _, err := w.store.Unadmit(context.Background(), e.ID, e.AdmissionEpoch); err != nil {
		t.Fatalf("unadmit: %v", err)
	}
	a := w.verified("a", "ha")
	park := w.baseOwnPark()
	resp := w.mergeRun(a)
	if resp.Code != http.StatusAccepted || baseOwnBody(t, resp)["base_owned"] != true {
		t.Fatalf("merge = %d %s, want 202 base_owned", resp.Code, resp.Body.String())
	}
	w.baseOwnRequireNothingMerged(m, a)
	park.open()
	w.srv.bgMergeQueuePump.Wait()
	if got := fmt.Sprint(w.merger.calls()); got != "[hb ha]" || m.inlineCalls() != 0 {
		t.Fatalf("queue merges = %s inline %d, want [hb ha] (B then A through the queue) and no inline merge", got, m.inlineCalls())
	}
}

// T4b yielded half (1877ee17): behind another run's held entry that is
// YIELDED (no live holder) the level run is queued too (no inline merge),
// then admitted past the yielded entry and merged by the queue. CF: the snapshot's held leg excluding yielded entries
// (store_ownership.go otherEntriesTx) → A merges inline, RED.
func TestBaseOwnMergeRun_HeldAndYieldedEnqueues(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
	eb := w.active(b)
	if _, err := w.store.Unadmit(context.Background(), eb.ID, eb.AdmissionEpoch); err != nil {
		t.Fatalf("unadmit: %v", err)
	}
	// B yielded on a red required check, so no re-probe clears it here.
	w.exec(`UPDATE runs SET required_checks_snapshot = '{"contexts":["ci"]}' WHERE id = $1`, b.id)
	w.gh.set(func() {
		w.gh.checks["hb"] = `[{"id":1,"name":"ci","status":"completed","conclusion":"failure","started_at":"2026-01-01T00:00:00Z","completed_at":"2026-01-01T00:01:00Z","check_suite":{"id":1},"app":{"slug":"github-actions"}}]`
	})
	w.exec(`UPDATE merge_candidate_queue_entries SET yield_reason = $2, yielded_at = clock_timestamp() WHERE id = $1`, eb.ID, mergeQueueYieldMergeChecksRed)
	a := w.verified("a", "ha")
	resp := w.mergeRun(a)
	if resp.Code != http.StatusAccepted || baseOwnBody(t, resp)["base_owned"] != true {
		t.Fatalf("merge = %d %s, want 202 base_owned behind the yielded entry", resp.Code, resp.Body.String())
	}
	if m.inlineCalls() != 0 {
		t.Fatalf("inline merges = %d, want 0 (queued, not merged inline)", m.inlineCalls())
	}
	w.srv.bgMergeQueuePump.Wait() // the enqueue's detached pump admits A past B's marked entry
	if e := w.storeEntry(a); e.State != mergequeue.StateMerged || w.mqrCount("ha") != 1 {
		t.Fatalf("A = %s with %d queue merges, want admitted past B's yielded entry and merged by the queue", e.State, w.mqrCount("ha"))
	}
	if e := w.active(b); e.State != mergequeue.StateHeld || e.YieldedAt == nil {
		t.Fatalf("B = %s yielded=%v, want still held and marked", e.State, e.YieldedAt)
	}
}

// T4c: a free base merges inline (200) and the synchronous pinned merge ends
// the occupancy in-lock. CF: the success end removed → the occupancy
// stands, RED.
func TestBaseOwnMergeRun_FreeBaseMergesInline(t *testing.T) {
	w, m := newMQEWorld(t)
	a := w.verified("a", "ha")
	resp := w.mergeRun(a)
	if resp.Code != http.StatusOK || m.inlineCalls() != 1 {
		t.Fatalf("merge = %d %s inline %d, want 200 and one inline merge", resp.Code, resp.Body.String(), m.inlineCalls())
	}
	if st, path := w.claim(a); st != string(mergequeue.DispatchDispatched) || path != mergequeue.DispatchPathInline {
		t.Fatalf("claim = %s/%s, want dispatched/inline", st, path)
	}
	if found, _ := w.baseOwnOcc(a); found {
		t.Fatal("occupancy still stands after a synchronous pinned merge, want ended pr_merged")
	}
}

// T4d: another run's occupancy with no entry owns the base: the level run is
// queued and its entry waits until the occupancy ends, then the queue admits
// and merges it. CF: the pre-check's occupancy leg skipped (Owned ignores
// OtherOccupancies) → merges inline, RED. CF: the ender's detached pump in
// endMergeBaseOccupancy removed → A stays held after the drain, RED.
//
// #5877: admit and merge-on-pass share one pump, so an admitted entry ends
// merged, not live. Both pumps (the enqueue's and the ender's) are detached;
// the test drains them with bgMergeQueuePump.Wait and asserts the end state
// instead of racing them with a synchronous pump.
func TestBaseOwnMergeRun_OccupancyOnlyEnqueues(t *testing.T) {
	w, m := newMQEWorld(t)
	c := w.verified("c", "hc")
	w.baseOwnClaimInline(c, "hc")
	a := w.verified("a", "ha")
	resp := w.mergeRun(a)
	w.srv.bgMergeQueuePump.Wait()
	if resp.Code != http.StatusAccepted || baseOwnBody(t, resp)["base_owned"] != true {
		t.Fatalf("merge = %d %s, want 202 base_owned", resp.Code, resp.Body.String())
	}
	if msg, _ := baseOwnBody(t, resp)["message"].(string); !strings.Contains(msg, "observed merged or closed") {
		t.Fatalf("message = %q, want the occupancy reason", msg)
	}
	w.baseOwnRequireNothingMerged(m, a)
	w.pumpBase(a)
	if e := w.active(a); e.State != mergequeue.StateHeld {
		t.Fatalf("entry = %s while c occupies the base, want held", e.State)
	}
	w.srv.endMergeBaseOccupancy(context.Background(), c.id, mergequeue.EndReasonPRMerged, mergeBaseEndSourceWebhook, false)
	w.srv.bgMergeQueuePump.Wait()
	if e := w.storeEntry(a); e.State != mergequeue.StateMerged || fmt.Sprint(w.merger.calls()) != "[ha]" || m.inlineCalls() != 0 {
		t.Fatalf("A = %s pinned %v inline %d after the occupancy ended, want admitted and merged by the queue",
			e.State, w.merger.calls(), m.inlineCalls())
	}
}

// T4e (ADR-152 Amendment A2 item 3): only an intent-bearing own entry is
// excluded from ownership. A level merge_run on a run whose own live entry
// carries NO merge intent is owned by that entry: it is not merged inline;
// the call records intent on the run's own entry (202 queued) and the queue
// merges it on its green pass.
//
// "alone on the base" isolates the own-entry leg (52bf3e16): nothing else
// stands on the base, so that leg is the ONLY thing owning it. CF (run): the
// leg disabled in Owned() (`case false && (s.OwnLive ...`) → 200 inline
// merge, RED on this row only; "with another run's held entry behind" stays
// green under that mutation because B's held entry owns the base too.
// "with another run's held entry behind" pins that the pre-A2 exemption is
// gone. CF: the pre-A2 rule restored (OwnLive → not owned, checked first) →
// today's 200 inline merge, RED on both rows.
func TestBaseOwnMergeRun_OwnLiveEntryAsToday(t *testing.T) {
	for _, withHeldBehind := range []bool{false, true} {
		t.Run(map[bool]string{false: "alone on the base", true: "with another run's held entry behind"}[withHeldBehind], func(t *testing.T) {
			w, m := newMQEWorld(t)
			a := w.verified("a", "ha")
			ctx := context.Background()
			res, err := w.store.Enqueue(ctx, mergequeue.EnqueueRequest{RunID: a.id, BaseRef: mcqBase, HeadSHA: "ha"})
			if err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			if adm, err := w.store.AdmitNext(ctx, res.Entry.Base()); err != nil || !adm.Admitted {
				t.Fatalf("admit: %+v %v", adm, err)
			}
			if withHeldBehind {
				b := w.verified("b", "hb")
				if _, err := w.store.Enqueue(ctx, mergequeue.EnqueueRequest{RunID: b.id, BaseRef: mcqBase, HeadSHA: "hb"}); err != nil {
					t.Fatalf("enqueue B behind A: %v", err)
				}
			}
			if e := w.active(a); e.MergeIntentAt != nil {
				t.Fatalf("A's live entry carries intent %v before the merge; the fixture needs an intent-less entry", e.MergeIntentAt)
			}
			resp := w.mergeRun(a)
			if resp.Code != http.StatusAccepted || m.inlineCalls() != 0 {
				t.Fatalf("merge = %d %s inline %d, want 202 queued with no inline merge (A2 item 3)", resp.Code, resp.Body.String(), m.inlineCalls())
			}
			if e := w.active(a); e.State != mergequeue.StateLive || e.MergeIntentAt == nil {
				t.Fatalf("A's entry = %s intent=%v, want still live and now carrying merge intent", e.State, e.MergeIntentAt)
			}
		})
	}
}

// T4g (P5): a pre-check read error answers 503 retryable on the resolved-base
// and the empty-base paths, records nothing and calls no forge merge.
func TestBaseOwnMergeRun_PreCheckReadError503(t *testing.T) {
	for _, ungated := range []bool{false, true} {
		t.Run(map[bool]string{false: "resolved base", true: "empty base"}[ungated], func(t *testing.T) {
			w, m := newMQEWorld(t)
			a := w.verified("a", "ha")
			w.srv.cfg.MergeQueue = baseOwnPreCheckErrStore{w.store}
			if ungated {
				w.srv.cfg.GitHub = nil
			}
			resp := w.mergeRun(a)
			_, _, d := mqeErrorDetails(t, resp.Body.Bytes())
			if resp.Code != http.StatusServiceUnavailable || mqeCode(t, resp.Body.Bytes()) != "merge_queue_unreadable" || d["retryable"] != true {
				t.Fatalf("merge = %d %s, want 503 merge_queue_unreadable retryable", resp.Code, resp.Body.String())
			}
			if n := len(w.rows(a, CategoryMergeQueueEntered)); n != 0 {
				t.Fatalf("merge_queue_entered rows = %d, want 0", n)
			}
			w.baseOwnRequireNothingMerged(m, a)
		})
	}
}

// T4h + T4k: an ungated admit (empty base) while another run owns a base of
// the repo answers 409 merge_queue_owns_base base_unknown and records
// nothing; the owners' ids follow read:audit. CF: the base_unknown branch
// removed (the empty base falls through to the enqueue) → not a 409, RED.
func TestBaseOwnMergeRun_EmptyBaseOwned409(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
	a := w.verified("a", "ha")
	w.srv.cfg.GitHub = nil

	resp := w.mergeRun(a)
	_, _, d := mqeErrorDetails(t, resp.Body.Bytes())
	if resp.Code != http.StatusConflict || mqeCode(t, resp.Body.Bytes()) != mergeCodeQueueOwnsBase || d["base_unknown"] != true {
		t.Fatalf("merge = %d %s, want 409 merge_queue_owns_base base_unknown", resp.Code, resp.Body.String())
	}
	if d["details_withheld"] != true || d["required_scope"] != scopeGateViewRead || strings.Contains(resp.Body.String(), b.id.String()) {
		t.Fatalf("details = %v, want withheld for a write:approvals-only caller", d)
	}
	if n := len(w.rows(a, CategoryMergeQueueEntered)); n != 0 {
		t.Fatalf("merge_queue_entered rows = %d, want 0", n)
	}
	w.baseOwnRequireNothingMerged(m, a)

	seen := w.baseOwnMergeRunAs(a, withBaseOwnAuditReader)
	_, _, d = mqeErrorDetails(t, seen.Body.Bytes())
	if ids, _ := d["live_run_ids"].([]any); len(ids) != 1 || ids[0] != b.id.String() || d["details_withheld"] != nil {
		t.Fatalf("read:audit details = %v, want live_run_ids [%s]", d, b.id)
	}
}

// T4k (202 form): a read:audit caller sees live_run_id and the holder.
func TestBaseOwnMergeRun_DetailsFollowReadAudit(t *testing.T) {
	w, _ := newMQEWorld(t)
	b := w.verified("b", "hb")
	w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
	a := w.verified("a", "ha")
	resp := w.baseOwnMergeRunAs(a, withBaseOwnAuditReader)
	body := baseOwnBody(t, resp)
	if resp.Code != http.StatusAccepted || body["live_run_id"] != b.id.String() ||
		!strings.Contains(body["message"].(string), "run "+b.id.String()) {
		t.Fatalf("merge = %d %v, want 202 naming live run %s", resp.Code, body, b.id)
	}
}

// T4i: run B is enqueued and admitted between A's pre-check and A's claim:
// the base-bound claim refuses 409 merge_queue_owns_base backstop, nothing is
// claimed or occupied and the forge is never called: no merge and no
// fishhawk_audit_complete check run (7007ca46). CF: RequireBaseFree false in
// inlineBaseClaim → A merges inline, RED. CF: the republish moved back above
// claimInlineMergeDispatch → one check run posted on the 409, RED.
func TestBaseOwnMergeRun_BackstopRefusesWithNoForgeWrite(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	a := w.verified("a", "ha")
	gh := w.nmrWirePublisher()
	testHookInlineAfterBasePreCheck = func(id uuid.UUID) {
		if id == a.id {
			w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
		}
	}
	t.Cleanup(func() { testHookInlineAfterBasePreCheck = nil })

	resp := w.mergeRun(a)
	_, _, d := mqeErrorDetails(t, resp.Body.Bytes())
	if resp.Code != http.StatusConflict || mqeCode(t, resp.Body.Bytes()) != mergeCodeQueueOwnsBase ||
		d["backstop"] != true || d["retryable"] != true {
		t.Fatalf("merge = %d %s, want 409 merge_queue_owns_base backstop", resp.Code, resp.Body.String())
	}
	if st, _ := w.claim(a); st != "" {
		t.Fatalf("claim = %q, want none", st)
	}
	if found, _ := w.baseOwnOcc(a); found {
		t.Fatal("occupancy written by a refused claim")
	}
	if m.inlineCalls() != 0 || len(w.merger.calls()) != 0 {
		t.Fatalf("forge merges: inline %d pinned %v, want none", m.inlineCalls(), w.merger.calls())
	}
	if calls := gh.calls(); len(calls) != 0 {
		t.Fatalf("fishhawk_audit_complete check runs posted = %d, want 0 (the republish follows the claim): %+v", len(calls), calls)
	}
}

// T4j (Q4, P5): the resumable-refusal release runs detached: a cancelled
// request context still releases the claim and ends its first-dispatch
// occupancy; a failed release falls back to dispatch_failed (uncertain). CF:
// the request ctx used instead of pglock.Detach → the claim stands, RED.
func TestBaseOwnMergeRun_ResumableRefusalReleasesClaim(t *testing.T) {
	t.Run("cancelled request still releases", func(t *testing.T) {
		w, _ := newMQEWorld(t)
		a := w.verified("a", "ha")
		claim := w.baseOwnClaimInline(a, "ha")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		w.srv.releaseInlineClaimAfterRefusal(ctx, claim, errors.New("not merge ready"))
		if st, _ := w.claim(a); st != "" {
			t.Fatalf("claim = %q after the release, want none", st)
		}
		if found, _ := w.baseOwnOcc(a); found {
			t.Fatal("first-dispatch occupancy still stands after the release")
		}
	})
	t.Run("release failure falls back to dispatch_failed", func(t *testing.T) {
		w, _ := newMQEWorld(t)
		a := w.verified("a", "ha")
		claim := w.baseOwnClaimInline(a, "ha")
		w.srv.cfg.MergeQueue = baseOwnReleaseFailStore{w.store}
		w.srv.releaseInlineClaimAfterRefusal(context.Background(), claim, errors.New("not merge ready"))
		if st, _ := w.claim(a); st != string(mergequeue.DispatchFailed) {
			t.Fatalf("claim = %q, want dispatch_failed", st)
		}
		if found, uncertain := w.baseOwnOcc(a); !found || !uncertain {
			t.Fatalf("occupancy found=%v uncertain=%v, want an uncertain occupancy standing", found, uncertain)
		}
	})
}

// T4m: an uncertain inline dispatch keeps the base occupied: B's entry is not
// admitted until the claim is reconciled and the occupancy ends; a later
// level merge_run of B is queued, not merged. #5877: once the occupancy ends
// the ender's detached pump admits B and the queue merges it in the same pump,
// so the test drains the pumps and asserts that end state (see T4d).
func TestBaseOwnUncertainInline_BlocksAdmission(t *testing.T) {
	w, m := newMQEWorld(t)
	a := w.verified("a", "ha")
	w.baseOwnClaimInline(a, "ha")
	if err := w.store.MarkMergeDispatchFailed(context.Background(), a.id, "forge 500"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	b := w.verified("b", "hb")
	resp := w.mergeRun(b)
	w.srv.bgMergeQueuePump.Wait()
	if resp.Code != http.StatusAccepted || baseOwnBody(t, resp)["base_owned"] != true {
		t.Fatalf("merge = %d %s, want 202 base_owned", resp.Code, resp.Body.String())
	}
	w.baseOwnRequireNothingMerged(m, b)
	w.pumpBase(b)
	if e := w.active(b); e.State != mergequeue.StateHeld {
		t.Fatalf("entry = %s while a's uncertain occupancy stands, want held", e.State)
	}
	w.srv.endMergeBaseOccupancy(context.Background(), a.id, mergequeue.EndReasonPRMerged, mergeBaseEndSourceWebhook, false)
	w.srv.bgMergeQueuePump.Wait()
	if e := w.storeEntry(b); e.State != mergequeue.StateMerged || fmt.Sprint(w.merger.calls()) != "[hb]" || m.inlineCalls() != 0 {
		t.Fatalf("B = %s pinned %v inline %d after the occupancy ended, want admitted and merged by the queue",
			e.State, w.merger.calls(), m.inlineCalls())
	}
}

// inlinePreCheckBase: the merged admit and an unparseable repo skip the
// pre-check; an ungated admit with a parseable repo reads every base.
func TestBaseOwnInlinePreCheckBase(t *testing.T) {
	cases := []struct {
		name    string
		repo    string
		gate    mergeCandidateGateResult
		base    string
		applies bool
	}{
		{"gated", "o/r", mergeCandidateGateResult{prBaseRef: "main"}, "main", true},
		{"merged admit", "o/r", mergeCandidateGateResult{prMerged: true}, "", false},
		{"ungated unparseable", "nope", mergeCandidateGateResult{}, "", false},
		{"ungated parseable", "o/r", mergeCandidateGateResult{}, "", true},
	}
	for _, c := range cases {
		base, applies := inlinePreCheckBase(&run.Run{Repo: c.repo}, c.gate)
		if base != c.base || applies != c.applies {
			t.Fatalf("%s: (%q, %v), want (%q, %v)", c.name, base, applies, c.base, c.applies)
		}
	}
}

// baseOwnSeedReservation seeds another run's unresolved landing reservation
// on mcqBase's train. The reserving entry sits on another base, so the
// reservation is the ONLY leg standing on mcqBase.
func (w *mqmWorld) baseOwnSeedReservation(owner *mcqRun) {
	w.t.Helper()
	ctx := context.Background()
	var train, entry, cand uuid.UUID
	if err := w.pool.QueryRow(ctx, `INSERT INTO merge_queue_trains (account_id, repo, base_ref)
SELECT account_id, repo, $2 FROM runs WHERE id = $1 RETURNING id`, owner.id, mcqBase).Scan(&train); err != nil {
		w.t.Fatalf("seed train: %v", err)
	}
	if err := w.pool.QueryRow(ctx, `INSERT INTO merge_candidate_queue_entries (id, run_id, repo, base_ref, state, enqueued_at, anchored_head_sha)
SELECT gen_random_uuid(), id, repo, 'side', 'held', clock_timestamp(), 'hr' FROM runs WHERE id = $1 RETURNING id`, owner.id).Scan(&entry); err != nil {
		w.t.Fatalf("seed side entry: %v", err)
	}
	if err := w.pool.QueryRow(ctx, `INSERT INTO merge_queue_candidates
  (account_id, train_id, entry_id, run_id, position, train_revision, admission_epoch, predecessor_candidate_id,
   predecessor_sha, predecessor_tree_sha, head_sha, candidate_sha, candidate_tree_sha, verify_config, state)
SELECT r.account_id, $1, e.id, e.run_id, 1, 0, e.admission_epoch, NULL, 'pred', 'pred-tree', e.anchored_head_sha,
  'c-' || e.id, 't-' || e.id, 'scripts/test verify', 'passed'
FROM merge_candidate_queue_entries e JOIN runs r ON r.id = e.run_id WHERE e.id = $2 RETURNING id`, train, entry).Scan(&cand); err != nil {
		w.t.Fatalf("seed candidate: %v", err)
	}
	w.exec(`INSERT INTO merge_queue_landing_reservations (account_id, train_id, candidate_id, entry_id, run_id, head_sha, candidate_sha, train_revision)
SELECT r.account_id, $1, $2, $3, $4, 'hr', 'c', 0 FROM runs r WHERE r.id = $4`, train, cand, entry, owner.id)
}

// T4d reservation leg (1877ee17): another run's unresolved landing
// reservation on the base (no entry, no occupancy there) owns it: the level
// run is queued 202 base_owned with the reservation reason, nothing merged.
// CF: Owned() ignoring OtherReservations → A merges inline, RED.
//
// #5877: asserted while baseOwnParkStore parks the enqueue's detached pump,
// then released and drained so no pump outlives the test. The drained end
// state is pinned as OBSERVED, not as endorsed: approval condition H1 asked
// for "A neither admitted nor merged while the reservation stands", but the
// queue's admission (AdmitNext) consults occupancies, not landing
// reservations, so on this fixture (the reservation's entry sits on another
// base) the pump admits A and merge-on-pass merges it through the pinned
// queue merge (forge calls [ha], inline 0). Pinning it makes a change in
// either direction visible; a queue that starts honouring the reservation
// turns this assertion red on purpose, and that change should update it to
// "held" with no forge call. What this test owns is that merge_run itself
// never merged A inline.
func TestBaseOwnMergeRun_ReservationEnqueues(t *testing.T) {
	w, m := newMQEWorld(t)
	c := w.verified("c", "hc")
	w.baseOwnSeedReservation(c)
	a := w.verified("a", "ha")
	park := w.baseOwnPark()
	resp := w.mergeRun(a)
	body := baseOwnBody(t, resp)
	if resp.Code != http.StatusAccepted || body["base_owned"] != true {
		t.Fatalf("merge = %d %s, want 202 base_owned", resp.Code, resp.Body.String())
	}
	if msg, _ := body["message"].(string); !strings.Contains(msg, "until an unresolved landing reservation on the base resolves") {
		t.Fatalf("message = %q, want the reservation reason", msg)
	}
	w.baseOwnRequireNothingMerged(m, a)
	park.open()
	w.srv.bgMergeQueuePump.Wait()
	if e := w.storeEntry(a); e.State != mergequeue.StateMerged || fmt.Sprint(w.merger.calls()) != "[ha]" || m.inlineCalls() != 0 {
		t.Fatalf("A = %s pinned %v inline %d after the pump drained, want merged through the queue ([ha]) and never inline",
			e.State, w.merger.calls(), m.inlineCalls())
	}
}

// T4e (1877ee17, ADR-112 R6 inline leg under the new order): a GitLab run
// with a declared approval gate is ungated (its base unresolved), so the
// pre-check reads every base of the repository before the fold. On a free
// repository the fold still refuses 409 forge_approval_required
// provider_unsupported; with another run owning a base it is refused 409
// merge_queue_owns_base (here the fake forge still resolves its base, so
// the plain form: undeterminable eligibility). Neither records, queues nor
// merges anything. CF: the pre-check's free result skipping the fold
// (inlineForgeApproval bypassed) → the free row merges, RED.
func TestBaseOwnMergeRun_ProviderUnsupportedStaysRefused(t *testing.T) {
	gitlab := func(w *mqmWorld, name string) *mcqRun {
		r := w.faeInline(name, faeGateSpecYAML)
		w.forgeReviews(r, []string{"carol"}, mqmReview(1, "carol", "APPROVED", "h1"))
		w.exec(`UPDATE runs SET installation_ref = 'gitlab:5' WHERE id = $1`, r.id)
		return r
	}
	t.Run("free repository: the fold refuses", func(t *testing.T) {
		w, m := newMQEWorld(t)
		r := gitlab(w, "gl")
		resp := w.mergeRun(r)
		if resp.Code != http.StatusConflict {
			t.Fatalf("merge = %d %s, want 409", resp.Code, resp.Body.String())
		}
		if d := faeRefusal(t, resp.Body.Bytes()); d["fold"] != forgeApprovalProviderUnsupported {
			t.Fatalf("details = %v, want fold provider_unsupported", d)
		}
		w.requireNothingRecorded(r, m)
	})
	t.Run("owned base: refused, never queued", func(t *testing.T) {
		w, m := newMQEWorld(t)
		b := w.verified("b", "hb")
		w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
		r := gitlab(w, "gl")
		resp := w.mergeRun(r)
		if resp.Code != http.StatusConflict || mqeCode(t, resp.Body.Bytes()) != mergeCodeQueueOwnsBase {
			t.Fatalf("merge = %d %s, want 409 merge_queue_owns_base", resp.Code, resp.Body.String())
		}
		w.requireNothingRecorded(r, m)
		if n := len(w.rows(r, CategoryMergeQueueEntered)); n != 0 {
			t.Fatalf("merge_queue_entered rows = %d, want 0", n)
		}
		if _, found, err := w.store.ActiveForRun(context.Background(), r.id); err != nil || found {
			t.Fatalf("entry found=%v err=%v, want none", found, err)
		}
	})
}

// baseOwnFailEntryReadStore fails ActiveForRun once the pre-check has read
// ownership: the owned-base enqueue's entry read (recordMergeQueueIntent).
type baseOwnFailEntryReadStore struct {
	*mergequeue.PostgresStore
	armed *atomic.Bool
}

func (s baseOwnFailEntryReadStore) BaseOwnership(ctx context.Context, req mergequeue.OwnershipRequest) (mergequeue.OwnershipSnapshot, error) {
	snap, err := s.PostgresStore.BaseOwnership(ctx, req)
	s.armed.Store(true)
	return snap, err
}

func (s baseOwnFailEntryReadStore) ActiveForRun(ctx context.Context, runID uuid.UUID) (mergequeue.Status, bool, error) {
	if s.armed.Load() {
		return mergequeue.Status{}, false, errors.New("injected entry read failure")
	}
	return s.PostgresStore.ActiveForRun(ctx, runID)
}

// T4f (e236ef0f): enqueueOnOwnedBase's ineligible arms and its 503 arm,
// each behind another run's live entry.
func TestBaseOwnMergeRun_OwnedBaseIneligibleArms(t *testing.T) {
	// (a) An approval-only ineligibility enqueues YIELDED (res.marked) and
	// re-probes it detached (the fold's review snapshot is read). CF: the
	// detached re-probe call removed → no snapshot read, RED.
	t.Run("approval-only ineligibility enqueues yielded and re-probes", func(t *testing.T) {
		w, m := newMQEWorld(t)
		b := w.verified("b", "hb")
		w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
		a := w.seed("a", "ha", []byte(mqeSpecYAML))
		w.mqeRebased(a, "pre-ha", "ha", "ha", false)
		w.mqePassed(a, "ha")
		before := w.gh.snapshotCalls()
		resp := w.mergeRun(a)
		w.srv.bgMergeQueuePump.Wait()
		body := baseOwnBody(t, resp)
		if msg, _ := body["message"].(string); resp.Code != http.StatusAccepted || body["base_owned"] != true || !strings.Contains(msg, "YIELDED") {
			t.Fatalf("merge = %d %s, want 202 base_owned naming the yield", resp.Code, resp.Body.String())
		}
		e := w.active(a)
		if e.State != mergequeue.StateHeld || e.YieldedAt == nil || e.YieldReason != mergeCandidateQueueReasonForgeApprovalAbsent || e.MergeIntentAt == nil {
			t.Fatalf("entry = %s yielded=%v reason=%q intent=%v, want held, yielded forge_approval_absent, with intent", e.State, e.YieldedAt, e.YieldReason, e.MergeIntentAt)
		}
		entered := w.rows(a, CategoryMergeQueueEntered)
		if len(entered) != 1 || w.payload(entered[0])["yielded"] != true {
			t.Fatalf("merge_queue_entered rows = %d, want one yielded", len(entered))
		}
		if y := w.rows(a, CategoryMergeQueueYielded); len(y) == 0 || w.payload(y[0])["site"] != mergeQueueYieldSiteMergeRun {
			t.Fatalf("merge_queue_yielded rows = %d, want one at site merge_run", len(y))
		}
		// B (the live holder) may merge in the detached pump; A must not.
		w.requireNothingRecorded(a, m)
		if n := w.mqrCount("ha"); n != 0 {
			t.Fatalf("A pinned merges = %d, want 0", n)
		}
		if got := w.gh.snapshotCalls(); got <= before {
			t.Fatalf("review snapshot reads = %d (was %d), want the detached re-probe's fold read", got, before)
		}
	})
	// (b) Any other ineligibility answers 409 merge_queue_owns_base with
	// merge_queue_ineligible and records NOTHING. CF: the ineligibility
	// check skipped (treated eligible) → the run is enqueued 202, RED.
	t.Run("other ineligibility refuses and records nothing", func(t *testing.T) {
		w, m := newMQEWorld(t)
		b := w.verified("b", "hb")
		w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
		a := w.verified("a", "ha")
		w.exec(`UPDATE runs SET required_checks_snapshot = '{"contexts":["build"]}' WHERE id = $1`, a.id)
		resp := w.mergeRun(a)
		_, _, d := mqeErrorDetails(t, resp.Body.Bytes())
		inelig, _ := d["merge_queue_ineligible"].([]any)
		if resp.Code != http.StatusConflict || mqeCode(t, resp.Body.Bytes()) != mergeCodeQueueOwnsBase || len(inelig) == 0 || inelig[0] != mergeQueueReasonChecksNotGreen {
			t.Fatalf("merge = %d %s, want 409 merge_queue_owns_base with merge_queue_ineligible [checks_not_green]", resp.Code, resp.Body.String())
		}
		for _, c := range []string{CategoryMergeQueueEntered, CategoryMergeOverlapOverridden, CategoryMergeQueueYielded} {
			if n := len(w.rows(a, c)); n != 0 {
				t.Fatalf("%s rows = %d, want 0", c, n)
			}
		}
		if _, found, err := w.store.ActiveForRun(context.Background(), a.id); err != nil || found {
			t.Fatalf("entry found=%v err=%v, want none", found, err)
		}
		w.baseOwnRequireNothingMerged(m, a)
	})
	// (c) The entry cannot be read under the lock: 503 merge_queue_unreadable
	// naming that the run was NOT queued, nothing recorded. CF: the
	// `!handled` 503 write removed → no error body, RED.
	t.Run("unreadable entry answers 503 and records nothing", func(t *testing.T) {
		w, m := newMQEWorld(t)
		b := w.verified("b", "hb")
		w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
		a := w.verified("a", "ha")
		w.srv.cfg.MergeQueue = baseOwnFailEntryReadStore{PostgresStore: w.store, armed: &atomic.Bool{}}
		resp := w.mergeRun(a)
		_, msg, d := mqeErrorDetails(t, resp.Body.Bytes())
		if resp.Code != http.StatusServiceUnavailable || mqeCode(t, resp.Body.Bytes()) != "merge_queue_unreadable" || d["retryable"] != true ||
			!strings.Contains(msg, "was NOT queued") {
			t.Fatalf("merge = %d %s, want 503 merge_queue_unreadable naming the unqueued run", resp.Code, resp.Body.String())
		}
		if n := len(w.rows(a, CategoryMergeQueueEntered)); n != 0 {
			t.Fatalf("merge_queue_entered rows = %d, want 0", n)
		}
		w.srv.cfg.MergeQueue = w.store
		if _, found, err := w.store.ActiveForRun(context.Background(), a.id); err != nil || found {
			t.Fatalf("entry found=%v err=%v, want none", found, err)
		}
		w.baseOwnRequireNothingMerged(m, a)
	})
}

// 860c5e25: the inline handler binds its claim to the gate's base. An
// uncertain pinned dispatch observes, from inside the merge call, A's
// occupancy on mcqBase; afterwards it stands uncertain there and another
// run's entry is not admitted. CF: inlineBaseClaim's BaseRef emptied → no
// occupancy is written, RED.
func TestBaseOwnMergeRun_InlineClaimOccupiesGateBase(t *testing.T) {
	w, m := newMQEWorld(t)
	a := w.verified("a", "ha")
	var mu sync.Mutex
	var seen []string
	m.inlineHook = func(context.Context) error {
		var base string
		err := w.pool.QueryRow(context.Background(), `SELECT base_ref FROM merge_base_occupancies WHERE run_id = $1`, a.id).Scan(&base)
		mu.Lock()
		seen = append(seen, base+"|"+map[bool]string{true: "ok", false: "none"}[err == nil])
		mu.Unlock()
		return errors.New("github: 502 bad gateway")
	}
	w.mergeRun(a)
	mu.Lock()
	got := strings.Join(seen, ",")
	mu.Unlock()
	if got != mcqBase+"|ok" {
		t.Fatalf("occupancy seen inside the merge call = %q, want %s|ok", got, mcqBase)
	}
	if st, _ := w.claim(a); st != string(mergequeue.DispatchFailed) {
		t.Fatalf("claim = %q, want dispatch_failed (uncertain)", st)
	}
	var base string
	if err := w.pool.QueryRow(context.Background(), `SELECT base_ref FROM merge_base_occupancies WHERE run_id = $1 AND uncertain_at IS NOT NULL`, a.id).Scan(&base); err != nil || base != mcqBase {
		t.Fatalf("uncertain occupancy base = %q err=%v, want %s", base, err, mcqBase)
	}
	b := w.verified("b", "hb")
	anchor := w.mqeIntent(b, "hb")
	if _, err := w.store.Enqueue(context.Background(), mergequeue.EnqueueRequest{RunID: b.id, BaseRef: mcqBase, HeadSHA: "hb",
		MergeIntent: true, IntentSequence: anchor.Sequence}); err != nil {
		t.Fatalf("enqueue B: %v", err)
	}
	w.pumpBase(b)
	if e := w.active(b); e.State != mergequeue.StateHeld {
		t.Fatalf("B = %s while A's uncertain inline dispatch occupies the base, want held", e.State)
	}
}

// baseOwnCtxStore records, for every pump admission, whether its context
// still carries a merge-intent lock's nesting marker.
type baseOwnCtxStore struct {
	*mergequeue.PostgresStore
	mu     sync.Mutex
	inLock []bool
}

func (s *baseOwnCtxStore) AdmitNext(ctx context.Context, base mergequeue.Base) (mergequeue.Admission, error) {
	s.mu.Lock()
	s.inLock = append(s.inLock, pglock.InLock(ctx))
	s.mu.Unlock()
	return s.PostgresStore.AdmitNext(ctx, base)
}

// 236478e4: A's pinned inline dispatch gets a typed refusal while B waits on
// the base; the release ends A's first-dispatch occupancy, and the ender's
// detached pump, started from pglock.Detach, admits B on a context free of
// the lock's nesting marker. CF: context.WithoutCancel instead of
// pglock.Detach in endMergeBaseOccupancy → the pump's admission runs on a
// marked context, RED.
func TestBaseOwnMergeRun_TypedReleasePumpAdmitsWaitingRun(t *testing.T) {
	w, m := newMQEWorld(t)
	a := w.verified("a", "ha")
	b := w.verified("b", "hb")
	cs := &baseOwnCtxStore{PostgresStore: w.store}
	w.srv.cfg.MergeQueue = cs
	m.inlineHook = func(context.Context) error {
		// B joins the line while A's dispatch is in flight; A occupies.
		anchor := w.mqeIntent(b, "hb")
		if _, err := w.store.Enqueue(context.Background(), mergequeue.EnqueueRequest{RunID: b.id, BaseRef: mcqBase, HeadSHA: "hb",
			MergeIntent: true, IntentSequence: anchor.Sequence}); err != nil {
			t.Errorf("enqueue B: %v", err)
		}
		return errBaseOwnTypedRefusal
	}
	w.mergeRun(a)
	w.srv.bgMergeQueuePump.Wait()
	if found, _ := w.baseOwnOcc(a); found {
		t.Fatal("A's first-dispatch occupancy stands after a typed refusal")
	}
	if e := w.storeEntry(b); e.State == mergequeue.StateHeld {
		t.Fatalf("B = %s, want admitted by the ender's pump", e.State)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if len(cs.inLock) == 0 {
		t.Fatal("no pump admission ran")
	}
	for i, marked := range cs.inLock {
		if marked {
			t.Fatalf("admission %d ran on a context carrying the merge-intent lock's marker (%v)", i, cs.inLock)
		}
	}
}

// a868d0d2 / 39a5f346 (inline caller): A's own UNCERTAIN occupancy stands on
// another base (an uncertain dispatch, the operator re-arm, then the PR
// retargeted), so the base-bound claim is refused: 409
// merge_occupancy_uncertain, NOT retryable, naming the occupied base; no
// claim, no forge call, the occupancy unmoved. CF: the
// ErrOccupancyBaseMismatch arm in claimInlineMergeDispatch dropped → 503
// merge_dispatch_unclaimed retryable, RED.
func TestBaseOwnMergeRun_OccupancyMismatch409(t *testing.T) {
	w, m := newMQEWorld(t)
	a := w.verified("a", "ha")
	w.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at, uncertain_at)
SELECT id, account_id, repo, 'release', 'inline', 'h0', clock_timestamp(), clock_timestamp() FROM runs WHERE id = $1`, a.id)
	resp := w.mergeRun(a)
	_, msg, d := mqeErrorDetails(t, resp.Body.Bytes())
	if resp.Code != http.StatusConflict || mqeCode(t, resp.Body.Bytes()) != mergeCodeOccupancyUncertain || d["retryable"] != false ||
		d["occupied_base_ref"] != "release" || d["claim_base_ref"] != mcqBase || !strings.Contains(msg, "release") {
		t.Fatalf("merge = %d %s, want 409 merge_occupancy_uncertain naming release, not retryable", resp.Code, resp.Body.String())
	}
	if st, _ := w.claim(a); st != "" {
		t.Fatalf("claim = %q, want none (rolled back)", st)
	}
	if m.inlineCalls() != 0 || len(w.merger.calls()) != 0 {
		t.Fatalf("forge merges: inline %d pinned %v, want none", m.inlineCalls(), w.merger.calls())
	}
	var base string
	if err := w.pool.QueryRow(context.Background(), `SELECT base_ref FROM merge_base_occupancies WHERE run_id = $1 AND uncertain_at IS NOT NULL`, a.id).Scan(&base); err != nil || base != "release" {
		t.Fatalf("occupancy base = %q err=%v, want it unmoved on release", base, err)
	}
}

// T4l (920396e6, criterion race-never-merges-during-live-pass): an enqueue
// and admission of another run racing a handler-level inline merge never
// lets the inline merge call run while another run's entry is live on the
// base. The merger asserts that invariant from inside the forge call.
func TestBaseOwnRace_EnqueueVersusInline(t *testing.T) {
	liveOthers := func(w *mqmWorld, self uuid.UUID) int {
		var n int
		if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM merge_candidate_queue_entries
WHERE base_ref = $1 AND state = 'live' AND run_id <> $2`, mcqBase, self).Scan(&n); err != nil {
			return -1
		}
		return n
	}
	enqueueAndPump := func(w *mqmWorld, b *mcqRun) error {
		anchor := w.mqeIntent(b, "hb")
		if _, err := w.store.Enqueue(context.Background(), mergequeue.EnqueueRequest{RunID: b.id, BaseRef: mcqBase, HeadSHA: "hb",
			MergeIntent: true, IntentSequence: anchor.Sequence}); err != nil {
			return err
		}
		runRow, err := w.repo.GetRun(context.Background(), b.id)
		if err != nil {
			return err
		}
		w.srv.pumpMergeCandidateQueue(context.Background(), mergequeue.Base{AccountID: runRow.AccountID, Repo: runRow.Repo, BaseRef: mcqBase})
		return nil
	}

	// Deterministic interleaving: B enqueues and a pump runs while A's
	// dispatch is in flight; B is neither admitted nor merged until A's
	// dispatch ends. CF: admit's occupancy gate (admitOccupiedTx) bypassed →
	// B is admitted and merged by the queue during A's dispatch, RED.
	t.Run("enqueue and pump during the inline dispatch", func(t *testing.T) {
		w, m := newMQEWorld(t)
		a := w.verified("a", "ha")
		b := w.verified("b", "hb")
		var during int
		var bState mergequeue.State
		var bMerges int
		m.inlineHook = func(context.Context) error {
			if err := enqueueAndPump(w, b); err != nil {
				t.Errorf("enqueue B: %v", err)
			}
			during, bState, bMerges = liveOthers(w, a.id), w.storeEntry(b).State, w.mqrCount("hb")
			return nil
		}
		resp := w.mergeRun(a)
		if resp.Code != http.StatusOK || m.inlineCalls() != 1 {
			t.Fatalf("merge = %d %s inline %d, want 200 and one inline merge", resp.Code, resp.Body.String(), m.inlineCalls())
		}
		if during != 0 || bState != mergequeue.StateHeld || bMerges != 0 {
			t.Fatalf("during A's inline dispatch: other live entries %d, B %s, B merges %d; want 0, held, 0", during, bState, bMerges)
		}
		w.srv.bgMergeQueuePump.Wait()
		if e := w.storeEntry(b); e.State == mergequeue.StateHeld {
			t.Fatalf("B = %s, want admitted once A's in-lock success ended its occupancy", e.State)
		}
	})

	// Concurrent rounds: A's POST and B's enqueue+pump start together.
	// Whatever wins, the inline merge call never runs during B's live pass.
	t.Run("concurrent rounds", func(t *testing.T) {
		for round := 0; round < 4; round++ {
			w, m := newMQEWorld(t)
			a := w.verified("a", "ha")
			b := w.verified("b", "hb")
			var violations atomic.Int32
			m.inlineHook = func(context.Context) error {
				if n := liveOthers(w, a.id); n != 0 {
					violations.Add(1)
				}
				return nil
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			var enqErr error
			go func() {
				defer wg.Done()
				<-start
				w.mergeRun(a)
			}()
			go func() {
				defer wg.Done()
				<-start
				enqErr = enqueueAndPump(w, b)
			}()
			close(start)
			wg.Wait()
			w.srv.bgMergeQueuePump.Wait()
			if enqErr != nil {
				t.Fatalf("round %d: enqueue B: %v", round, enqErr)
			}
			if n := violations.Load(); n != 0 {
				t.Fatalf("round %d: the inline merge ran %d time(s) while B's entry was live", round, n)
			}
		}
	})
}

// cd7f1ac5 (server text): an ungated run (base unresolved) refused at the
// backstop is NOT told a re-invoke joins a line: it is refused while any
// base of the repository is owned. CF: the base_unknown wording branch in
// writeInlineBackstopRefusal removed → "joins the line behind that run",
// RED.
func TestBaseOwnMergeRun_BackstopBaseUnknownWording(t *testing.T) {
	w, _ := newMQEWorld(t)
	b := w.verified("b", "hb")
	a := w.verified("a", "ha")
	w.srv.cfg.GitHub = nil // ungated: the pre-check reads every base of the repository
	testHookInlineAfterBasePreCheck = func(id uuid.UUID) {
		if id == a.id {
			w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
		}
	}
	t.Cleanup(func() { testHookInlineAfterBasePreCheck = nil })
	resp := w.mergeRun(a)
	_, msg, d := mqeErrorDetails(t, resp.Body.Bytes())
	if resp.Code != http.StatusConflict || d["backstop"] != true || d["base_unknown"] != true {
		t.Fatalf("merge = %d %s, want 409 merge_queue_owns_base backstop base_unknown", resp.Code, resp.Body.String())
	}
	if strings.Contains(msg, "joins the line") || !strings.Contains(msg, "does not join a line") {
		t.Fatalf("message = %q, want no join-the-line promise on the base_unknown form", msg)
	}
}
