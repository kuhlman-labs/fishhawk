package server

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

func TestWatchClearanceNotice(t *testing.T) {
	const (
		runID     = "238d09cc-2c66-410e-b787-d65691d32188"
		accountID = "6a288a81-fcd7-451d-b71b-570272dac218"
		attention = "Captain attention required."
		recommend = "hold_recommended " + attention
		unknown   = "unknown " + attention
		manual    = " To set a hold by hand, use fishhawk_hold_dispatch with action set, a reason and appropriate until_merged targets. A watch needs the hold_dispatch grant. Refusal rules still apply."
		missing   = " The answer could not be recorded, so there is no audit reference."
		marked    = " This notice went out without a check for a repeat."
	)
	seat := watchseat.Seat{AccountID: accountID, Repository: "acme/widgets", Generation: 17}
	peer := uuid.MustParse("94e12cf9-bae4-4a96-954b-507f90901289")
	for _, tc := range []struct {
		name, outcome, reason, summary, wantReason string
	}{
		{"clear", "clearance", "no_code_overlap", "clearance No action needed.", "no_code_overlap"},
		{"stale", "clearance_stale", "targets_stale", "clearance_stale The overlapping targets are stale.", "targets_stale"},
		{"timeout", "unknown", "check_timeout", unknown, "check_timeout"},
		{"hold_state", "unknown", "hold_state_unknown", unknown, "hold_state_unknown"},
		{"no_grant", "hold_recommended", "no_grant", recommend, "no_grant"},
		{"overflow", "hold_recommended", "target_overflow", recommend, "target_overflow"},
		{"reciprocal", "hold_recommended", "reciprocal_hold_present", recommend + " The other run already waits for this one. A hold here would make both wait.", "reciprocal_hold_present"},
		{"granted", "hold_recommended", "automatic_holds_unavailable", recommend, "automatic_holds_unavailable"},
		{"new_overlap", "hold_recommended", "satisfied_hold_new_overlap", recommend, "satisfied_hold_new_overlap"},
		{"already_held", "hold_withheld", "already_held", "hold_withheld An existing hold already covers this run.", "already_held"},
		{"untenanted_peer_only", "hold_withheld", "untenanted_peer_only", "hold_withheld Captain attention required. A real overlap exists with work that cannot be named here.", "untenanted_peer_only"},
		{"seat_unverifiable", "hold_withheld", "seat_unverifiable", "hold_withheld Captain attention required. The watch seat could not be verified. The captain can set the hold by hand.", "seat_unverifiable"},
		{"hotfix", "hold_withheld", "hotfix_lineage", "hold_withheld Captain attention required. Live work overlaps. A watch cannot hold a hotfix lineage. The captain can set the hold by hand.", "hotfix_lineage"},
		{"foreign_outcome", "secret/path.go", "no_code_overlap", unknown, "scope_unresolved"},
		{"act_outcome", "hold_set", "no_grant", unknown, "scope_unresolved"},
		{"clear_wrong_reason", "clearance", "no_grant", unknown, "scope_unresolved"},
		{"stale_wrong_reason", "clearance_stale", "no_code_overlap", unknown, "scope_unresolved"},
		{"withheld_wrong_reason", "hold_withheld", "operator prose", unknown, "scope_unresolved"},
		{"recommend_wrong_reason", "hold_recommended", "private error", unknown, "scope_unresolved"},
		{"unknown_wrong_reason", "unknown", "read failed at private/file.go", unknown, "scope_unresolved"},
		{"fact_not_failure", "unknown", "untenanted_peer_present", unknown, "scope_unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Seed fields that must never enter a repository notice. The
			// anonymous-only case has one count and no named peer or target.
			a := watchClearanceAnsweredPayload{
				RunID: uuid.MustParse(runID), SeatGeneration: 17, Outcome: tc.outcome, Reason: tc.reason,
				AmendmentID: "authored prose", OverlapKey: "private-digest",
				Evidence: []string{"private/source.go", "raw error"},
			}
			if tc.name == "untenanted_peer_only" {
				a.UntenantedPeers = 1
			} else {
				a.LiveTargets = []uuid.UUID{peer}
				a.CodeOverlaps = []watchClearanceOverlapCount{{RunID: peer, PathCount: 3}}
			}
			for _, variant := range []struct {
				name, trigger string
				sequence      int64
				unchecked     bool
				suffix        string
			}{
				{"ordinary", "plan_submitted", 9007199254740993, false, ""},
				{"marked", "plan_submitted", 9007199254740993, true, marked},
				{"run_only", "scope_amendment_pending", 0, false, marked},
			} {
				t.Run(variant.name, func(t *testing.T) {
					answer := a
					answer.Trigger = variant.trigger
					got, err := watchClearanceNotice(seat, answer, variant.sequence, variant.unchecked)
					if err != nil {
						t.Fatal(err)
					}
					if got.AccountID == nil || got.AccountID.String() != accountID || got.Actor.Kind != "agent" ||
						got.Actor.Subject != "watch/acme/widgets" || got.ThreadRootSequence != nil || got.StageID != nil {
						t.Fatalf("wrong notice partition, actor or thread: %+v", got)
					}
					detail := "Run " + runID + ". Trigger " + variant.trigger + ". Reason " + tc.wantReason + ". Watch seat generation 17. " +
						"This check set no hold. Fishhawk does not hold runs automatically yet. " +
						"ADR-151 D4’s automatic until_merged hold for confirmed overlap with the hold_dispatch grant follows in #6632."
					evidence := []any{map[string]any{"kind": "run", "ref": runID}}
					if variant.name == "run_only" {
						detail += missing
						if tc.summary == recommend || tc.name == "reciprocal" {
							detail += " Review the run and verify the overlap." + manual
						}
					} else {
						evidence = append(evidence, map[string]any{"kind": "audit_entry", "ref": "9007199254740993"})
						if tc.summary == recommend || tc.name == "reciprocal" {
							detail += " Review the run and the cited answer." + manual
						}
					}
					want := map[string]any{
						"schema_version": "crew-message-v1", "type": "notice", "sender_role": "watch", "recipient_role": "captain",
						"anchor": map[string]any{"repository": "acme/widgets"}, "response_required": false,
						"payload": map[string]any{"summary": tc.summary, "detail": detail + variant.suffix}, "evidence": evidence,
					}
					if _, err := crewmessage.Parse(got.RawMessage); err != nil {
						t.Fatalf("invalid crew notice: %v", err)
					}
					var doc map[string]any
					if err := json.Unmarshal(got.RawMessage, &doc); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(doc, want) {
						t.Errorf("wrong notice document\ngot  %s\nwant %v", got.RawMessage, want)
					}
				})
			}
		})
	}

	a := watchClearanceAnsweredPayload{RunID: uuid.MustParse(runID), SeatGeneration: 17, Trigger: "plan_submitted", Outcome: "clearance", Reason: "no_code_overlap"}
	t.Run("null_account", func(t *testing.T) {
		s := seat
		s.AccountID = ""
		got, err := watchClearanceNotice(s, a, 42, false)
		if err != nil || got.AccountID != nil || len(got.RawMessage) == 0 {
			t.Fatalf("expected accountless notice, got %+v, %v", got, err)
		}
	})
	for _, tc := range []struct{ name, account, trigger, wantErr string }{
		{"malformed_account", "bad account", "plan_submitted", "invalid clearance notice account"},
		{"bad_trigger", accountID, "untrusted/path.go", "invalid clearance notice trigger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, answer := seat, a
			s.AccountID, answer.Trigger = tc.account, tc.trigger
			got, err := watchClearanceNotice(s, answer, 42, false)
			if err == nil || err.Error() != tc.wantErr || len(got.RawMessage) != 0 {
				t.Fatalf("expected refusal without a document, got %+v, %v", got, err)
			}
		})
	}
}

func TestWatchClearanceEquality(t *testing.T) {
	runID, code, docs, live, stale, excluded, other := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	answer := func() watchClearanceAnsweredPayload {
		return watchClearanceAnsweredPayload{
			RunID: runID, Trigger: "scope_amendment_pending", AmendmentID: "first", SeatGeneration: 5,
			Outcome: "unknown", Reason: "check_timeout", Evidence: []string{"check_timeout", "scan_truncated"},
			CodeOverlaps:     []watchClearanceOverlapCount{{RunID: code, PathCount: 2}},
			DocsOnlyOverlaps: []watchClearanceOverlapCount{{RunID: docs, PathCount: 1}},
			LiveTargets:      []uuid.UUID{live}, StaleTargets: []uuid.UUID{stale}, ExcludedTargets: []uuid.UUID{excluded},
			UntenantedPeers: 1, Overflow: 3,
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*watchClearanceAnsweredPayload)
		equal  bool
	}{
		{"amendment", func(a *watchClearanceAnsweredPayload) { a.AmendmentID = "second" }, true},
		{"order", func(a *watchClearanceAnsweredPayload) { a.Evidence = []string{"scan_truncated", "check_timeout"} }, true},
		{"duplicate", func(a *watchClearanceAnsweredPayload) { a.Evidence = append(a.Evidence, "scan_truncated") }, true},
		{"run", func(a *watchClearanceAnsweredPayload) { a.RunID = other }, false},
		{"trigger", func(a *watchClearanceAnsweredPayload) { a.Trigger = "plan_submitted" }, false},
		{"generation", func(a *watchClearanceAnsweredPayload) { a.SeatGeneration++ }, false},
		{"outcome", func(a *watchClearanceAnsweredPayload) { a.Outcome = "clearance" }, false},
		{"reason", func(a *watchClearanceAnsweredPayload) { a.Reason = "scan_truncated" }, false},
		{"evidence", func(a *watchClearanceAnsweredPayload) { a.Evidence[1] = "scope_read_failed" }, false},
		{"code_peer", func(a *watchClearanceAnsweredPayload) { a.CodeOverlaps[0].RunID = other }, false},
		{"code_count", func(a *watchClearanceAnsweredPayload) { a.CodeOverlaps[0].PathCount++ }, false},
		{"docs_peer", func(a *watchClearanceAnsweredPayload) { a.DocsOnlyOverlaps[0].RunID = other }, false},
		{"docs_count", func(a *watchClearanceAnsweredPayload) { a.DocsOnlyOverlaps[0].PathCount++ }, false},
		{"live", func(a *watchClearanceAnsweredPayload) { a.LiveTargets[0] = other }, false},
		{"stale", func(a *watchClearanceAnsweredPayload) { a.StaleTargets[0] = other }, false},
		{"excluded", func(a *watchClearanceAnsweredPayload) { a.ExcludedTargets[0] = other }, false},
		{"anonymous", func(a *watchClearanceAnsweredPayload) { a.UntenantedPeers++ }, false},
		{"overflow", func(a *watchClearanceAnsweredPayload) { a.Overflow++ }, false},
		{"clearance_id", func(a *watchClearanceAnsweredPayload) { a.ClearanceID = "old" }, false},
		{"hold_sequence", func(a *watchClearanceAnsweredPayload) { a.HoldSequence = 2 }, false},
		{"overlap_key", func(a *watchClearanceAnsweredPayload) { a.OverlapKey = "old" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := answer(), answer()
			tc.change(&b)
			before := answer()
			tc.change(&before)
			if got := watchClearanceAnswersEqual(a, b); got != tc.equal {
				t.Errorf("answer equality = %t, want %t", got, tc.equal)
			}
			if !reflect.DeepEqual(b, before) {
				t.Error("comparison mutated the answer")
			}
		})
	}
	t.Run("stage", func(t *testing.T) {
		raw, err := json.Marshal(answer())
		if err != nil {
			t.Fatal(err)
		}
		first, second := uuid.New(), uuid.New()
		x := audit.Entry{StageID: &first, Payload: raw}
		y := x
		y.StageID = &second
		var a, b watchClearanceAnsweredPayload
		if err := json.Unmarshal(x.Payload, &a); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(y.Payload, &b); err != nil {
			t.Fatal(err)
		}
		if !watchClearanceAnswersEqual(a, b) {
			t.Error("same answer across stages must compare equal")
		}
	})
}
