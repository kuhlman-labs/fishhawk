package server

// Slice 1 of #6198: the watch status renders every run dispatch hold through
// the composer's runRowVisible. Fixtures are seeded BY CONSTRUCTION: the
// parent P's account and repository are set on the fake run row, and P's set
// row carries a unique reason marker and the holder github:hidden-holder.
// Children C (live, host-spawnable, pending implement) and C2 (plan gate)
// are DecomposedFrom P and inherit its hold.

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const (
	wdrReasonMarker = "wdr-redact-marker-51c9e0"
	wdrHolder       = "github:hidden-holder"
)

// wdrWorld is fixture H on the watch status: P in parentAcct (repository
// parentRepo) held with the marker; C and C2 in account A, both
// DecomposedFrom P, linked by running items of a campaign in account A.
type wdrWorld struct {
	f        *wstFixture
	p, c, c2 *run.Run
}

// newWdrWorld seeds the world. untilMerged, when non-nil, is the until_merged
// target of P's hold.
func newWdrWorld(t *testing.T, f *wstFixture, parentAcct, parentRepo string, untilMerged *run.Run) *wdrWorld {
	t.Helper()
	w := &wdrWorld{f: f}
	w.p = seedRun(f.runs.fakeRepo, parentRepo, "feature_change", run.StateRunning, wsNow.Add(-2*time.Hour))
	w.p.AccountID = parentAcct
	payload := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: wdrReasonMarker, Actor: wdrHolder}
	if untilMerged != nil {
		payload.UntilMerged = []untilMergedTarget{{Ref: untilMerged.ID.String(), RunID: untilMerged.ID.String()}}
	}
	untilMergedWstSeed(f.aud, w.p.ID, CategoryRunDispatchHoldSet, 5, payload)
	w.c, _ = f.run(wstAcctA, true)
	w.c2, _ = f.planGateRun(wstAcctA)
	f.runs.mu.Lock()
	w.c.DecomposedFrom, w.c2.DecomposedFrom = &w.p.ID, &w.p.ID
	f.runs.mu.Unlock()
	f.campaign(wstAcctA, campaign.StateRunning,
		&campaign.Item{IssueRef: "issue:61", State: campaign.ItemStateRunning, RunID: &w.c.ID},
		&campaign.Item{IssueRef: "issue:62", State: campaign.ItemStateRunning, RunID: &w.c2.ID})
	return w
}

// wdrItem returns the watch item linking runID.
func wdrItem(t *testing.T, m map[string]any, runID string) map[string]any {
	t.Helper()
	for _, c := range wstCampaigns(m) {
		for _, it := range wstItems(c) {
			if it["run_id"] == runID {
				return it
			}
		}
	}
	t.Fatalf("no watch item links run %s", runID)
	return nil
}

// wdrAssertRedacted requires hold to be exactly {held: true, inherited: true}.
func wdrAssertRedacted(t *testing.T, where string, hold any) {
	t.Helper()
	h, _ := hold.(map[string]any)
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "held,inherited" || h["held"] != true || h["inherited"] != true {
		t.Fatalf("%s dispatch_hold = %v; want exactly {held: true, inherited: true}", where, hold)
	}
}

// wdrMarshal re-encodes v so a subtree can be searched for an id.
func wdrMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestWatchStatusDispatchHoldRedaction_HiddenAncestor: a token caller in
// account A reads C and C2, both held through P in account B. runs[] and
// items[].awaiting carry the redacted hold; C's awaiting reads dispatch_held
// with the inherited next_step; C2 keeps gate_approval (approval condition
// 4) with the redacted hold attached and plan_gate suppressed by the
// UNREDACTED presence decision; nothing names P, its reason or its holder.
func TestWatchStatusDispatchHoldRedaction_HiddenAncestor(t *testing.T) {
	f := newWatchStatusFixture(t)
	w := newWdrWorld(t, f, wstAcctB, wstRepo, nil)
	raw, m := f.body(wstIdentity(wstAcctA))

	wdrAssertRedacted(t, "runs[C]", untilMergedWstRunHold(t, m, w.c.ID))
	wdrAssertRedacted(t, "runs[C2]", untilMergedWstRunHold(t, m, w.c2.ID))

	itC := wdrItem(t, m, w.c.ID.String())
	awC, _ := itC["awaiting"].(map[string]any)
	if awC == nil {
		t.Fatalf("C item carries no awaiting block: %v", itC)
	}
	wdrAssertRedacted(t, "items[C].awaiting", awC["dispatch_hold"])
	if awC["reason"] != awaitingReasonDispatchHeld || awC["next_step"] != awaitingNextStepDispatchHeldInherited {
		t.Fatalf("C awaiting reason/next_step = %v / %v; want dispatch_held with the inherited next_step", awC["reason"], awC["next_step"])
	}
	if ns, _ := awC["next_step"].(string); strings.Contains(ns, "names the held run") {
		t.Fatalf("C next_step = %q; a redacted hold names no held run", ns)
	}

	itC2 := wdrItem(t, m, w.c2.ID.String())
	awC2, _ := itC2["awaiting"].(map[string]any)
	if awC2 == nil || awC2["reason"] != awaitingReasonGateApproval {
		t.Fatalf("C2 awaiting = %v; want gate_approval kept (approval condition 4)", awC2)
	}
	wdrAssertRedacted(t, "items[C2].awaiting", awC2["dispatch_hold"])
	if pg, ok := itC2["plan_gate"]; ok && pg != nil {
		t.Fatalf("C2 plan_gate = %v; a hidden ancestor's hold still suppresses it", pg)
	}

	if strings.Contains(raw, wdrReasonMarker) || strings.Contains(raw, wdrHolder) {
		t.Fatalf("watch body carries the hidden ancestor's reason or holder:\n%s", raw)
	}
	pid := w.p.ID.String()
	for where, v := range map[string]any{"runs": m["runs"], "unavailable": m["unavailable"], "awaiting C": awC, "awaiting C2": awC2} {
		if strings.Contains(wdrMarshal(t, v), pid) {
			t.Fatalf("%s names the hidden ancestor %s: %v", where, pid, v)
		}
	}
	st, ok := m["stranded_stages"].([]any)
	if !ok {
		t.Fatalf("stranded_stages absent:\n%s", raw)
	}
	if strings.Contains(wdrMarshal(t, st), w.c.ID.String()) {
		t.Fatalf("stranded_stages = %v; a held run (redacted hold) is never stranded", st)
	}
}

// TestWatchStatusDispatchHoldRedaction_SeatUntenantedAncestor: a watch seat
// {A, wstRepo} reads C, whose ancestor P is UNTENANTED in the seat's own
// repository. The seat rule's exact account match hides P, so runs[C]
// carries the redacted hold.
func TestWatchStatusDispatchHoldRedaction_SeatUntenantedAncestor(t *testing.T) {
	f := newWatchStatusFixture(t)
	w := newWdrWorld(t, f, "", wstRepo, nil)
	rec := f.getAs(wstSeatIdentity(wstAcctA), wstRepo, wstSeat())
	if rec.Code != 200 {
		t.Fatalf("watch status = %d %s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	wdrAssertRedacted(t, "runs[C]", untilMergedWstRunHold(t, m, w.c.ID))
	if strings.Contains(rec.Body.String(), wdrReasonMarker) {
		t.Fatalf("seat body carries the untenanted ancestor's reason:\n%s", rec.Body.String())
	}
}

// TestWatchStatusDispatchHoldRedaction_VisibleAncestor: P in the caller's own
// account renders in full on every surface, with today's next_step, and
// C2's plan_gate stays suppressed (no over-redaction).
func TestWatchStatusDispatchHoldRedaction_VisibleAncestor(t *testing.T) {
	f := newWatchStatusFixture(t)
	w := newWdrWorld(t, f, wstAcctA, wstRepo, nil)
	_, m := f.body(wstIdentity(wstAcctA))
	pid := w.p.ID.String()
	// The reason arrives inside the watch text envelope (watch_containment.go).
	if h := untilMergedWstRunHold(t, m, w.c.ID); h["held_run_id"] != pid || h["inherited"] != true || h["held_by"] != wdrHolder ||
		!strings.Contains(wdrMarshal(t, h["reason"]), wdrReasonMarker) {
		t.Fatalf("runs[C] dispatch_hold = %v; want P's full inherited hold", h)
	}
	awC, _ := wdrItem(t, m, w.c.ID.String())["awaiting"].(map[string]any)
	h, _ := awC["dispatch_hold"].(map[string]any)
	if h["held_run_id"] != pid || awC["next_step"] != awaitingNextSteps[awaitingReasonDispatchHeld] {
		t.Fatalf("C awaiting = %v; want P's full hold and today's next_step", awC)
	}
	itC2 := wdrItem(t, m, w.c2.ID.String())
	if pg, ok := itC2["plan_gate"]; ok && pg != nil {
		t.Fatalf("C2 plan_gate = %v; want suppressed by the visible hold", pg)
	}
}

// wdrUntilMergedEntries returns the run ids of every dispatch_hold_until_merged
// unavailable entry.
func wdrUntilMergedEntries(m map[string]any) []string {
	var out []string
	list, _ := m["unavailable"].([]any)
	for _, u := range list {
		e, _ := u.(map[string]any)
		if e["source"] == watchSourceDispatchHoldUntilMerged {
			id, _ := e["run_id"].(string)
			out = append(out, id)
		}
	}
	return out
}

// TestWatchStatusDispatchHoldRedaction_UntilMergedUnknownTargetHidden
// (operator item 3): P holds until a target whose merge evidence read fails
// (state unknown). With P hidden, no dispatch_hold_until_merged entry is
// emitted on either path (live runs, item plan gate). The visible arm on the
// SAME fixture names the entry for C and C2, proving the fixture yields an
// unknown target.
func TestWatchStatusDispatchHoldRedaction_UntilMergedUnknownTargetHidden(t *testing.T) {
	for _, tc := range []struct {
		name, parentAcct string
		wantNamed        bool
	}{
		{"hidden ancestor names nothing", wstAcctB, false},
		{"visible ancestor names C and C2", wstAcctA, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			f.cfg.AuditRepo = &untilMergedWstAudit{wstAudit: f.aud, failCategory: CategoryPRMerged}
			target := seedRun(f.runs.fakeRepo, wstRepo, "feature_change", run.StateRunning, wsNow.Add(-3*time.Hour))
			w := newWdrWorld(t, f, tc.parentAcct, wstRepo, target)
			_, m := f.body(wstIdentity(wstAcctA))
			got := wdrUntilMergedEntries(m)
			has := func(id string) bool {
				for _, g := range got {
					if g == id {
						return true
					}
				}
				return false
			}
			if !tc.wantNamed {
				if len(got) != 0 {
					t.Fatalf("dispatch_hold_until_merged entries = %v; a hidden ancestor's unknown target must name nothing", got)
				}
				return
			}
			if !has(w.c.ID.String()) || !has(w.c2.ID.String()) {
				t.Fatalf("dispatch_hold_until_merged entries = %v; want C %s and C2 %s named (fixture validity)", got, w.c.ID, w.c2.ID)
			}
		})
	}
}

// wdrStrandedSince returns the since of runID's stranded_stages entry, or ""
// with the run not listed.
func wdrStrandedSince(t *testing.T, m map[string]any, runID uuid.UUID) string {
	t.Helper()
	st, ok := m["stranded_stages"].([]any)
	if !ok {
		t.Fatalf("stranded_stages absent: %v", m["unavailable"])
	}
	for _, e := range st {
		row, _ := e.(map[string]any)
		if row["run_id"] == runID.String() {
			s, _ := row["since"].(string)
			return s
		}
	}
	return ""
}

// TestWatchStatusDispatchHoldRedaction_StrandedSinceIgnoresHiddenAncestorClear
// (#6201 slice 2): the stranded since folds an ancestor's hold clears only
// when runRowVisible admits the ancestor. Mechanism: C (account A, host-
// spawnable) has a pending implement stage quiet for 30 minutes, far past the
// 10-minute stranded bound, and is DecomposedFrom P, which carries a
// set-then-cleared hold whose cleared row is ONE minute old (so P holds
// nothing and C inherits no hold). Folding P's clear moves since to one
// minute ago and drops C out of stranded_stages. Hidden arm (P in account B):
// C IS stranded with since = the stage's own UpdatedAt, and the body names
// neither P nor the clear time; deleting the runRowVisible skip in
// latestHoldClear folds the fresh clear and C drops out (RED). Visible arm
// (P in account A): C is NOT stranded, so a skip made unconditional (never
// folding ancestors) goes RED here.
func TestWatchStatusDispatchHoldRedaction_StrandedSinceIgnoresHiddenAncestorClear(t *testing.T) {
	for _, tc := range []struct {
		name, parentAcct string
		wantStranded     bool
	}{
		{"hidden ancestor clear ignored", wstAcctB, true},
		{"visible ancestor clear folded", wstAcctA, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchStatusFixture(t)
			p := seedRun(f.runs.fakeRepo, wstRepo, "feature_change", run.StateRunning, wsNow.Add(-2*time.Hour))
			p.AccountID = tc.parentAcct
			untilMergedWstSeed(f.aud, p.ID, CategoryRunDispatchHoldSet, 5,
				runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: wdrReasonMarker, Actor: wdrHolder})
			untilMergedWstSeed(f.aud, p.ID, CategoryRunDispatchHoldCleared, 6,
				runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: wdrReasonMarker, Actor: wdrHolder})
			c, impl := f.run(wstAcctA, true)
			f.runs.mu.Lock()
			c.DecomposedFrom = &p.ID
			f.runs.mu.Unlock()

			raw, m := f.body(wstIdentity(wstAcctA))
			if h := untilMergedWstRunHold(t, m, c.ID); h != nil {
				t.Fatalf("runs[C] dispatch_hold = %v; P's hold is cleared, so C holds nothing (fixture validity)", h)
			}
			since := wdrStrandedSince(t, m, c.ID)
			if !tc.wantStranded {
				if since != "" {
					t.Fatalf("C stranded since %s; P is visible, so its fresh clear moves since past the bound", since)
				}
				return
			}
			want := impl.UpdatedAt.UTC().Format(time.RFC3339)
			if since == "" {
				t.Fatalf("C not stranded; a hidden ancestor's clear must not move since:\n%s", raw)
			}
			if got, err := time.Parse(time.RFC3339Nano, since); err != nil || !got.Equal(impl.UpdatedAt) {
				t.Fatalf("C stranded since = %s; want the stage's own UpdatedAt %s", since, want)
			}
			if strings.Contains(raw, p.ID.String()) || strings.Contains(raw, wdrReasonMarker) {
				t.Fatalf("watch body names the hidden ancestor or its hold:\n%s", raw)
			}
		})
	}
}

// TestWatchStatusDispatchHoldRedaction_OwnHoldDelayKeyHiddenAncestor (#6201
// C1, the watch-status render): C (account A, live) carries its OWN
// watch-set hold whose setter.delay_key is "lineage:<P>" with P, C's
// decomposition parent, in account B. An own hold passes forViewer's
// visibility check intact; the composer's lineage admits (D108 R1, on
// runRowVisible) rejects P, so the setter projection renders P as the
// redacted token. Mechanism: mutating projectHoldSetter to return h unchanged puts
// "lineage:<P>" in runs[C].dispatch_hold (RED on the delay_key and the
// raw-body assertion).
func TestWatchStatusDispatchHoldRedaction_OwnHoldDelayKeyHiddenAncestor(t *testing.T) {
	f := newWatchStatusFixture(t)
	p := seedRun(f.runs.fakeRepo, wstRepo, "feature_change", run.StateRunning, wsNow.Add(-2*time.Hour))
	p.AccountID = wstAcctB
	c, _ := f.run(wstAcctA, true)
	f.runs.mu.Lock()
	c.DecomposedFrom = &p.ID
	f.runs.mu.Unlock()
	untilMergedWstSeed(f.aud, c.ID, CategoryRunDispatchHoldSet, 5, runDispatchHoldAuditPayload{
		Action: runDispatchHoldActionSet, Reason: "own watch hold", Actor: "watch:seat",
		dispatchHoldSetFields: dispatchHoldSetFields{Setter: &dispatchHoldSetter{
			Kind: dispatchHoldSetterWatch, SeatID: "seat-1", DelayKey: "lineage:" + p.ID.String(),
		}},
	})
	raw, m := f.body(wstIdentity(wstAcctA))
	h := untilMergedWstRunHold(t, m, c.ID)
	if h == nil || h["inherited"] != false || h["held_run_id"] != c.ID.String() {
		t.Fatalf("runs[C] dispatch_hold = %v; want C's OWN hold", h)
	}
	setter, _ := h["setter"].(map[string]any)
	if setter == nil || setter["delay_key"] != "lineage:"+redactedRunToken {
		t.Fatalf("runs[C] setter = %v; want delay_key %q", setter, "lineage:"+redactedRunToken)
	}
	if strings.Contains(strings.ToLower(raw), p.ID.String()) {
		t.Fatalf("watch body names the hidden ancestor %s:\n%s", p.ID, raw)
	}
}
