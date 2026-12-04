package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
)

// merge_queue_read_external_e2e_test.go is the #5721 slice 2 cross-boundary
// pair for the queue read's occupancies[] and external_advances[]: the REAL
// store's claim and record paths into the HTTP read, and a signed push
// through the webhook handler into the same read (R5b).

// TestMergeQueueRead_OccupancyAndExternalAdvanceE2E is store -> HTTP: a run
// in account A claims an inline dispatch bound to release through the real
// ClaimMergeDispatchAt (which writes the occupancy), and an external advance
// is recorded on release through the real RecordExternalAdvance with the
// production in-transaction audit append. A's listing read shows release (an
// occupied base with no entry) with the occupancy's run, PR and age and the
// record; an untenanted caller sees neither.
func TestMergeQueueRead_OccupancyAndExternalAdvanceE2E(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	acct := f.mqrAccount()
	r := f.seed("claim", "c1", []byte(mcvUndelegatedSpecYAML))
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, r.id)
	if _, err := f.store.ClaimMergeDispatchAt(ctx, mergequeue.ClaimRequest{
		RunID: r.id, Path: mergequeue.DispatchPathInline, HeadSHA: "c1", BaseRef: "release"}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	base := mergequeue.Base{AccountID: acct.String(), Repo: "x/y", BaseRef: "release"}
	rec, recorded, err := f.store.RecordExternalAdvance(ctx, mergequeue.ExternalAdvanceRequest{
		Base: base, ObservedTipSHA: "t-1", PriorTipSHA: "t-0", PRNumber: 41, PRURL: "https://github.com/x/y/pull/41",
		Actor: "alice", Attribution: mergequeue.AttributionExternal, Basis: mergequeue.BasisMergedBy, DeliveryID: "g-41",
		Record: externalAdvanceAuditRecord,
	})
	if err != nil || !recorded {
		t.Fatalf("record = %v recorded=%v, want a fresh record", err, recorded)
	}
	if n := f.globalRows(CategoryMergeQueueExternalAdvance); n != 1 {
		t.Fatalf("global-chain rows = %d, want 1", n)
	}

	resp := decodeMergeQueue(t, getMergeQueue(t, f.srv, "", mqrOperator(acct.String())))
	rel := mqrBase(resp, "release")
	if rel == nil || len(rel.Entries) != 0 {
		t.Fatalf("listing read = %+v, want release listed with no entry", resp.Bases)
	}
	if len(rel.Occupancies) != 1 {
		t.Fatalf("release occupancies = %+v, want the claim's occupancy", rel.Occupancies)
	}
	o := rel.Occupancies[0]
	if o.Kind != mergeQueueOccupancyDispatch || o.RunID != r.id.String() || o.PRNumber != int64(r.pr) || o.PullRequestURL != r.prURL ||
		o.Path != mergequeue.DispatchPathInline || o.HeadSHA != "c1" || o.OccupiedSince.IsZero() || o.AgeSeconds < 0 || o.AgeSeconds > 60 {
		t.Fatalf("occupancy = %+v, want run %s, PR %d, inline at c1, freshly aged", o, r.id, r.pr)
	}
	if len(rel.ExternalAdvances) != 1 {
		t.Fatalf("release external_advances = %+v, want the record", rel.ExternalAdvances)
	}
	a := rel.ExternalAdvances[0]
	if a.ID != rec.ID.String() || a.ObservedTipSHA != "t-1" || a.PriorTipSHA != "t-0" || a.PRNumber != 41 ||
		a.PullRequestURL != "https://github.com/x/y/pull/41" || a.Actor != "alice" || a.Attribution != "external" ||
		a.AttributionBasis != "merged_by" || a.DeliveryID != "g-41" || a.AttributedRunID != "" || a.WindowID != "" {
		t.Fatalf("external advance = %+v, want record %s", a, rec.ID)
	}

	untenanted := decodeMergeQueue(t, getMergeQueue(t, f.srv, "base_ref=release", mqrOperator("")))
	if b := untenanted.Bases[0]; len(b.Occupancies) != 0 || len(b.ExternalAdvances) != 0 {
		t.Fatalf("untenanted read of release = %+v, want neither account A's occupancy nor its record", b)
	}
	if mqrBase(decodeMergeQueue(t, getMergeQueue(t, f.srv, "", mqrOperator(""))), "release") != nil {
		t.Fatal("untenanted listing shows account A's occupied base")
	}
}

// TestMergeQueueRead_ExternalAdvanceFromPushE2E is R5b: a signed push
// through s.Handler() advances main (owned by a live entry in account A) at
// a PR merged by alice; after the detached observer drains, GET merge-queue
// for A carries the record in main's external_advances[]; account B's read
// of the same base does not.
func TestMergeQueueRead_ExternalAdvanceFromPushE2E(t *testing.T) {
	f := newExtAdvE2E(t)
	s := f.server()
	acct, other := f.account(), f.account()
	f.own(acct, "main")
	f.merged("t-push", extAdvE2EPR{number: 7, head: "h7", merger: "alice"})
	if code := f.push(s, "g-read-1", "main", "t-push"); code != http.StatusAccepted {
		t.Fatalf("push status = %d, want 202", code)
	}

	resp := decodeMergeQueue(t, getMergeQueue(t, s, "", mqrOperator(acct.String())))
	mb := mqrBase(resp, "main")
	if mb == nil || len(mb.Entries) != 1 {
		t.Fatalf("listing read = %+v, want main with its live entry", resp.Bases)
	}
	if len(mb.ExternalAdvances) != 1 {
		t.Fatalf("main external_advances = %+v, want the pushed advance", mb.ExternalAdvances)
	}
	a := mb.ExternalAdvances[0]
	if a.ObservedTipSHA != "t-push" || a.PriorTipSHA != "b-t-push" || a.PRNumber != 7 ||
		a.PullRequestURL != "https://github.com/x/y/pull/7" || a.Actor != "alice" || a.Attribution != "external" ||
		a.AttributionBasis != "merged_by" || a.DeliveryID != "g-read-1" || a.PushedCommitSHA != "" || a.ObservedAt.IsZero() {
		t.Fatalf("external advance = %+v, want PR 7 merged by alice at t-push, external/merged_by", a)
	}

	b := decodeMergeQueue(t, getMergeQueue(t, s, "base_ref=main", mqrOperator(other.String())))
	if len(b.Bases[0].ExternalAdvances) != 0 {
		t.Fatalf("account B's read of main = %+v, want no record", b.Bases[0].ExternalAdvances)
	}
}
