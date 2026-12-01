package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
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
func TestBaseOwnMergeRun_LevelRunEnqueuesBehindLiveEntry(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
	a := w.verified("a", "ha")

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
}

// T4b: behind another run's HELD entry (no live holder) the level run is
// queued too.
func TestBaseOwnMergeRun_HeldEnqueues(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	w.intentEntry(b, "hb", mergequeue.PhaseVerifying)
	e := w.active(b)
	if _, err := w.store.Unadmit(context.Background(), e.ID, e.AdmissionEpoch); err != nil {
		t.Fatalf("unadmit: %v", err)
	}
	a := w.verified("a", "ha")
	resp := w.mergeRun(a)
	if resp.Code != http.StatusAccepted || baseOwnBody(t, resp)["base_owned"] != true {
		t.Fatalf("merge = %d %s, want 202 base_owned", resp.Code, resp.Body.String())
	}
	w.baseOwnRequireNothingMerged(m, a)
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
// queued and its entry waits until the occupancy ends. CF: the pre-check's
// occupancy leg skipped (Owned ignores OtherOccupancies) → merges inline, RED.
func TestBaseOwnMergeRun_OccupancyOnlyEnqueues(t *testing.T) {
	w, m := newMQEWorld(t)
	c := w.verified("c", "hc")
	w.baseOwnClaimInline(c, "hc")
	a := w.verified("a", "ha")
	resp := w.mergeRun(a)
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
	w.pumpBase(a)
	if e := w.active(a); e.State != mergequeue.StateLive {
		t.Fatalf("entry = %s after the occupancy ended, want live", e.State)
	}
}

// T4e (Q6): a run is never owned by its own live entry, so a level
// merge_run on it behaves as today (merges inline).
func TestBaseOwnMergeRun_OwnLiveEntryAsToday(t *testing.T) {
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
	resp := w.mergeRun(a)
	if resp.Code != http.StatusOK || m.inlineCalls() != 1 {
		t.Fatalf("merge = %d %s inline %d, want today's 200 inline merge", resp.Code, resp.Body.String(), m.inlineCalls())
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
// claimed or occupied and the forge is never called. CF: RequireBaseFree
// false in inlineBaseClaim → A merges inline, RED.
func TestBaseOwnMergeRun_BackstopRefusesWithNoForgeWrite(t *testing.T) {
	w, m := newMQEWorld(t)
	b := w.verified("b", "hb")
	a := w.verified("a", "ha")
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
// level merge_run of B is queued, not merged.
func TestBaseOwnUncertainInline_BlocksAdmission(t *testing.T) {
	w, m := newMQEWorld(t)
	a := w.verified("a", "ha")
	w.baseOwnClaimInline(a, "ha")
	if err := w.store.MarkMergeDispatchFailed(context.Background(), a.id, "forge 500"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	b := w.verified("b", "hb")
	resp := w.mergeRun(b)
	if resp.Code != http.StatusAccepted || baseOwnBody(t, resp)["base_owned"] != true {
		t.Fatalf("merge = %d %s, want 202 base_owned", resp.Code, resp.Body.String())
	}
	w.baseOwnRequireNothingMerged(m, b)
	w.pumpBase(b)
	if e := w.active(b); e.State != mergequeue.StateHeld {
		t.Fatalf("entry = %s while a's uncertain occupancy stands, want held", e.State)
	}
	w.srv.endMergeBaseOccupancy(context.Background(), a.id, mergequeue.EndReasonPRMerged, mergeBaseEndSourceWebhook, false)
	w.pumpBase(b)
	if e := w.active(b); e.State != mergequeue.StateLive {
		t.Fatalf("entry = %s after the occupancy ended, want live", e.State)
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
