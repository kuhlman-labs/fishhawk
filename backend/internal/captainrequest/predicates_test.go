package captainrequest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedRunIn seeds a run in repo, then sets its state by SQL: the sources read
// the row, not the run package's transition table.
func seedRunIn(t *testing.T, pool *pgxpool.Pool, account *uuid.UUID, repo, state string) string {
	t.Helper()
	id := seedRun(t, pool, account, repo)
	if _, err := pool.Exec(context.Background(), `UPDATE runs SET state = $2 WHERE id = $1`, id, state); err != nil {
		t.Fatalf("set run %s: %v", state, err)
	}
	return id
}

func seedCampaignIn(t *testing.T, pool *pgxpool.Pool, account *uuid.UUID, repo, state string) string {
	t.Helper()
	id := seedCampaign(t, pool, account, repo)
	if _, err := pool.Exec(context.Background(), `UPDATE campaigns SET state = $2 WHERE id = $1`, id, state); err != nil {
		t.Fatalf("set campaign %s: %v", state, err)
	}
	return id
}

// assertObserved asserts observed-state evidence: the state and the injected
// clock, and no sequence.
func assertObserved(t *testing.T, ev Evidence, state string, at time.Time) {
	t.Helper()
	if ev.ObservedState != state || ev.ObservedAt == nil || !ev.ObservedAt.Equal(at) || ev.Sequence != 0 {
		t.Errorf("evidence = %+v, want observed_state %q at %s and no sequence", ev, state, at)
	}
}

// TestSource_RunTerminal (ADR-159 D4 run_terminal): over every run state, the
// source holds only for succeeded, failed and cancelled, with the observed
// state and the injected clock as evidence; pending and running do not hold
// and carry no evidence. The cancelled fixture's ref is upper-case, so the
// ref is compared after uuid.Parse, not as text.
// COUNTERFACTUAL: make sourceRunTerminal hold for every state -> the running
// fixture holds -> red.
func TestSource_RunTerminal(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	for _, tc := range []struct {
		state string
		holds bool
	}{{"pending", false}, {"running", false}, {"succeeded", true}, {"failed", true}, {"cancelled", true}} {
		ref := seedRunIn(t, f.pool, f.acct, "o/r", tc.state)
		if tc.state == "cancelled" {
			ref = strings.ToUpper(ref)
		}
		ev, holds, err := sourceRunTerminal(ctx, f.pool, f.acct, "o/r", ref, testBase)
		if err != nil {
			t.Fatalf("%s: %v", tc.state, err)
		}
		if holds != tc.holds {
			t.Errorf("%s: holds = %v, want %v", tc.state, holds, tc.holds)
		}
		if tc.holds {
			assertObserved(t, ev, tc.state, testBase)
		} else if !ev.Empty() {
			t.Errorf("%s: evidence %+v on a predicate that does not hold", tc.state, ev)
		}
	}
}

// TestSource_RunMerged (ADR-159 D4 run_merged): a SUCCEEDED run with no merge
// evidence (only run_completed on its chain, and a pr_merged on ANOTHER run)
// does NOT hold. A run carrying any one category of the shared set holds,
// with the evidence sequence of that entry; a run carrying two holds with the
// FIRST one's sequence.
// COUNTERFACTUAL: treat a succeeded run as merged -> the no-evidence fixture
// holds -> red; drop a category from audit.MergeEvidenceCategories -> its
// sub-test does not hold -> red.
func TestSource_RunMerged(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()

	bare := seedRunIn(t, f.pool, f.acct, "o/r", "succeeded")
	seedRunEntry(t, f.pool, bare, "run_completed", "system:run", testBase, `{}`)
	other := seedRunIn(t, f.pool, f.acct, "o/r", "succeeded")
	seedRunEntry(t, f.pool, other, "pr_merged", "system:webhook", testBase, `{"merged":true}`)
	ev, holds, err := sourceRunMerged(ctx, f.pool, f.acct, "o/r", bare)
	if err != nil {
		t.Fatal(err)
	}
	if holds || !ev.Empty() {
		t.Errorf("succeeded run with no merge evidence: holds = %v, evidence %+v; want no hold (D4)", holds, ev)
	}

	for _, category := range []string{"pr_merged", "post_merge_observed", "merge_observation_recorded"} {
		t.Run(category, func(t *testing.T) {
			ref := seedRunIn(t, f.pool, f.acct, "o/r", "succeeded")
			seedRunEntry(t, f.pool, ref, "run_completed", "system:run", testBase, `{}`)
			e := seedRunEntry(t, f.pool, ref, category, "system:webhook", testBase, `{"merged":true}`)
			ev, holds, err := sourceRunMerged(ctx, f.pool, f.acct, "o/r", ref)
			if err != nil {
				t.Fatal(err)
			}
			if !holds || ev.Sequence != e.Sequence || ev.ObservedState != "" {
				t.Errorf("holds = %v, evidence %+v; want holds with sequence %d", holds, ev, e.Sequence)
			}
		})
	}

	twice := seedRunIn(t, f.pool, f.acct, "o/r", "succeeded")
	first := seedRunEntry(t, f.pool, twice, "post_merge_observed", "system:observer", testBase, `{}`)
	seedRunEntry(t, f.pool, twice, "pr_merged", "system:webhook", testBase, `{}`)
	if ev, holds, err := sourceRunMerged(ctx, f.pool, f.acct, "o/r", twice); err != nil || !holds || ev.Sequence != first.Sequence {
		t.Errorf("two merge entries: holds = %v, evidence %+v, err %v; want the first sequence %d", holds, ev, err, first.Sequence)
	}
}

// TestSource_CampaignTerminal (ADR-159 D4 campaign_terminal): over every
// campaign state, the source holds only for succeeded, failed and cancelled,
// with the observed state and the injected clock as evidence.
// COUNTERFACTUAL: make sourceCampaignTerminal hold for every state -> the
// running, paused and awaiting_human fixtures hold -> red.
func TestSource_CampaignTerminal(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	for _, tc := range []struct {
		state string
		holds bool
	}{
		{"pending", false}, {"running", false}, {"paused", false}, {"awaiting_human", false},
		{"succeeded", true}, {"failed", true}, {"cancelled", true},
	} {
		ref := seedCampaignIn(t, f.pool, f.acct, "o/r", tc.state)
		ev, holds, err := sourceCampaignTerminal(ctx, f.pool, f.acct, "o/r", ref, testBase)
		if err != nil {
			t.Fatalf("%s: %v", tc.state, err)
		}
		if holds != tc.holds {
			t.Errorf("%s: holds = %v, want %v", tc.state, holds, tc.holds)
		}
		if tc.holds {
			assertObserved(t, ev, tc.state, testBase)
		} else if !ev.Empty() {
			t.Errorf("%s: evidence %+v on a predicate that does not hold", tc.state, ev)
		}
	}
}

// TestSource_RequestClosed (ADR-159 D4 request_closed): an open request does
// not hold; an answered one holds with the answered entry's sequence, read
// independently from the chain. The ref is lower-case, so it is compared
// after ParseID.
// COUNTERFACTUAL: hold when the other request is open -> the open fixture
// holds -> red.
func TestSource_RequestClosed(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	open := f.seed(t, decisionBody("o/r"))
	answered := f.seed(t, decisionBody("o/r"))
	if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: answered, Actor: captain, Input: AnswerInput{Choice: "A"}}); err != nil {
		t.Fatal(err)
	}
	var answeredSeq int64
	if err := f.pool.QueryRow(ctx, `SELECT sequence FROM audit_entries
		WHERE run_id IS NULL AND account_id = $1 AND category = 'captain_request_answered'`, f.acct).Scan(&answeredSeq); err != nil {
		t.Fatal(err)
	}

	ev, holds, err := sourceRequestClosed(ctx, f.pool, f.acct, "o/r", strings.ToLower(open.String()))
	if err != nil {
		t.Fatal(err)
	}
	if holds || !ev.Empty() {
		t.Errorf("open request: holds = %v, evidence %+v; want no hold", holds, ev)
	}
	ev, holds, err = sourceRequestClosed(ctx, f.pool, f.acct, "o/r", strings.ToLower(answered.String()))
	if err != nil {
		t.Fatal(err)
	}
	if !holds || ev.Sequence != answeredSeq {
		t.Errorf("answered request: holds = %v, evidence %+v; want holds with sequence %d", holds, ev, answeredSeq)
	}
}

// TestSource_ExpiresAt (ADR-159 D4 expires_at): one second before at does not
// hold; exactly at and one second after hold, with observed state "expired"
// and the clock reading as evidence.
// COUNTERFACTUAL: compare with now.After(at) -> the exact-boundary fixture
// does not hold -> red.
func TestSource_ExpiresAt(t *testing.T) {
	w := RetirePredicate{Predicate: PredicateExpiresAt, At: testBase.Format(time.RFC3339)}
	for _, tc := range []struct {
		name  string
		now   time.Time
		holds bool
	}{
		{"before", testBase.Add(-time.Second), false},
		{"at", testBase, true},
		{"after", testBase.Add(time.Second), true},
	} {
		ev, holds, err := sourceExpiresAt(w, tc.now)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if holds != tc.holds {
			t.Errorf("%s: holds = %v, want %v", tc.name, holds, tc.holds)
		}
		if tc.holds {
			assertObserved(t, ev, "expired", tc.now)
		} else if !ev.Empty() {
			t.Errorf("%s: evidence %+v before the expiry", tc.name, ev)
		}
	}
}

// TestSource_UnknownEvidenceErrors: every unreadable or unrecognized evidence
// returns an error of its own identity, holds = false and empty evidence, so
// it retires nothing. One sub-test per failure mode, each through the source
// dispatcher the evaluator and the raise call.
// COUNTERFACTUAL: make readState's missing-row branch return a state ->
// run_row_absent holds or errors with another identity -> red; classify an
// unknown state as terminal -> unknown_state red; drop the account or repo
// predicate from runStateSQL -> run_other_account / run_other_repository red.
func TestSource_UnknownEvidenceErrors(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	other := newAccounts(t, f.pool, 1)[0]

	deleted := seedRunIn(t, f.pool, f.acct, "o/r", "failed")
	if _, err := f.pool.Exec(ctx, `DELETE FROM runs WHERE id = $1`, deleted); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	// A failed run with merge evidence in another repository and in another
	// account: each would hold if it resolved.
	elsewhere := seedRunIn(t, f.pool, f.acct, "o/other", "failed")
	seedRunEntry(t, f.pool, elsewhere, "pr_merged", "system:webhook", testBase, `{}`)
	foreign := seedRunIn(t, f.pool, &other, "o/r", "failed")
	seedRunEntry(t, f.pool, foreign, "pr_merged", "system:webhook", testBase, `{}`)
	foreignCampaign := seedCampaignIn(t, f.pool, &other, "o/r", "cancelled")
	closedElsewhere := f.seed(t, decisionBody("o/other"))
	if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/other", ID: closedElsewhere, Actor: captain, Input: AnswerInput{Choice: "A"}}); err != nil {
		t.Fatal(err)
	}

	wp := func(p Predicate, ref string) RetirePredicate { return RetirePredicate{Predicate: p, Ref: ref} }
	for _, tc := range []struct {
		name string
		w    []RetirePredicate
		want error
	}{
		{"run_row_absent", []RetirePredicate{wp(PredicateRunTerminal, deleted), wp(PredicateRunMerged, deleted)}, ErrReferenceNotFound},
		{"run_other_repository", []RetirePredicate{wp(PredicateRunTerminal, elsewhere), wp(PredicateRunMerged, elsewhere)}, ErrReferenceNotFound},
		{"run_other_account", []RetirePredicate{wp(PredicateRunTerminal, foreign), wp(PredicateRunMerged, foreign)}, ErrReferenceNotFound},
		{"campaign_row_absent", []RetirePredicate{wp(PredicateCampaignTerminal, uuid.NewString())}, ErrReferenceNotFound},
		{"campaign_other_account", []RetirePredicate{wp(PredicateCampaignTerminal, foreignCampaign)}, ErrReferenceNotFound},
		{"unknown_request_id", []RetirePredicate{wp(PredicateRequestClosed, "D999")}, ErrReferenceNotFound},
		{"request_other_repository", []RetirePredicate{wp(PredicateRequestClosed, closedElsewhere.String())}, ErrReferenceNotFound},
		{"unparseable_ref", []RetirePredicate{
			wp(PredicateRunTerminal, "not-a-uuid"), wp(PredicateRunMerged, "not-a-uuid"),
			wp(PredicateCampaignTerminal, "not-a-uuid"), wp(PredicateRequestClosed, "X1"),
			{Predicate: PredicateExpiresAt, At: "yesterday"},
		}, ErrInvalid},
		{"no_source", []RetirePredicate{wp(PredicateSuperseded, "D1"), wp("run_vanished", deleted)}, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range tc.w {
				ev, holds, err := source(ctx, f.pool, f.acct, "o/r", w, testBase)
				if !errors.Is(err, tc.want) {
					t.Errorf("%s %q: err = %v, want %v", w.Predicate, w.Ref+w.At, err, tc.want)
				}
				if holds || !ev.Empty() {
					t.Errorf("%s %q: holds = %v, evidence %+v; unknown evidence must retire nothing", w.Predicate, w.Ref+w.At, holds, ev)
				}
			}
		})
	}

	// runs.state and campaigns.state carry CHECK constraints, so an
	// unrecognized state cannot be seeded: the pure classifiers the sources
	// call are the vehicle (approval condition C7b).
	t.Run("unknown_state", func(t *testing.T) {
		for _, s := range []string{"archived", "", "SUCCEEDED"} {
			if terminal, err := runStateTerminal(s); !errors.Is(err, errUnknownEvidence) || terminal {
				t.Errorf("runStateTerminal(%q) = %v, %v; want errUnknownEvidence and not terminal", s, terminal, err)
			}
			if terminal, err := campaignStateTerminal(s); !errors.Is(err, errUnknownEvidence) || terminal {
				t.Errorf("campaignStateTerminal(%q) = %v, %v; want errUnknownEvidence and not terminal", s, terminal, err)
			}
		}
		if terminal, err := runStateTerminal("running"); err != nil || terminal {
			t.Errorf("runStateTerminal(running) = %v, %v; want known non-terminal", terminal, err)
		}
		if terminal, err := campaignStateTerminal("awaiting_human"); err != nil || terminal {
			t.Errorf("campaignStateTerminal(awaiting_human) = %v, %v; want known non-terminal", terminal, err)
		}
	})
}

// TestRecheckFor_RetiresThroughDesk: the Recheck adapter runs the source in
// Desk.Retire's transaction. While the run is running Retire retires nothing;
// after the run is failed by SQL it appends one retired entry whose evidence is
// the observed state and the Desk's clock read under the lock.
// COUNTERFACTUAL: make recheckFor return holds=false -> the request stays
// open -> red.
func TestRecheckFor_RetiresThroughDesk(t *testing.T) {
	clock := testBase.Add(42 * time.Minute)
	f := newDeskFixture(t, Options{Now: func() time.Time { return clock }})
	ctx := context.Background()
	ref := seedRunIn(t, f.pool, f.acct, "o/r", "running")
	w := RetirePredicate{Predicate: PredicateRunTerminal, Ref: ref}
	in := decisionBody("o/r")
	in.RetireWhen = []RetirePredicate{w}
	id := f.seed(t, in)

	retire := func() bool {
		t.Helper()
		_, retired, err := f.desk.Retire(ctx, RetireParams{
			Account: f.acct, Repository: "o/r", ID: id, Predicate: PredicateRunTerminal,
			Recheck: recheckFor(f.acct, "o/r", w, f.desk.now),
		})
		if err != nil {
			t.Fatalf("retire: %v", err)
		}
		return retired
	}
	if retire() {
		t.Fatal("retired while the run is running")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE runs SET state = 'failed' WHERE id = $1`, ref); err != nil {
		t.Fatal(err)
	}
	if !retire() {
		t.Fatal("not retired after the run failed")
	}
	var payload []byte
	if err := f.pool.QueryRow(ctx, `SELECT payload FROM audit_entries
		WHERE run_id IS NULL AND account_id = $1 AND category = 'captain_request_retired'`, f.acct).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var got RetiredPayload
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.Predicate != PredicateRunTerminal {
		t.Errorf("predicate = %q, want run_terminal", got.Predicate)
	}
	assertObserved(t, got.Evidence, "failed", clock)
}
