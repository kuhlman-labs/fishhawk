package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Build the chain directly. The locked reader can return a different row
// from preparation, and records every audit lookup past the membership check.
type watchClearanceFoldFixture struct {
	*watchClearanceFixture
	subject, parent, old, live *run.Run
	now                        time.Time
	decision                   watchClearanceDecision
	get                        watchClearanceGetRun
	spy                        *watchClearanceBoundaryAudit
}

func newWatchClearanceFoldFixture(t *testing.T) *watchClearanceFoldFixture {
	t.Helper()
	base := newWatchClearanceFixture(t)
	f := &watchClearanceFoldFixture{
		watchClearanceFixture: base,
		subject:               base.rr.seedRun(),
		parent:                base.rr.seedRun(),
		old:                   base.rr.seedRun(),
		live:                  base.rr.seedRun(),
		now:                   time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		decision:              watchClearanceDecision{Action: "none", Outcome: "clearance", Reason: "no_code_overlap"},
		get:                   base.rr.GetRun,
		spy:                   &watchClearanceBoundaryAudit{overlapClassAuditFake: base.oa},
	}
	f.subject.DecomposedFrom = &f.parent.ID
	return f
}

func (f *watchClearanceFoldFixture) recommend() {
	f.decision.Outcome, f.decision.Reason = "hold_recommended", "no_grant"
	f.decision.Targets = []uuid.UUID{f.live.ID}
}

func (f *watchClearanceFoldFixture) check(t *testing.T, l watchClearanceLineage, outcome, reason string) {
	t.Helper()
	d := watchClearanceHoldFold(t.Context(), l, f.get, watchClearanceTxReader{fallback: f.spy}, f.now, f.decision)
	wantDecision(t, d, "none", outcome, reason)
	if outcome == "unknown" && !slices.Contains(d.Evidence, reason) {
		t.Fatalf("missing evidence %q in %v", reason, d.Evidence)
	}
	if !slices.Equal(d.Targets, f.decision.Targets) || len(f.au.appended)+len(f.au.globalAppended) != 0 {
		t.Fatalf("targets %v became %v, run/global writes %d/%d", f.decision.Targets, d.Targets, len(f.au.appended), len(f.au.globalAppended))
	}
}

func (f *watchClearanceFoldFixture) fold(t *testing.T, outcome, reason string) {
	t.Helper()
	f.check(t, f.s.watchClearancePrepareLineage(t.Context(), f.subject), outcome, reason)
}

func TestWatchClearanceHoldFold(t *testing.T) {
	watchClearanceTestEpisodes(t)
	watchClearanceTestMergeProof(t)
	watchClearanceTestPreparation(t)
	watchClearanceTestLockedReads(t)
}

func watchClearanceTestEpisodes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear bool
	}{
		{"plain", false}, {"opaque active", false}, {"expired", true}, {"renewed", false},
		{"cleared", true}, {"legacy clear", true}, {"clear of older set", false},
		{"inherited", false}, {"stale overlap", false}, {"satisfied alone", false},
		{"watch hotfix", true}, {"inherited watch hotfix", true}, {"operator hotfix", false},
		{"superseding operator", false}, {"nearer ordinary campaign", false},
		{"watch ordinary", false}, {"watch above hotfix", true}, {"unknown expedite", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchClearanceFoldFixture(t)
			id := f.subject.ID
			set := map[string]any{"action": "set"}
			switch tc.name {
			case "opaque active":
				set["until_merged"] = "broken"
				set["setter"] = map[string]string{"kind": "watch"}
				f.link(id, uuid.New(), true)
			case "expired", "renewed":
				set["expires_at"] = f.now
				if tc.name == "renewed" {
					f.seedHoldRow(t, id, CategoryRunDispatchHoldRenewed, 4, map[string]any{"renews_set_sequence": 2, "expires_at": f.now.Add(time.Hour)})
				}
			case "cleared", "legacy clear", "clear of older set":
				seq := map[string]int{"cleared": 2, "legacy clear": 0, "clear of older set": 1}[tc.name]
				f.seedHoldRow(t, id, CategoryRunDispatchHoldCleared, 3, map[string]any{"clears_set_sequence": seq})
			case "inherited":
				root := f.rr.seedRun()
				f.parent.ParentRunID = &root.ID
				id = root.ID
			case "stale overlap":
				f.decision.Outcome, f.decision.Reason = "clearance_stale", "targets_stale"
			case "satisfied alone":
				set["until_merged"] = []untilMergedTarget{{RunID: f.old.ID.String()}}
				f.seedAuditRow(f.old.ID, CategoryPRMerged)
			case "watch above hotfix":
				f.link(id, uuid.New(), true)
				id = f.parent.ID
				set["setter"] = map[string]string{"kind": "watch"}
			case "unknown expedite":
				f.link(id, uuid.New(), true)
				f.cmp.byRun[id][0].Expedite.Kind = "other"
				set["setter"] = map[string]string{"kind": "watch"}
			case "operator hotfix":
				f.link(id, uuid.New(), true)
				set["setter"] = map[string]string{"kind": "operator"}
			case "watch hotfix", "inherited watch hotfix", "superseding operator", "nearer ordinary campaign", "watch ordinary":
				if tc.name != "watch ordinary" {
					f.link(f.parent.ID, uuid.New(), false)
					f.link(f.parent.ID, uuid.New(), true)
				}
				if tc.name == "nearer ordinary campaign" {
					f.link(id, uuid.New(), false)
				}
				if tc.name == "inherited watch hotfix" {
					id = f.parent.ID
				}
				set["setter"] = map[string]string{"kind": "watch"}
				if tc.name == "superseding operator" {
					f.seedHoldRow(t, id, CategoryRunDispatchHoldSet, 3, map[string]any{"supersedes_watch_set_sequence": 2, "setter": map[string]string{"kind": "operator"}})
					f.seedHoldRow(t, id, CategoryRunDispatchHoldCleared, 4, map[string]any{"clears_set_sequence": 2})
				}
			}
			f.seedHoldRow(t, id, CategoryRunDispatchHoldSet, 2, set)
			if tc.clear {
				f.fold(t, "clearance", "no_code_overlap")
			} else {
				f.fold(t, "hold_withheld", "already_held")
			}
		})
	}
}

func watchClearanceTestMergeProof(t *testing.T) {
	// A satisfied own episode is still open. Only a different live target
	// and no other binding episode can change the recommendation.
	for _, tc := range []struct {
		name, outcome, reason string
	}{
		{"new target", "hold_recommended", "satisfied_hold_new_overlap"},
		{"reciprocal", "hold_recommended", "reciprocal_hold_present"},
		{"old and new", "hold_recommended", "satisfied_hold_new_overlap"},
		{"both merged", "hold_recommended", "satisfied_hold_new_overlap"},
		{"cancelled with merge", "hold_recommended", "satisfied_hold_new_overlap"},
		{"same target", "hold_withheld", "already_held"},
		{"one pending", "hold_withheld", "already_held"},
		{"pending", "hold_withheld", "already_held"},
		{"failed", "hold_withheld", "already_held"},
		{"cancelled", "hold_withheld", "already_held"},
		{"succeeded", "hold_withheld", "already_held"},
		{"closed", "hold_withheld", "already_held"},
		{"empty list", "hold_withheld", "already_held"},
		{"oversized list", "hold_withheld", "already_held"},
		{"zero sequence", "hold_withheld", "already_held"},
		{"replacement", "hold_withheld", "already_held"},
		{"binding ancestor", "hold_withheld", "already_held"},
		{"inherited satisfied", "hold_withheld", "already_held"},
		{"withheld", "hold_withheld", "seat_unverifiable"},
		{"unknown", "unknown", "scope_unresolved"},
		{"timeout", "unknown", "check_timeout"},
		{"missing target", "unknown", "hold_state_unknown"},
		{"malformed target", "unknown", "hold_state_unknown"},
		{"zero target", "unknown", "hold_state_unknown"},
		{"target read failure", "unknown", "hold_state_unknown"},
		{"merge read failure", "unknown", "hold_state_unknown"},
		{"full merge page", "unknown", "hold_state_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchClearanceFoldFixture(t)
			f.recommend()
			id, seq := f.subject.ID, int64(7)
			targets := []untilMergedTarget{{RunID: f.old.ID.String()}}
			switch tc.name {
			case "pending":
			case "failed":
				f.old.State = run.StateFailed
			case "cancelled":
				f.old.State = run.StateCancelled
			case "succeeded":
				f.old.State = run.StateSucceeded
			case "closed":
				f.seedAuditRow(f.old.ID, CategoryPRClosedWithoutMerge)
			case "reciprocal":
				f.decision.Reason = "reciprocal_hold_present"
				f.seedAuditRow(f.old.ID, CategoryPRMerged)
			case "old and new":
				f.decision.Targets = []uuid.UUID{f.old.ID, f.live.ID}
				f.seedAuditRow(f.old.ID, CategoryPostMergeObserved)
			case "cancelled with merge":
				f.old.State = run.StateCancelled
				f.seedAuditRow(f.old.ID, CategoryMergeObservationRecorded)
			case "both merged", "one pending":
				second := f.rr.seedRun()
				targets = append(targets, untilMergedTarget{RunID: second.ID.String()})
				f.seedAuditRow(f.old.ID, CategoryPRMerged)
				if tc.name == "both merged" {
					f.seedAuditRow(second.ID, CategoryPostMergeObserved)
				}
			case "missing target":
				targets[0].RunID = uuid.NewString()
			case "malformed target":
				// A failed UUID parse can return a nonzero prefix. Give that
				// prefix a real merged run so accepting it would recommend.
				partial := uuid.MustParse("11000000-0000-0000-0000-000000000000")
				f.rr.runs[partial] = &run.Run{ID: partial, Repo: f.subject.Repo}
				targets[0].RunID = "11zz0000-0000-0000-0000-000000000000"
				f.seedAuditRow(partial, CategoryPRMerged)
			case "zero target":
				targets[0].RunID = uuid.Nil.String()
				f.get = func(ctx context.Context, id uuid.UUID) (*run.Run, error) {
					if id == uuid.Nil {
						return &run.Run{Repo: f.subject.Repo}, nil
					}
					return f.rr.GetRun(ctx, id)
				}
				f.seedAuditRow(uuid.Nil, CategoryPRMerged)
			case "target read failure":
				f.rr.failGetRun = f.old.ID
			case "merge read failure":
				f.overlapClassFailCategory(f.old.ID, CategoryPostMergeObserved)
				f.seedAuditRow(f.old.ID, CategoryMergeObservationRecorded)
			case "full merge page":
				for range watchClearanceTxReadLimit {
					f.seedAuditRow(f.old.ID, CategoryPRMerged)
				}
			default:
				f.seedAuditRow(f.old.ID, CategoryPRMerged)
			}
			switch tc.name {
			case "same target":
				f.decision.Targets = []uuid.UUID{f.old.ID}
			case "empty list":
				targets = []untilMergedTarget{}
			case "oversized list":
				targets = slices.Repeat(targets, untilMergedMaxTargets+1)
			case "zero sequence":
				seq = 0
			case "binding ancestor":
				f.seedHoldRow(t, f.parent.ID, CategoryRunDispatchHoldSet, 6, map[string]any{"action": "set"})
			case "inherited satisfied":
				id = f.parent.ID
			case "withheld", "unknown", "timeout":
				f.decision.Outcome, f.decision.Reason = tc.outcome, tc.reason
				f.decision.Evidence = []string{tc.reason}
			}
			f.seedHoldRow(t, id, CategoryRunDispatchHoldSet, seq, map[string]any{"until_merged": targets})
			l := f.s.watchClearancePrepareLineage(t.Context(), f.subject)
			if tc.name == "replacement" {
				f.seedUntilMergedHold(t, id, seq+1, f.live.ID)
			}
			f.check(t, l, tc.outcome, tc.reason)
		})
	}
}

type watchClearanceLateCampaign struct {
	*watchHoldPolicyCampaignRepo
	cancel context.CancelFunc
	calls  int
}

func (r *watchClearanceLateCampaign) ListCampaignItemsForRun(context.Context, uuid.UUID) ([]*campaign.Item, error) {
	r.calls++
	r.cancel()
	return nil, nil
}

func watchClearanceTestPreparation(t *testing.T) {
	for _, name := range []string{
		"nil subject", "zero subject", "missing run store", "missing campaign store",
		"campaign read failure", "ancestor read failure", "missing parent", "zero parent",
		"preparation UUID", "preparation account", "preparation repository",
		"cycle", "depth", "last allowed hop", "cancelled preparation", "late campaign success",
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFoldFixture(t)
			r := &watchClearanceMappingRepo{overlapRunRepo: f.rr}
			f.s.cfg.RunRepo = r
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			late := &watchClearanceLateCampaign{watchHoldPolicyCampaignRepo: f.cmp, cancel: cancel}
			switch name {
			case "nil subject":
				f.subject = nil
			case "zero subject":
				f.subject.ID = uuid.Nil
			case "missing run store":
				f.s.cfg.RunRepo = nil
			case "missing campaign store":
				f.s.cfg.CampaignRepo = nil
			case "campaign read failure":
				f.cmp.err = errors.New("campaign read")
			case "ancestor read failure":
				f.rr.failGetRun = f.parent.ID
			case "missing parent":
				f.subject.DecomposedFrom = new(uuid.New())
			case "zero parent":
				f.subject.DecomposedFrom = new(uuid.UUID)
			case "preparation UUID":
				r.id, r.on, r.replacement = f.parent.ID, 1, f.old
			case "preparation account":
				f.parent.AccountID = uuid.NewString()
			case "preparation repository":
				f.parent.Repo = "foreign/repo"
			case "cycle":
				f.parent.ParentRunID = &f.subject.ID
			case "depth", "last allowed hop":
				cur := f.parent
				for i := 1; i < maxCampaignAncestorDepth; i++ {
					next := f.rr.seedRun()
					cur.ParentRunID, cur = &next.ID, next
				}
				if name == "depth" {
					cur.ParentRunID = &f.old.ID
				} else {
					f.seedHoldRow(t, cur.ID, CategoryRunDispatchHoldSet, 1, nil)
				}
			case "cancelled preparation":
				f.s.cfg.CampaignRepo = late
				cancel()
			case "late campaign success":
				f.subject.DecomposedFrom = nil
				f.s.cfg.CampaignRepo = late
			}
			l := f.s.watchClearancePrepareLineage(ctx, f.subject)
			switch name {
			case "cancelled preparation":
				if late.calls != 0 {
					t.Fatalf("campaign reads after cancellation = %d", late.calls)
				}
			case "cycle":
				if !slices.Equal(r.lookups, []uuid.UUID{f.parent.ID}) {
					t.Fatalf("cycle followed after parent, %d lookups", len(r.lookups))
				}
			case "depth", "last allowed hop":
				if len(r.lookups) != maxCampaignAncestorDepth {
					t.Fatalf("ancestor reads = %d, want %d", len(r.lookups), maxCampaignAncestorDepth)
				}
			}
			if name == "last allowed hop" {
				f.check(t, l, "hold_withheld", "already_held")
				return
			}
			if len(l.ids) != 0 {
				t.Fatalf("incomplete lineage admitted %v", l.ids)
			}
			f.check(t, l, "unknown", "hold_state_unknown")
		})
	}
}

func watchClearanceTestLockedReads(t *testing.T) {
	for _, where := range []string{"subject", "parent", "target"} {
		for _, change := range []string{"wrong ID", "foreign repository", "foreign account", "null account", "nil row", "read error"} {
			t.Run(where+" "+change, func(t *testing.T) {
				f := newWatchClearanceFoldFixture(t)
				f.recommend()
				f.seedUntilMergedHold(t, f.subject.ID, 2, f.old.ID)
				f.seedAuditRow(f.old.ID, CategoryPRMerged)
				if change == "null account" {
					account := uuid.NewString()
					f.subject.AccountID, f.parent.AccountID, f.old.AccountID = account, account, account
				}
				l := f.s.watchClearancePrepareLineage(t.Context(), f.subject)
				bad := map[string]uuid.UUID{"subject": f.subject.ID, "parent": f.parent.ID, "target": f.old.ID}[where]
				f.get = func(ctx context.Context, id uuid.UUID) (*run.Run, error) {
					row, err := f.rr.GetRun(ctx, id)
					if id != bad {
						return row, err
					}
					switch change {
					case "wrong ID":
						row.ID = f.live.ID
					case "foreign repository":
						row.Repo = "another/repo"
					case "foreign account":
						row.AccountID = uuid.NewString()
					case "null account":
						row.AccountID = ""
					case "nil row":
						return nil, nil
					case "read error":
						return row, errors.New("unusable row")
					}
					return row, err
				}
				f.check(t, l, "unknown", "hold_state_unknown")
				if slices.Contains(f.spy.reads, bad) || slices.Contains(f.spy.reads, f.live.ID) {
					t.Fatalf("audit read for rejected %s: %v", where, f.spy.reads)
				}
			})
		}
	}

	for _, name := range []string{
		"missing reader", "changed link", "removed link", "extended root", "missing locked parent",
		"full hold page", "set read failure", "clear read failure", "renewal read failure", "ancestor after own hold",
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFoldFixture(t)
			l := f.s.watchClearancePrepareLineage(t.Context(), f.subject)
			switch name {
			case "missing reader":
				f.subject.DecomposedFrom = nil
				l = f.s.watchClearancePrepareLineage(t.Context(), f.subject)
				f.get = nil
			case "changed link":
				f.subject.DecomposedFrom = &f.live.ID
			case "removed link":
				f.subject.DecomposedFrom = nil
			case "extended root":
				f.parent.ParentRunID = &f.live.ID
			case "missing locked parent":
				delete(f.rr.runs, f.parent.ID)
			case "full hold page":
				for range watchClearanceTxReadLimit {
					f.seedAuditRow(f.parent.ID, CategoryRunDispatchHoldSet)
				}
			case "set read failure":
				f.overlapClassFailCategory(f.subject.ID, CategoryRunDispatchHoldSet)
			case "clear read failure":
				f.overlapClassFailCategory(f.subject.ID, CategoryRunDispatchHoldCleared)
			case "renewal read failure":
				f.overlapClassFailCategory(f.subject.ID, CategoryRunDispatchHoldRenewed)
			case "ancestor after own hold":
				f.seedHoldRow(t, f.subject.ID, CategoryRunDispatchHoldSet, 1, nil)
				f.overlapClassFailCategory(f.parent.ID, CategoryRunDispatchHoldSet)
			}
			f.check(t, l, "unknown", "hold_state_unknown")
		})
	}

	// The getter changes identity on a second lookup. The admitted UUID
	// must be the one used for proof even if a subsequent lookup differs.
	t.Run("pin target", func(t *testing.T) {
		f := newWatchClearanceFoldFixture(t)
		f.recommend()
		account := uuid.NewString()
		f.subject.AccountID, f.parent.AccountID, f.old.AccountID, f.live.AccountID = account, account, account, account
		f.seedUntilMergedHold(t, f.subject.ID, 2, f.old.ID)
		f.seedAuditRow(f.old.ID, CategoryPRMerged)
		r := &watchClearanceMappingRepo{overlapRunRepo: f.rr, id: f.old.ID, on: 2, replacement: f.live}
		f.get = r.GetRun
		f.fold(t, "hold_recommended", "satisfied_hold_new_overlap")
		if r.calls != 1 || slices.Contains(f.spy.reads, f.live.ID) {
			t.Fatalf("target resolved %d times, audit reads %v", r.calls, f.spy.reads)
		}
	})

	t.Run("locked timeout", func(t *testing.T) {
		f := newWatchClearanceFoldFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := f.s.watchClearancePrepareLineage(ctx, f.subject)
		cancel()
		d := watchClearanceHoldFold(ctx, l, f.get, watchClearanceTxReader{fallback: f.spy}, f.now, f.decision)
		wantDecision(t, d, "none", "unknown", "check_timeout", "check_timeout")
		if len(f.spy.reads) != 0 {
			t.Fatalf("expired read continued: %v", f.spy.reads)
		}
	})

	t.Run("expired before merge read", func(t *testing.T) {
		f := newWatchClearanceFoldFixture(t)
		f.recommend()
		f.seedUntilMergedHold(t, f.subject.ID, 1, f.old.ID)
		f.seedAuditRow(f.old.ID, CategoryPRMerged)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := f.s.watchClearancePrepareLineage(ctx, f.subject)
		get := func(ctx context.Context, id uuid.UUID) (*run.Run, error) {
			row, err := f.get(ctx, id)
			if id == f.old.ID {
				cancel()
			}
			return row, err
		}
		d := watchClearanceHoldFold(ctx, l, get, watchClearanceTxReader{fallback: f.spy}, f.now, f.decision)
		wantDecision(t, d, "none", "unknown", "check_timeout", "check_timeout")
		if slices.Contains(f.spy.reads, f.old.ID) {
			t.Fatal("read merge evidence after expiry")
		}
	})

	t.Run("late read success", func(t *testing.T) {
		f := newWatchClearanceFoldFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := f.s.watchClearancePrepareLineage(ctx, f.subject)
		read := &watchClearanceLateAudit{ChainReader: f.oa, last: f.parent.ID, cancel: cancel}
		d := watchClearanceHoldFold(ctx, l, f.get, watchClearanceTxReader{fallback: read}, f.now, f.decision)
		wantDecision(t, d, "none", "unknown", "check_timeout", "check_timeout")
	})
}

type watchClearanceLateAudit struct {
	audit.ChainReader
	last   uuid.UUID
	cancel context.CancelFunc
}

func (r *watchClearanceLateAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	rows, err := r.ChainReader.ListForRunByCategory(ctx, id, category)
	if id == r.last && category == CategoryRunDispatchHoldRenewed {
		r.cancel()
	}
	return rows, err
}
