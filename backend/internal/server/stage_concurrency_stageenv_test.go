package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// ADR-115 per-stage environment (#4019) admission pins under ADR-094
// Amendment A8 and ADR-115 Amendment A3 (#4650). An undeclared acceptance
// stage whose served target is host-local holds host:<host>:preview-target by
// default, but an opted-in stage is EXEMPT (A8 item 2): it cannot declare the
// group either (the validators' R3 refusal), so it holds only its host
// capacity slot and admits on capacity alone.
// TestHostDispatch_StageEnvironmentAcceptancesAdmitConcurrently is therefore
// the admission-level RED vehicle for the opt-in exemption: its fixture
// targets localhost:8090, so without the exemption the second opted-in stage
// queues on host:h1:preview-target. A fixed-target stage that declares
// preview-target still serializes on it, the declaration deduplicating
// against the default. No spec:<repo>:acceptance default group exists on
// either path (A3.1).

// stageEnvAdmissionSpec renders a one-stage workflow-v2 document for workflow
// "wf" whose acceptance stage names the dev_preview provisioner and the one
// egress target host localhost:8090, opts into the per-stage environment when
// optedIn, and declares concurrencyBlock ("" = none). It runs spec.ParseBytes
// AND spec.Validate and fails the test on any error, so every admission
// fixture is a spec the validators admit.
func stageEnvAdmissionSpec(t *testing.T, optedIn bool, concurrencyBlock string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("version: \"2\"\nworkflows:\n  wf:\n    stages:\n")
	b.WriteString("      - id: acceptance\n        type: acceptance\n        executor:\n          agent: claude-code\n")
	b.WriteString("        target:\n          provisioner: dev_preview\n")
	if optedIn {
		b.WriteString("          stage_environment: true\n")
	}
	b.WriteString("        egress:\n          target_hosts: [\"localhost:8090\"]\n")
	if concurrencyBlock != "" {
		b.WriteString("        concurrency:" + concurrencyBlock + "\n")
	}
	doc := b.String()
	parsed, err := spec.ParseBytes([]byte(doc))
	if err != nil {
		t.Fatalf("admission fixture does not parse: %v\n%s", err, doc)
	}
	if err := spec.Validate(parsed); err != nil {
		t.Fatalf("admission fixture does not validate: %v\n%s", err, doc)
	}
	return doc
}

// allSlotKeys lists every slot row's group key in the store, so a test can
// assert a group never appears anywhere.
func (f *scPG) allSlotKeys() []string {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT group_key FROM stage_concurrency_slots ORDER BY group_key`)
	if err != nil {
		f.t.Fatalf("read slot keys: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			f.t.Fatalf("scan slot key: %v", err)
		}
		out = append(out, k)
	}
	return out
}

// assertNoSpecAcceptanceGroup fails when any slot row names a
// spec:<repo>:acceptance group: constraint #2 item A withdrew that default.
func (f *scPG) assertNoSpecAcceptanceGroup() {
	f.t.Helper()
	for _, k := range f.allSlotKeys() {
		if strings.HasPrefix(k, "spec:") && strings.HasSuffix(k, ":acceptance") {
			f.t.Errorf("slot row key %q is a spec:<repo>:acceptance group; no such default exists", k)
		}
	}
}

// TestHostDispatch_StageEnvironmentAcceptancesAdmitConcurrently: two opted-in
// acceptance stages of one repository on h1, no concurrency declared, are BOTH
// admitted, each holding only host:h1:capacity. At capacity 2 (fishhawkd's
// --default-host-capacity; a request's capacity never sizes admission) a
// third (plan) stage queues on host:h1:capacity listing both as holders.
func TestHostDispatch_StageEnvironmentAcceptancesAdmitConcurrently(t *testing.T) {
	f := newSCPGWith(t, pgStore, withDefaultHostCapacity(2))
	doc := stageEnvAdmissionSpec(t, true, "")
	a := f.specStageOf(fhRepo, run.StageTypeAcceptance, doc)
	b := f.specStageOf(fhRepo, run.StageTypeAcceptance, doc)
	for name, st := range map[string]*run.Stage{"A": a, "B": b} {
		f.admitted(st, hostBody("h1"))
		var keys []string
		for _, r := range f.slotRows(st.ID) {
			if r.state != "held" {
				t.Errorf("%s slot row %s state = %s, want held", name, r.key, r.state)
			}
			keys = append(keys, r.key)
		}
		if !slices.Equal(keys, []string{"host:h1:capacity"}) {
			t.Errorf("%s slot row keys = %v, want only host:h1:capacity", name, keys)
		}
	}

	d, _, raw := f.queued(f.stage(fhRepo, run.StageTypePlan), hostBody("h1"))
	g, ok := groupStateOf(queuedGroups(t, raw), "host:h1:capacity")
	if d.Group != "host:h1:capacity" || !ok || g.Limit != 2 {
		t.Fatalf("plan details = %s, want queued in host:h1:capacity at limit 2", raw)
	}
	holders := holderIDs(g.Holders)
	if len(holders) != 2 || !slices.Contains(holders, a.ID) || !slices.Contains(holders, b.ID) {
		t.Errorf("host:h1:capacity holders = %v, want both opted-in acceptances %s and %s", holders, a.ID, b.ID)
	}
	if n := f.heldRows("host:h1:preview-target"); n != 0 {
		t.Errorf("held host:h1:preview-target rows = %d, want 0", n)
	}
	f.assertNoSpecAcceptanceGroup()
}

// TestHostDispatch_FixedTargetAcceptanceQueuesUntilRelease: two acceptance
// stages that have NOT opted in, each declaring {group: preview-target, scope:
// host}: B queues in host:h1:preview-target behind holder A with one
// stage_concurrency_queued audit row, and is admitted once A settles.
func TestHostDispatch_FixedTargetAcceptanceQueuesUntilRelease(t *testing.T) {
	f := newSCPG(t, pgStore)
	doc := stageEnvAdmissionSpec(t, false, groupsSpec(groupEntry("preview-target", "host", 0)))
	a := f.specStageOf(fhRepo, run.StageTypeAcceptance, doc)
	b := f.specStageOf(fhRepo, run.StageTypeAcceptance, doc)
	f.admitted(a, hostBody("h1"))

	d, _, raw := f.queued(b, hostBody("h1"))
	g, ok := groupStateOf(queuedGroups(t, raw), "host:h1:preview-target")
	if d.Group != "host:h1:preview-target" || !ok || g.Limit != 1 || !sameStageIDs(holderIDs(g.Holders), a.ID) {
		t.Fatalf("B details = %s, want queued in host:h1:preview-target (limit 1) behind A", raw)
	}
	var queuedRows int
	for _, r := range f.auditRows(b.RunID) {
		if r.category == CategoryStageConcurrencyQueued {
			queuedRows++
			if r.payload["group"] != "host:h1:preview-target" {
				t.Errorf("B queued row group = %v, want host:h1:preview-target", r.payload["group"])
			}
		}
	}
	if queuedRows != 1 {
		t.Errorf("B stage_concurrency_queued rows = %d, want 1", queuedRows)
	}

	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.admitted(b, hostBody("h1"))
	var keys []string
	for _, r := range f.slotRows(b.ID) {
		keys = append(keys, r.key)
	}
	if !slices.Contains(keys, "host:h1:preview-target") {
		t.Errorf("B slot row keys after release = %v, want host:h1:preview-target held", keys)
	}
	f.assertNoSpecAcceptanceGroup()
}
