package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// ADR-154 D3 (#5745), the read side end to end: the REAL marker (POST
// .../host-dispatch) computes every group's limit source
// (stageGroupProvenance), stamps it on the group requests, the REAL Postgres
// slot store records it on each slot row (Admit), StatusForStages reads it
// back, and the three stage read handlers (GET /v0/runs/{id}/stages,
// GET /v0/stages/{id}, GET /v0/runs/{id}/stages/{id}) render it on the Stage
// block's concurrency.groups[] as source / ignored_declaration. The
// queued/admitted audit rows carry the same sources. Pgtest-backed: Docker or
// FISHHAWK_TEST_PG_URL.

// lsWant is one expected Stage block group entry: limit, source and the
// ignored declaration's reason ("" = absent) and limit.
type lsWant struct {
	limit     int
	source    string
	ignReason string
	ignLimit  int
}

// assertBlockGroup reads st's Stage block through all three read handlers and
// checks the group key's entry against w.
func (f *scPG) assertBlockGroup(who string, st *run.Stage, key string, w lsWant) {
	f.t.Helper()
	for handler, blk := range f.blocks(st) {
		if blk == nil {
			f.t.Errorf("%s (%s): no concurrency block", who, handler)
			continue
		}
		g, ok := groupStateOf(blk.Groups, key)
		if !ok {
			f.t.Errorf("%s (%s): groups = %+v, want an entry for %s", who, handler, blk.Groups, key)
			continue
		}
		var gotReason string
		var gotLimit int
		if g.IgnoredDeclaration != nil {
			gotReason, gotLimit = g.IgnoredDeclaration.Reason, g.IgnoredDeclaration.Limit
		}
		if g.Limit != w.limit || g.Source != w.source || gotReason != w.ignReason || gotLimit != w.ignLimit {
			f.t.Errorf("%s (%s): %s = {limit %d, source %q, ignored {%q, %d}}, want {limit %d, source %q, ignored {%q, %d}}",
				who, handler, key, g.Limit, g.Source, gotReason, gotLimit, w.limit, w.source, w.ignReason, w.ignLimit)
		}
	}
}

// assertAuditIgnored checks the ignored_declaration of payload p's entry for
// key: reason "" means the key is absent.
func assertAuditIgnored(t *testing.T, who string, p map[string]any, key, reason string, limit int) {
	t.Helper()
	e, ok := provEntry(p, key)
	if !ok {
		t.Errorf("%s: groups = %v, want an entry for %s", who, p["groups"], key)
		return
	}
	ign, present := e["ignored_declaration"].(map[string]any)
	if reason == "" {
		if _, has := e["ignored_declaration"]; has {
			t.Errorf("%s: %s ignored_declaration = %v, want the key absent", who, key, e["ignored_declaration"])
		}
		return
	}
	n, _ := ign["limit"].(float64)
	if !present || ign["reason"] != reason || int(n) != limit {
		t.Errorf("%s: %s ignored_declaration = %v, want {reason %s, limit %d}", who, key, e["ignored_declaration"], reason, limit)
	}
}

// lsNamedSpec is an implement spec declaring the named shorthand {group: x,
// limit: n}.
func lsNamedSpec(t *testing.T, n int) string {
	t.Helper()
	return mustParseSpec(t, typedSpec(run.StageTypeImplement, fmt.Sprintf("\n          group: x\n          limit: %d", n)))
}

// TestStageConcurrencyLimitSource_QueuedAndAdmittedCarryEveryGroup (AC1): run
// A's implement under the named shorthand {group: x, limit: 1} holds; run B's
// (same repository, same declaration) queues. Both Stage blocks list
// host:h1:capacity {3, default}, local-implement:h1 {1, default} (the
// stage-type default: the shorthand sizes only its repository group) and
// spec:<repo>:x {1, spec}; a third stage under bare {limit: 2} reads
// local-implement:h1 {2, spec}. A's admitted and B's queued audit rows carry
// the same sources on every group.
func TestStageConcurrencyLimitSource_QueuedAndAdmittedCarryEveryGroup(t *testing.T) {
	f := newSCPG(t, pgStore)
	named := lsNamedSpec(t, 1)
	a := f.specStageOf(fhRepo, run.StageTypeImplement, named)
	b := f.specStageOf(fhRepo, run.StageTypeImplement, named)
	c := f.specStageOf(fhRepo, run.StageTypeImplement, implementSpec(t, 2))
	f.admittedRaw(a, hostBody("h1"))
	f.queuedRaw(b, hostBody("h1"))
	repoKey := "spec:" + fhRepo + ":x"
	for who, st := range map[string]*run.Stage{"A (holding)": a, "B (queued)": b} {
		f.assertBlockGroup(who, st, "host:h1:capacity", lsWant{limit: concurrency.DefaultHostCapacity, source: concurrency.LimitSourceDefault})
		f.assertBlockGroup(who, st, "local-implement:h1", lsWant{limit: 1, source: concurrency.LimitSourceDefault})
		f.assertBlockGroup(who, st, repoKey, lsWant{limit: 1, source: concurrency.LimitSourceSpec})
	}
	for who, p := range map[string]map[string]any{
		"A admitted row": f.onlyPayload(CategoryStageConcurrencyAdmitted, a.ID),
		"B queued row":   f.onlyPayload(CategoryStageConcurrencyQueued, b.ID),
	} {
		assertProvEntry(t, who, p, "host:h1:capacity", concurrency.DefaultHostCapacity, concurrency.LimitSourceDefault, "")
		assertProvEntry(t, who, p, "local-implement:h1", 1, concurrency.LimitSourceDefault, "")
		assertProvEntry(t, who, p, repoKey, 1, concurrency.LimitSourceSpec, "")
	}
	f.queuedRaw(c, hostBody("h1"))
	f.assertBlockGroup("C (queued, bare limit 2)", c, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceSpec})
	assertProvEntry(t, "C queued row", f.onlyPayload(CategoryStageConcurrencyQueued, c.ID), "local-implement:h1", 2, concurrency.LimitSourceSpec, "")
}

// TestStageConcurrencyLimitSource_PreUpgradeHeldRowReadsUnavailable (AC2): an
// implement admitted under a FRESH declaration (host_capacity 4,
// host_implement_limit 2, spec 3) reads {4, declaration} and {2,
// declaration}. Its slot rows are then set to the pre-migration shape (NULL
// source, reason and limit): every group reads `unavailable`. Mechanism: the
// declaration is still fresh, so a read-time reconstruction would report
// declaration and a NULL->default mapping default; only the recorded
// NULL->unavailable arm yields unavailable.
func TestStageConcurrencyLimitSource_PreUpgradeHeldRowReadsUnavailable(t *testing.T) {
	f := newHCD(t, 0, nil)
	f.declare("h1", "", 4, 2)
	st := f.specStageOf(fhRepo, run.StageTypeImplement, implementSpec(t, 3))
	f.admittedRaw(st, hostBody("h1"))
	f.assertBlockGroup("admitted", st, "host:h1:capacity", lsWant{limit: 4, source: concurrency.LimitSourceDeclaration})
	f.assertBlockGroup("admitted", st, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceDeclaration})
	f.exec(`UPDATE stage_concurrency_slots SET limit_source = NULL, ignored_declaration = NULL, ignored_declaration_limit = NULL WHERE stage_id = $1`, st.ID)
	f.assertBlockGroup("pre-upgrade row", st, "host:h1:capacity", lsWant{limit: 4, source: concurrency.LimitSourceUnavailable})
	f.assertBlockGroup("pre-upgrade row", st, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceUnavailable})
}

// TestStageConcurrencyLimitSource_DeclarationChangeAcrossQueueAdmitRead (AC3,
// the issue's counterfactual): fishhawkd --default-host-implement-limit 1,
// spec {limit: 3}. H is admitted; W queues reading local-implement:h1 {1,
// fishhawkd_default}. A fresh heartbeat then declares host_implement_limit 2
// and W's re-POST admits it, reading {2, declaration}. The clock then passes
// the heartbeat's StaleAfter: a LATER read of the held W still reads {2,
// declaration} with no ignored_declaration (its admission pair), while N,
// queued now, reads {1, fishhawkd_default, ignored_declaration {stale, 2}}.
// Mechanism: the last read happens after the declaration went stale, so any
// read-time derivation from the current heartbeat reports {1,
// fishhawkd_default} for W's earlier admission.
func TestStageConcurrencyLimitSource_DeclarationChangeAcrossQueueAdmitRead(t *testing.T) {
	f := newHCDImplement(t, 0, 1, nil)
	doc := implementSpec(t, 3)
	h := f.specStageOf(fhRepo, run.StageTypeImplement, doc)
	w := f.specStageOf(fhRepo, run.StageTypeImplement, doc)
	f.admittedRaw(h, hostBody("h1"))
	f.queuedRaw(w, hostBody("h1"))
	f.assertBlockGroup("W queued", w, "local-implement:h1", lsWant{limit: 1, source: concurrency.LimitSourceFishhawkdDefault})
	assertProvEntry(t, "W queued row", f.onlyPayload(CategoryStageConcurrencyQueued, w.ID), "local-implement:h1", 1, concurrency.LimitSourceFishhawkdDefault, "")

	f.declare("h1", "", 0, 2)
	f.admittedRaw(w, hostBody("h1"))
	f.assertBlockGroup("W admitted", w, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceDeclaration})
	assertProvEntry(t, "W admitted row", f.onlyPayload(CategoryStageConcurrencyAdmitted, w.ID), "local-implement:h1", 2, concurrency.LimitSourceDeclaration, "tok-hd-h1")

	f.now = hcdT0.Add(2 * time.Minute) // past StaleAfter (90s at a 30s interval)
	f.assertBlockGroup("W held, read after the declaration went stale", w, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceDeclaration})
	n := f.specStageOf(fhRepo, run.StageTypeImplement, doc)
	f.queuedRaw(n, hostBody("h1"))
	f.assertBlockGroup("N queued under the stale declaration", n, "local-implement:h1",
		lsWant{limit: 1, source: concurrency.LimitSourceFishhawkdDefault, ignReason: concurrency.IgnoredDeclarationStale, ignLimit: 2})
	p := f.onlyPayload(CategoryStageConcurrencyQueued, n.ID)
	assertProvEntry(t, "N queued row", p, "local-implement:h1", 1, concurrency.LimitSourceFishhawkdDefault, "")
	assertAuditIgnored(t, "N queued row", p, "local-implement:h1", concurrency.IgnoredDeclarationStale, 2)
	assertAuditIgnored(t, "W admitted row", f.onlyPayload(CategoryStageConcurrencyAdmitted, w.ID), "local-implement:h1", "", 0)
}

// TestStageConcurrencyLimitSource_StaleDeclarationBesideFishhawkdDefault
// (AC4): a found-but-stale exact-account row declaring host_implement_limit
// 3, fishhawkd's default 2 and spec {limit: 4}: the Stage block and the
// admitted audit row read local-implement:h1 {2, fishhawkd_default,
// ignored_declaration {stale, 3}}; the capacity group, which the stale row
// did not declare, carries none.
func TestStageConcurrencyLimitSource_StaleDeclarationBesideFishhawkdDefault(t *testing.T) {
	f := newHCDImplement(t, 0, 2, nil)
	f.declare("h1", "", 0, 3)
	f.now = hcdT0.Add(2 * time.Minute)
	st := f.specStageOf(fhRepo, run.StageTypeImplement, implementSpec(t, 4))
	f.admittedRaw(st, hostBody("h1"))
	f.assertBlockGroup("admitted", st, "local-implement:h1",
		lsWant{limit: 2, source: concurrency.LimitSourceFishhawkdDefault, ignReason: concurrency.IgnoredDeclarationStale, ignLimit: 3})
	f.assertBlockGroup("admitted", st, "host:h1:capacity", lsWant{limit: concurrency.DefaultHostCapacity, source: concurrency.LimitSourceDefault})
	p := f.onlyPayload(CategoryStageConcurrencyAdmitted, st.ID)
	assertProvEntry(t, "admitted row", p, "local-implement:h1", 2, concurrency.LimitSourceFishhawkdDefault, "")
	assertAuditIgnored(t, "admitted row", p, "local-implement:h1", concurrency.IgnoredDeclarationStale, 3)
	assertAuditIgnored(t, "admitted row", p, "host:h1:capacity", "", 0)
}

// TestStageConcurrencyLimitSource_EqualSpecAndHostReportsHost (AC5): spec
// {limit: 2} under fishhawkd's default 2 reads {2, fishhawkd_default}; under
// a fresh declaration of 2 it reads {2, declaration}. Equal values report the
// host rung, never spec.
func TestStageConcurrencyLimitSource_EqualSpecAndHostReportsHost(t *testing.T) {
	t.Run("fishhawkd default", func(t *testing.T) {
		f := newHCDImplement(t, 0, 2, nil)
		st := f.specStageOf(fhRepo, run.StageTypeImplement, implementSpec(t, 2))
		f.admittedRaw(st, hostBody("h1"))
		f.assertBlockGroup("admitted", st, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceFishhawkdDefault})
	})
	t.Run("declaration", func(t *testing.T) {
		f := newHCD(t, 0, nil)
		f.declare("h1", "", 0, 2)
		st := f.specStageOf(fhRepo, run.StageTypeImplement, implementSpec(t, 2))
		f.admittedRaw(st, hostBody("h1"))
		f.assertBlockGroup("admitted", st, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceDeclaration})
	})
}

// TestStageConcurrencyLimitSource_MixedPinnedLimits (the 2026-11-30 reading):
// three runs whose pinned specs declare {limit: 3} hold local-implement:h1
// (host capacity 8, no host implement value); a run pinned at {limit: 2}
// queues behind them. The holders read {3, spec} and the waiter {2, spec}:
// each stage is evaluated against its own resolved limit, so the mismatch is
// visible by comparing entries.
func TestStageConcurrencyLimitSource_MixedPinnedLimits(t *testing.T) {
	f := newSCPGWith(t, pgStore, withDefaultHostCapacity(8))
	three, two := implementSpec(t, 3), implementSpec(t, 2)
	var holders []*run.Stage
	for range 3 {
		st := f.specStageOf(fhRepo, run.StageTypeImplement, three)
		f.admittedRaw(st, hostBody("h1"))
		holders = append(holders, st)
	}
	waiter := f.specStageOf(fhRepo, run.StageTypeImplement, two)
	f.queuedRaw(waiter, hostBody("h1"))
	for i, st := range holders {
		f.assertBlockGroup(fmt.Sprintf("holder %d", i+1), st, "local-implement:h1", lsWant{limit: 3, source: concurrency.LimitSourceSpec})
	}
	f.assertBlockGroup("spec-2 waiter", waiter, "local-implement:h1", lsWant{limit: 2, source: concurrency.LimitSourceSpec})
	f.assertBlockGroup("spec-2 waiter", waiter, "host:h1:capacity", lsWant{limit: 8, source: concurrency.LimitSourceFishhawkdDefault})
}

// lsSlotProvenance reads a slot row's recorded trio raw (NULL as "" / 0).
func (f *scPG) lsSlotProvenance(stageID uuid.UUID, key string) (string, string, int) {
	f.t.Helper()
	var src, ign *string
	var lim *int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT limit_source, ignored_declaration, ignored_declaration_limit FROM stage_concurrency_slots WHERE stage_id = $1 AND group_key = $2`,
		stageID, key).Scan(&src, &ign, &lim); err != nil {
		f.t.Fatalf("read slot row %s/%s: %v", stageID, key, err)
	}
	var s, i string
	var n int
	if src != nil {
		s = *src
	}
	if ign != nil {
		i = *ign
	}
	if lim != nil {
		n = *lim
	}
	return s, i, n
}

// TestStageConcurrencyLimitSource_SlotRowsCarryStamp: the marker's stamp
// reaches the slot row columns themselves (not only the read): a stale
// declaration's waiter row holds {fishhawkd_default, stale, 3} on
// local-implement:h1 and {default, NULL, NULL} on host:h1:capacity.
func TestStageConcurrencyLimitSource_SlotRowsCarryStamp(t *testing.T) {
	f := newHCDImplement(t, 0, 1, nil)
	f.declare("h1", "", 0, 3)
	f.now = hcdT0.Add(2 * time.Minute)
	doc := implementSpec(t, 4)
	h := f.specStageOf(fhRepo, run.StageTypeImplement, doc)
	w := f.specStageOf(fhRepo, run.StageTypeImplement, doc)
	f.admittedRaw(h, hostBody("h1"))
	f.queuedRaw(w, hostBody("h1"))
	if s, i, n := f.lsSlotProvenance(w.ID, "local-implement:h1"); s != concurrency.LimitSourceFishhawkdDefault || i != concurrency.IgnoredDeclarationStale || n != 3 {
		t.Errorf("W local-implement:h1 row = {%q, %q, %d}, want {fishhawkd_default, stale, 3}", s, i, n)
	}
	if s, i, n := f.lsSlotProvenance(w.ID, "host:h1:capacity"); s != concurrency.LimitSourceDefault || i != "" || n != 0 {
		t.Errorf("W host:h1:capacity row = {%q, %q, %d}, want {default, NULL, NULL}", s, i, n)
	}
}
