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
