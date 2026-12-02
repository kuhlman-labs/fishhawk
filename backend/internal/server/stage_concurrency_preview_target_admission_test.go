package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// ADR-094 Amendment A8 and ADR-115 Amendment A3 (#4650), admission half: each
// test drives the REAL host-dispatch marker over the newSCPG pgtest harness
// (captured spec -> resolveStageConcurrency -> the Postgres concurrency store)
// and reads the 200/409 body, the slot rows and the stage_concurrency_* audit
// rows back. The no-DB resolver table is stage_concurrency_preview_target_test.go.

// remoteAcceptanceSpec renders a one-stage workflow-v2 document for workflow
// "wf" whose acceptance stage names the dev_preview provisioner and the one
// OFF-host egress target staging.example.com, so A8 classifies it off-host
// and adds no host:<host>:preview-target default. It declares
// concurrencyBlock ("" = none) and runs spec.ParseBytes AND spec.Validate, so
// the fixture never silently takes the unparseable-spec (local) fallback.
func remoteAcceptanceSpec(t *testing.T, concurrencyBlock string) string {
	t.Helper()
	doc := "version: \"2\"\nworkflows:\n  wf:\n    stages:\n" +
		"      - id: acceptance\n        type: acceptance\n        executor:\n          agent: claude-code\n" +
		"        target:\n          provisioner: dev_preview\n" +
		"        egress:\n          target_hosts: [\"staging.example.com\"]\n"
	if concurrencyBlock != "" {
		doc += "        concurrency:" + concurrencyBlock + "\n"
	}
	parsed, err := spec.ParseBytes([]byte(doc))
	if err != nil {
		t.Fatalf("remote acceptance fixture does not parse: %v\n%s", err, doc)
	}
	if err := spec.Validate(parsed); err != nil {
		t.Fatalf("remote acceptance fixture does not validate: %v\n%s", err, doc)
	}
	return doc
}

// slotKeysOf lists a stage's slot-row keys in key order.
func (f *scPG) slotKeysOf(id uuid.UUID) []string {
	f.t.Helper()
	var keys []string
	for _, r := range f.slotRows(id) {
		keys = append(keys, r.key)
	}
	return keys
}

// responseGroupKeys lists a 200 body's concurrency.groups[].group, sorted.
func responseGroupKeys(resp hostDispatchResponse) []string {
	if resp.Concurrency == nil {
		return nil
	}
	out := make([]string, 0, len(resp.Concurrency.Groups))
	for _, g := range resp.Concurrency.Groups {
		out = append(out, g.Group)
	}
	slices.Sort(out)
	return out
}

// TestHostDispatch_PreviewTargetDefaultSerializesPerHost (ADR-094 A8 item 1;
// C1 and C2 vehicle): with NO concurrency declaration, a host-local
// (localhost:8090) acceptance A in org/one on h1 is admitted holding
// host:h1:capacity AND host:h1:preview-target. B, an acceptance in ANOTHER
// repository (org/two) on the same host, queues on host:h1:preview-target
// behind A: the default is keyed by host, not repository. C in org/two on h2
// is admitted, holding h2's groups. At the default capacity of 3 the capacity
// group never binds here, so B's queue is the preview-target default alone.
func TestHostDispatch_PreviewTargetDefaultSerializesPerHost(t *testing.T) {
	f := newSCPG(t, pgStore)
	doc := stageEnvAdmissionSpec(t, false, "")
	a := f.specStageOf("org/one", run.StageTypeAcceptance, doc)
	b := f.specStageOf("org/two", run.StageTypeAcceptance, doc)
	c := f.specStageOf("org/two", run.StageTypeAcceptance, doc)

	wantA := []string{"host:h1:capacity", "host:h1:preview-target"}
	resp := f.admitted(a, hostBody("h1"))
	if got := responseGroupKeys(resp); !slices.Equal(got, wantA) {
		t.Errorf("A admission concurrency.groups = %v, want %v", got, wantA)
	}
	if got := f.slotKeysOf(a.ID); !slices.Equal(got, wantA) {
		t.Errorf("A slot row keys = %v, want %v", got, wantA)
	}
	for _, r := range f.slotRows(a.ID) {
		if r.state != "held" {
			t.Errorf("A slot row %s state = %s, want held", r.key, r.state)
		}
	}
	admittedRows := f.auditPayloads(CategoryStageConcurrencyAdmitted, a.ID)
	if len(admittedRows) != 1 || !slices.Equal(sortedCopy(auditGroupKeys(admittedRows[0])), wantA) {
		t.Errorf("A stage_concurrency_admitted rows = %+v, want one naming %v", admittedRows, wantA)
	}

	d, _, raw := f.queued(b, hostBody("h1"))
	g, ok := groupStateOf(queuedGroups(t, raw), "host:h1:preview-target")
	if d.Group != "host:h1:preview-target" || !ok || g.Limit != 1 || !sameStageIDs(holderIDs(g.Holders), a.ID) {
		t.Fatalf("B (org/two, h1) details = %s, want queued in host:h1:preview-target (limit 1) behind A", raw)
	}
	queuedRows := f.auditPayloads(CategoryStageConcurrencyQueued, b.ID)
	if len(queuedRows) != 1 || queuedRows[0]["group"] != "host:h1:preview-target" {
		t.Errorf("B stage_concurrency_queued rows = %+v, want one naming host:h1:preview-target", queuedRows)
	}
	if n := f.heldRows("host:h1:preview-target"); n != 1 {
		t.Errorf("held host:h1:preview-target rows = %d, want 1 (A only)", n)
	}

	wantC := []string{"host:h2:capacity", "host:h2:preview-target"}
	if got := responseGroupKeys(f.admitted(c, hostBody("h2"))); !slices.Equal(got, wantC) {
		t.Errorf("C (org/two, h2) admission concurrency.groups = %v, want %v", got, wantC)
	}
	if got := f.slotKeysOf(c.ID); !slices.Equal(got, wantC) {
		t.Errorf("C slot row keys = %v, want %v", got, wantC)
	}
	f.assertNoSpecAcceptanceGroup()
}

// assertNoRepositoryGroup fails when any slot row, the given admission body
// or any stage_concurrency_admitted audit payload of stageID names a
// spec:<repo>:* group (ADR-115 A3.1: no repository-exclusive default).
func (f *scPG) assertNoRepositoryGroup(who string, stageID uuid.UUID, resp hostDispatchResponse) {
	f.t.Helper()
	for _, k := range f.allSlotKeys() {
		if strings.HasPrefix(k, "spec:") {
			f.t.Errorf("%s: slot row key %q is a repository group; an undeclared off-host acceptance holds none", who, k)
		}
	}
	for _, k := range responseGroupKeys(resp) {
		if strings.HasPrefix(k, "spec:") {
			f.t.Errorf("%s: admission body names repository group %q", who, k)
		}
	}
	for _, p := range f.auditPayloads(CategoryStageConcurrencyAdmitted, stageID) {
		for _, k := range auditGroupKeys(p) {
			if strings.HasPrefix(k, "spec:") {
				f.t.Errorf("%s: stage_concurrency_admitted payload names repository group %q: %+v", who, k, p)
			}
		}
	}
}

// TestHostDispatch_OffHostAcceptanceHoldsNoRepositoryGroup (ADR-115 A3
// Validation V1; C13 vehicle): an undeclared acceptance stage whose only
// egress target is off-host is admitted with concurrency.groups ==
// [host:h1:capacity]; no slot row, admission body group or
// stage_concurrency_admitted payload names a spec:<repo>:* group, and a
// second stage of the SAME repository on the same host is admitted too (D2's
// repository-exclusive default is withdrawn, A3.1).
func TestHostDispatch_OffHostAcceptanceHoldsNoRepositoryGroup(t *testing.T) {
	f := newSCPG(t, pgStore)
	doc := remoteAcceptanceSpec(t, "")
	want := []string{"host:h1:capacity"}
	for _, name := range []string{"first", "second same-repo"} {
		st := f.specStageOf("org/one", run.StageTypeAcceptance, doc)
		resp := f.admitted(st, hostBody("h1"))
		if got := responseGroupKeys(resp); !slices.Equal(got, want) {
			t.Errorf("%s stage admission concurrency.groups = %v, want %v", name, got, want)
		}
		if got := f.slotKeysOf(st.ID); !slices.Equal(got, want) {
			t.Errorf("%s stage slot row keys = %v, want %v", name, got, want)
		}
		admittedRows := f.auditPayloads(CategoryStageConcurrencyAdmitted, st.ID)
		if len(admittedRows) != 1 || !slices.Equal(auditGroupKeys(admittedRows[0]), want) {
			t.Errorf("%s stage stage_concurrency_admitted rows = %+v, want one naming %v", name, admittedRows, want)
		}
		f.assertNoRepositoryGroup(name+" stage", st.ID, resp)
	}
	if n := f.heldRows("host:h1:preview-target"); n != 0 {
		t.Errorf("held host:h1:preview-target rows = %d, want 0 (off-host acceptance takes no preview-target default)", n)
	}
}

// TestHostDispatch_OffHostAcceptanceDeclaredGroupSpansHosts (ADR-115 A3
// Validation V2; C14 vehicle): the off-host stage declaring {group: staging,
// limit: 1} resolves to {host:h1:capacity, spec:org/one:staging}. A second
// org/one stage on ANOTHER host (h2) queues on spec:org/one:staging behind
// the first: the declared group is repository-scoped, so it spans hosts. An
// org/two stage on h1 is admitted (a different repository's group).
func TestHostDispatch_OffHostAcceptanceDeclaredGroupSpansHosts(t *testing.T) {
	f := newSCPG(t, pgStore)
	doc := remoteAcceptanceSpec(t, "\n          group: staging\n          limit: 1")
	a := f.specStageOf("org/one", run.StageTypeAcceptance, doc)
	b := f.specStageOf("org/one", run.StageTypeAcceptance, doc)
	c := f.specStageOf("org/two", run.StageTypeAcceptance, doc)

	wantA := []string{"host:h1:capacity", "spec:org/one:staging"}
	if got := responseGroupKeys(f.admitted(a, hostBody("h1"))); !slices.Equal(got, wantA) {
		t.Errorf("A admission concurrency.groups = %v, want %v", got, wantA)
	}
	if got := f.slotKeysOf(a.ID); !slices.Equal(got, wantA) {
		t.Errorf("A slot row keys = %v, want %v", got, wantA)
	}

	d, _, raw := f.queued(b, hostBody("h2"))
	g, ok := groupStateOf(queuedGroups(t, raw), "spec:org/one:staging")
	if d.Group != "spec:org/one:staging" || !ok || g.Limit != 1 || !sameStageIDs(holderIDs(g.Holders), a.ID) {
		t.Fatalf("B (org/one, h2) details = %s, want queued in spec:org/one:staging (limit 1) behind A on h1", raw)
	}

	wantC := []string{"host:h1:capacity", "spec:org/two:staging"}
	if got := responseGroupKeys(f.admitted(c, hostBody("h1"))); !slices.Equal(got, wantC) {
		t.Errorf("C (org/two, h1) admission concurrency.groups = %v, want %v", got, wantC)
	}
	if n := f.heldRows("host:h1:preview-target") + f.heldRows("host:h2:preview-target"); n != 0 {
		t.Errorf("held preview-target rows = %d, want 0", n)
	}
}

// TestHostDispatch_NonLocalAcceptanceTakesNoPreviewTarget (ADR-094 A8 scope;
// C15 vehicle): the default applies on the host-dispatch admission arm only.
// An acceptance stage of a run LOCKED to runner_kind github_actions, carrying
// a host-local spec, answers 409 dispatch_not_admissible (the runner-kind
// refusal, identified by its details.runner_kind) and writes zero slot rows:
// no capacity and no preview-target group is ever taken for it.
func TestHostDispatch_NonLocalAcceptanceTakesNoPreviewTarget(t *testing.T) {
	f := newSCPG(t, pgStore)
	st := f.specStageOf("org/one", run.StageTypeAcceptance, stageEnvAdmissionSpec(t, false, ""))
	f.exec(`UPDATE runs SET runner_kind = 'github_actions', runner_kind_resolved = true WHERE id = $1`, st.RunID)

	w := f.mark(st, hostBody("h1"))
	if w.Code != http.StatusConflict {
		t.Fatalf("marker on a github_actions-locked acceptance = %d, want 409:\n%s", w.Code, w.Body.String())
	}
	code, details := promoteErrorCode(t, w)
	if code != "dispatch_not_admissible" || details["runner_kind"] != run.RunnerKindGitHubActions {
		t.Errorf("409 = %s %+v, want dispatch_not_admissible naming runner_kind github_actions", code, details)
	}
	if keys := f.allSlotKeys(); len(keys) != 0 {
		t.Errorf("slot rows after a non-local acceptance marker = %v, want none", keys)
	}
	if got := f.state(st.ID); got != run.StageStateAwaitingHostDispatch {
		t.Errorf("stage reads %s, want awaiting_host_dispatch (untouched)", got)
	}
}

// waiterSnapshot is one queued stage's slot rows as the store holds them, in
// key order.
type waiterSnapshot struct {
	keys      []string
	states    []string
	enqueued  []time.Time
	orderKeys []*time.Time
}

// waiter reads a stage's slot rows in key order. Each row's enqueued_at is
// kept: a store that restarts only part of a set leaves them disagreeing,
// which assertRestarted reports per row.
func (f *scPG) waiter(id uuid.UUID) waiterSnapshot {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT group_key, state, enqueued_at, order_key FROM stage_concurrency_slots WHERE stage_id = $1 ORDER BY group_key`, id)
	if err != nil {
		f.t.Fatalf("read waiter rows: %v", err)
	}
	defer rows.Close()
	var s waiterSnapshot
	for rows.Next() {
		var key, state string
		var enq time.Time
		var ok *time.Time
		if err := rows.Scan(&key, &state, &enq, &ok); err != nil {
			f.t.Fatalf("scan waiter row: %v", err)
		}
		s.keys, s.states, s.enqueued, s.orderKeys = append(s.keys, key), append(s.states, state), append(s.enqueued, enq), append(s.orderKeys, ok)
	}
	if len(s.keys) == 0 {
		f.t.Fatalf("stage %s has no slot rows", id)
	}
	return s
}

// seedWaiter queues st through the concurrency store with exactly groups
// (the set a given server version resolved), failing unless it is queued.
func (f *scPG) seedWaiter(st *run.Stage, groups []concurrency.GroupRequest) {
	f.t.Helper()
	adm, err := f.srv.cfg.Concurrency.Admit(context.Background(), concurrency.Request{
		StageID: st.ID, RunID: st.RunID, From: run.StageStateAwaitingHostDispatch, Groups: groups, Host: "h1",
	})
	if err != nil {
		f.t.Fatalf("seed waiter %s: %v", st.ID, err)
	}
	if adm.Admitted {
		f.t.Fatalf("seed waiter %s was admitted, want queued behind the pinned capacity holder", st.ID)
	}
}

// promoteWaiter promotes st ahead of every waiter through the store, failing
// unless the promotion wrote an order_key.
func (f *scPG) promoteWaiter(st *run.Stage) {
	f.t.Helper()
	p, err := f.srv.cfg.Concurrency.Promote(context.Background(), concurrency.PromoteRequest{
		StageID: st.ID,
		Record:  func(context.Context, pgx.Tx, concurrency.Promotion) error { return nil },
	})
	if err != nil {
		f.t.Fatalf("promote %s: %v", st.ID, err)
	}
	if !p.Changed {
		f.t.Fatalf("promote %s was a no-op, want an order_key written", st.ID)
	}
	for i, k := range f.waiter(st.ID).orderKeys {
		if k == nil {
			f.t.Fatalf("promoted %s row %d has no order_key", st.ID, i)
		}
	}
}

// assertKept fails unless after holds before's rows with every enqueued_at
// and order_key kept (the episode, and its promotion, survived the re-poll).
func assertKept(t *testing.T, who string, before, after waiterSnapshot) {
	t.Helper()
	if !slices.Equal(after.keys, before.keys) {
		t.Errorf("%s rows %v -> %v, want the same set", who, before.keys, after.keys)
		return
	}
	for i := range after.keys {
		if !after.enqueued[i].Equal(before.enqueued[i]) {
			t.Errorf("%s row %s enqueued_at %v -> %v, want kept (same key set, fresh)", who, after.keys[i], before.enqueued[i], after.enqueued[i])
		}
		if after.orderKeys[i] == nil || before.orderKeys[i] == nil || !after.orderKeys[i].Equal(*before.orderKeys[i]) {
			t.Errorf("%s row %s order_key %v -> %v, want kept (promotion survives)", who, after.keys[i], before.orderKeys[i], after.orderKeys[i])
		}
	}
}

// assertRestarted fails unless after restarted at the tail: EVERY row's
// enqueued_at advanced past every row of before, and every order_key was
// cleared.
func assertRestarted(t *testing.T, who string, before, after waiterSnapshot) {
	t.Helper()
	latest := slices.MaxFunc(before.enqueued, func(a, b time.Time) int { return a.Compare(b) })
	for i, k := range after.orderKeys {
		if !after.enqueued[i].After(latest) {
			t.Errorf("%s row %s enqueued_at %v -> %v, want a tail restart (advanced)", who, after.keys[i], latest, after.enqueued[i])
		}
		if k != nil {
			t.Errorf("%s row %s order_key = %v after restart, want NULL (promotion lost)", who, after.keys[i], *k)
		}
	}
}

// TestHostDispatch_PreviewTargetDefaultUpgradeRollbackWaiters (ADR-094 A8
// Rollout/Rollback; C16 vehicle, and C1's upgrade arm): queued waiters across
// a server upgrade (main -> A8) and a rollback (A8 -> main) follow the
// store's episode rule. A plan holder pins host:h1:capacity at capacity 1, so
// every waiter stays queued throughout. Each arm seeds three promoted waiters
// with the OLD version's sets, then re-polls them with the NEW version's:
//   - changed: an undeclared host-local acceptance, whose set is {capacity}
//     on main and {capacity, preview-target} under A8. Its key set changes,
//     so it restarts at the tail: enqueued_at advances, order_key is cleared.
//   - same: a this-repository-shaped acceptance declaring {group:
//     preview-target, scope: host}, {capacity, preview-target} on both. It
//     keeps its enqueued_at and its promotion.
//   - stale: a second this-repository-shaped waiter aged past QueueTTL. Its
//     set is unchanged, but staleness restarts it.
//
// The upgrade arm re-polls through the REAL marker (the A8 resolver); the
// rollback arm re-polls through the store with the literal sets main
// resolves ([capacity] and [preview-target, capacity]).
func TestHostDispatch_PreviewTargetDefaultUpgradeRollbackWaiters(t *testing.T) {
	cap1 := concurrency.GroupRequest{Key: concurrency.CapacityGroupKey("h1"), Limit: 1}
	pt := concurrency.GroupRequest{Key: concurrency.PreviewTargetGroupKey("h1"), Limit: 1}
	mainUndeclared := []concurrency.GroupRequest{cap1}
	mainDeclared := []concurrency.GroupRequest{pt, cap1}
	a8Set := []concurrency.GroupRequest{pt, cap1}

	type arm struct {
		name                  string
		seedChanged, seedSame []concurrency.GroupRequest
		repoll                func(f *scPG, changed, same, stale *run.Stage)
		wantChangedKeys       []string
	}
	arms := []arm{
		{
			name:        "upgrade main->A8 (real marker)",
			seedChanged: mainUndeclared, seedSame: mainDeclared,
			repoll: func(f *scPG, changed, same, stale *run.Stage) {
				for _, st := range []*run.Stage{changed, same, stale} {
					d, _, raw := f.queued(st, hostBody("h1"))
					if d.Group == "" {
						t.Fatalf("re-poll of %s: no binding group in %s", st.ID, raw)
					}
				}
			},
			wantChangedKeys: []string{"host:h1:capacity", "host:h1:preview-target"},
		},
		{
			name:        "rollback A8->main (store, main's literal sets)",
			seedChanged: a8Set, seedSame: a8Set,
			repoll: func(f *scPG, changed, same, stale *run.Stage) {
				f.seedWaiter(changed, mainUndeclared)
				f.seedWaiter(same, mainDeclared)
				f.seedWaiter(stale, mainDeclared)
			},
			wantChangedKeys: []string{"host:h1:capacity"},
		},
	}
	for _, tc := range arms {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCPGWith(t, pgStore, withDefaultHostCapacity(1))
			holder := f.stage(fhRepo, run.StageTypePlan)
			f.admitted(holder, hostBody("h1"))

			undeclared := stageEnvAdmissionSpec(t, false, "")
			declared := stageEnvAdmissionSpec(t, false, groupsSpec(groupEntry("preview-target", "host", 0)))
			changed := f.specStageOf("org/one", run.StageTypeAcceptance, undeclared)
			same := f.specStageOf(fhRepo, run.StageTypeAcceptance, declared)
			stale := f.specStageOf(fhRepo, run.StageTypeAcceptance, declared)
			f.seedWaiter(changed, tc.seedChanged)
			f.seedWaiter(same, tc.seedSame)
			f.seedWaiter(stale, tc.seedSame)
			// Promote in reverse enqueue order, so each is behind another
			// waiter in host:h1:capacity and every promotion writes a key.
			for _, st := range []*run.Stage{stale, same, changed} {
				f.promoteWaiter(st)
			}
			f.exec(fmt.Sprintf(`UPDATE stage_concurrency_slots SET last_seen_at = clock_timestamp() - interval '%d seconds' WHERE stage_id = $1`,
				int(concurrency.QueueTTL/time.Second)+1), stale.ID)
			before := map[string]waiterSnapshot{"changed": f.waiter(changed.ID), "same": f.waiter(same.ID), "stale": f.waiter(stale.ID)}

			tc.repoll(f, changed, same, stale)

			after := map[string]waiterSnapshot{"changed": f.waiter(changed.ID), "same": f.waiter(same.ID), "stale": f.waiter(stale.ID)}
			for name, s := range after {
				for i, state := range s.states {
					if state != "queued" {
						t.Errorf("%s row %s state = %s, want queued (capacity pinned by the plan holder)", name, s.keys[i], state)
					}
				}
			}
			if got := after["changed"].keys; !slices.Equal(got, tc.wantChangedKeys) {
				t.Errorf("changed waiter keys after re-poll = %v, want %v", got, tc.wantChangedKeys)
			}
			assertRestarted(t, "changed waiter (key set changed)", before["changed"], after["changed"])
			assertKept(t, "same waiter (unchanged, fresh)", before["same"], after["same"])
			assertRestarted(t, "stale waiter (unchanged, past QueueTTL)", before["stale"], after["stale"])
			if f.state(holder.ID) != run.StageStateDispatched || f.heldRows("host:h1:capacity") != 1 {
				t.Errorf("plan holder no longer pins host:h1:capacity (state %s, held %d)", f.state(holder.ID), f.heldRows("host:h1:capacity"))
			}
		})
	}
}
