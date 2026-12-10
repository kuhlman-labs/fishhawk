package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// #5672: the stage_concurrency_queued and stage_concurrency_admitted audit
// rows record, per host-sized group, the rung its governing limit came from
// (`source`: declaration | fishhawkd_default | default) and, on the
// declaration rung, the fresh heartbeat row's token id
// (`declaring_token_id`). TestHostGroupProvenance pins the pure resolver;
// TestStageConcurrencyAuditProvenance_A8PreviewTargetDefault drives the real
// resolver and emitters into an in-memory audit repository; the
// TestHostLimitProvenance_ tests cross the real heartbeat handler, Postgres
// heartbeat row, marker, Postgres slot store and committed audit_entries.
//
// ADR-154 D3 (#5745) completes the view: stageGroupProvenance reports a
// source for EVERY group of the set (spec / default beside the host rungs)
// and an ignored_declaration {stale, N} / {dropped} beside a fallback.
// TestStageGroupProvenance pins it pure; the end-to-end reads are in
// stage_concurrency_limit_source_test.go.

// provNone marks a group hostGroupProvenance must leave absent.
var provNone = hostLimitProvenance{}

// TestHostGroupProvenance: one row per branch of hostGroupProvenance over a
// one-group set on host h1 (or "", read as concurrency.UnknownHost). want == provNone
// means the key is absent. Every row also renders the entry through
// toConcurrencyAuditGroupRefs and checks the JSON keys: `source` present
// exactly when the group has provenance, `declaring_token_id` present exactly
// when the token is non-empty (so a declaration with no token id omits it).
func TestHostGroupProvenance(t *testing.T) {
	decl := hostLimitProvenance{Source: hostCapacitySourceDeclaration, DeclaringTokenID: "tok-1"}
	fhd := hostLimitProvenance{Source: hostCapacitySourceFishhawkdDefault}
	def := hostLimitProvenance{Source: hostCapacitySourceDefault}
	for _, tc := range []struct {
		name   string
		host   string // "-" = the empty host, else h1
		key    string
		limit  int
		limits hostLimits
		want   hostLimitProvenance
	}{
		{name: "capacity on declaration", key: "host:h1:capacity", limit: 4,
			limits: hostLimits{capacity: 4, source: hostCapacitySourceDeclaration, declaringTokenID: "tok-1"}, want: decl},
		{name: "capacity on declaration with no token id", key: "host:h1:capacity", limit: 4,
			limits: hostLimits{capacity: 4, source: hostCapacitySourceDeclaration}, want: hostLimitProvenance{Source: hostCapacitySourceDeclaration}},
		// A fresh implement-only row: the token is known, but capacity is on
		// fishhawkd's default, so the token must not be attached.
		{name: "capacity on fishhawkd_default with a fresh row's token", key: "host:h1:capacity", limit: 4,
			limits: hostLimits{capacity: 4, source: hostCapacitySourceFishhawkdDefault, declaringTokenID: "tok-1"}, want: fhd},
		{name: "capacity on default", key: "host:h1:capacity", limit: 3,
			limits: hostLimits{capacity: 3, source: hostCapacitySourceDefault}, want: def},
		{name: "implement bound by declaration", key: "local-implement:h1", limit: 2,
			limits: hostLimits{implementLimit: 2, declaringTokenID: "tok-1"}, want: decl},
		{name: "implement bound by fishhawkd default", key: "local-implement:h1", limit: 2,
			limits: hostLimits{defaultImplement: 2, declaringTokenID: "tok-1"}, want: fhd},
		{name: "implement spec equal to declaration", key: "local-implement:h1", limit: 3,
			limits: hostLimits{implementLimit: 3, declaringTokenID: "tok-1"}, want: decl},
		{name: "implement spec governs below declaration", key: "local-implement:h1", limit: 1,
			limits: hostLimits{implementLimit: 4, declaringTokenID: "tok-1"}, want: provNone},
		{name: "implement with no host value", key: "local-implement:h1", limit: 1,
			limits: hostLimits{declaringTokenID: "tok-1"}, want: provNone},
		{name: "verify declared", key: "local-verify:h1", limit: 2,
			limits: hostLimits{declaredGroups: map[string]int{"verify": 2}, defaultGroups: map[string]int{"verify": 3}, declaringTokenID: "tok-1"}, want: decl},
		{name: "verify fishhawkd default", key: "local-verify:h1", limit: 2,
			limits: hostLimits{defaultGroups: map[string]int{"verify": 2}, declaringTokenID: "tok-1"}, want: fhd},
		{name: "verify built-in", key: "local-verify:h1", limit: concurrency.DefaultVerifyLimit,
			limits: hostLimits{declaringTokenID: "tok-1"}, want: def},
		{name: "preview-target declared", key: "host:h1:preview-target", limit: 2,
			limits: hostLimits{declaredGroups: map[string]int{"preview-target": 2}, declaringTokenID: "tok-1"}, want: decl},
		{name: "preview-target built-in", key: "host:h1:preview-target", limit: 1,
			limits: hostLimits{declaringTokenID: "tok-1"}, want: def},
		{name: "repository group", key: "spec:o/r:x", limit: 1,
			limits: hostLimits{capacity: 4, source: hostCapacitySourceDeclaration, declaredGroups: map[string]int{"x": 2}, declaringTokenID: "tok-1"}, want: provNone},
		// Isolates the scope check: a repository key whose scope id equals
		// the host must not be read as a host group.
		{name: "repository group named like the host", key: "spec:h1:x", limit: 1,
			limits: hostLimits{declaredGroups: map[string]int{"x": 2}, declaringTokenID: "tok-1"}, want: provNone},
		{name: "another host's group", key: "host:h2:preview-target", limit: 1,
			limits: hostLimits{declaredGroups: map[string]int{"preview-target": 2}, declaringTokenID: "tok-1"}, want: provNone},
		{name: "unparseable key", key: "not-a-group-key", limit: 1,
			limits: hostLimits{capacity: 4, source: hostCapacitySourceDeclaration, declaringTokenID: "tok-1"}, want: provNone},
		{name: "unknown host capacity", host: "-", key: concurrency.CapacityGroupKey(concurrency.UnknownHost), limit: 3,
			limits: hostLimits{capacity: 3, source: hostCapacitySourceDefault}, want: def},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := "h1"
			if tc.host == "-" { // the marker's "" host: concurrency.UnknownHost
				host = ""
			}
			set := []concurrency.GroupRequest{{Key: tc.key, Limit: tc.limit}}
			got := hostGroupProvenance(set, host, tc.limits)
			want := map[string]hostLimitProvenance{}
			if tc.want != provNone {
				want[tc.key] = tc.want
			}
			if !maps.Equal(got, want) {
				t.Fatalf("hostGroupProvenance(%s) = %+v, want %+v", tc.key, got, want)
			}
			raw, err := json.Marshal(toConcurrencyAuditGroupRefs([]concurrency.GroupState{{Key: tc.key, Limit: tc.limit}}, got))
			if err != nil {
				t.Fatal(err)
			}
			var entries []map[string]any
			if err := json.Unmarshal(raw, &entries); err != nil || len(entries) != 1 {
				t.Fatalf("audit refs = %s (%v), want one entry", raw, err)
			}
			_, hasSource := entries[0]["source"]
			_, hasToken := entries[0]["declaring_token_id"]
			if hasSource != (tc.want.Source != "") || hasToken != (tc.want.DeclaringTokenID != "") {
				t.Fatalf("audit entry = %s, want source key %v and declaring_token_id key %v", raw, tc.want.Source != "", tc.want.DeclaringTokenID != "")
			}
		})
	}
}

// provEntry finds the `groups` entry of an audit payload naming key.
func provEntry(p map[string]any, key string) (map[string]any, bool) {
	gs, _ := p["groups"].([]any)
	for _, g := range gs {
		m, _ := g.(map[string]any)
		if m["group"] == key {
			return m, true
		}
	}
	return nil, false
}

// assertProvEntry checks that payload p (labelled who) names key at limit
// with source src and declaring token tok; "" means the key is ABSENT.
func assertProvEntry(t *testing.T, who string, p map[string]any, key string, limit int, src, tok string) {
	t.Helper()
	e, ok := provEntry(p, key)
	if !ok {
		t.Errorf("%s: groups = %v, want an entry for %s", who, p["groups"], key)
		return
	}
	if n, _ := e["limit"].(float64); int(n) != limit {
		t.Errorf("%s: %s limit = %v, want %d", who, key, e["limit"], limit)
	}
	for field, want := range map[string]string{"source": src, "declaring_token_id": tok} {
		got, present := e[field]
		switch {
		case want == "" && present:
			t.Errorf("%s: %s %s = %v, want the key absent", who, key, field, got)
		case want != "" && got != want:
			t.Errorf("%s: %s %s = %v, want %q", who, key, field, got, want)
		}
	}
}

// fakeCategoryPayloads decodes the auditFake's appended rows of category.
func fakeCategoryPayloads(t *testing.T, fake *auditFake, category string) []map[string]any {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var out []map[string]any
	for _, a := range fake.appended {
		if a.Category != category {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			t.Fatalf("decode %s payload: %v", category, err)
		}
		out = append(out, p)
	}
	return out
}

// TestStageConcurrencyAuditProvenance_A8PreviewTargetDefault (hermetic): an
// UNDECLARED, non-opted-in, host-local acceptance stage resolves (through the
// real resolveStageConcurrency) to the ADR-094 A8 default
// host:h1:preview-target beside host:h1:capacity. Its provenance, emitted by
// the real queued and admitted emitters, names the A6 ladder rung that sized
// it: (i) declaration with the token, (ii) fishhawkd_default, (iii) default;
// (iv) a declared {preview-target, host} on the same stage dedupes to the same
// key and reports the same provenance as (i); (v) an off-host stage holds no
// preview-target and its capacity entry still carries its source.
func TestStageConcurrencyAuditProvenance_A8PreviewTargetDefault(t *testing.T) {
	const pt, cp = "host:h1:preview-target", "host:h1:capacity"
	undeclared := mustValidSpec(t, ptDoc(ptAcceptance("acceptance", ptNamed, []string{"localhost:8090"}, "")))
	declared := mustValidSpec(t, ptDoc(ptAcceptance("acceptance", ptNamed, []string{"localhost:8090"},
		"        concurrency:"+groupsSpec(groupEntry("preview-target", "host", 0))+"\n")))
	offHost := mustValidSpec(t, ptDoc(ptAcceptance("acceptance", ptNamed, []string{"staging.example.com"}, "")))
	declLimits := hostLimits{capacity: 5, source: hostCapacitySourceFishhawkdDefault,
		declaredGroups: map[string]int{"preview-target": 2}, declaringTokenID: "tok-1"}
	for _, tc := range []struct {
		name         string
		doc          string
		limits       hostLimits
		wantPT       bool
		ptLimit      int
		ptSrc, ptTok string
		capSrc       string
	}{
		{name: "declaration", doc: undeclared, limits: declLimits, wantPT: true, ptLimit: 2,
			ptSrc: hostCapacitySourceDeclaration, ptTok: "tok-1", capSrc: hostCapacitySourceFishhawkdDefault},
		{name: "fishhawkd_default", doc: undeclared, wantPT: true, ptLimit: 3, ptSrc: hostCapacitySourceFishhawkdDefault, capSrc: hostCapacitySourceDefault,
			limits: hostLimits{capacity: 5, source: hostCapacitySourceDefault, defaultGroups: map[string]int{"preview-target": 3}, declaringTokenID: "tok-1"}},
		{name: "default", doc: undeclared, wantPT: true, ptLimit: 1, ptSrc: hostCapacitySourceDefault, capSrc: hostCapacitySourceDefault,
			limits: hostLimits{capacity: 5, source: hostCapacitySourceDefault}},
		{name: "declared membership reports the same source", doc: declared, limits: declLimits, wantPT: true, ptLimit: 2,
			ptSrc: hostCapacitySourceDeclaration, ptTok: "tok-1", capSrc: hostCapacitySourceFishhawkdDefault},
		{name: "off-host holds no preview-target", doc: offHost, limits: declLimits, capSrc: hostCapacitySourceFishhawkdDefault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newAuditFake()
			s := New(Config{Addr: "127.0.0.1:0", AuditRepo: fake})
			runRow := &run.Run{ID: uuid.New(), Repo: "org/one", WorkflowID: "wf", WorkflowSpec: []byte(tc.doc)}
			stage := &run.Stage{ID: uuid.New(), RunID: runRow.ID, Type: run.StageTypeAcceptance}
			ctx := context.Background()
			set, err := s.resolveStageConcurrency(ctx, runRow, stage, "h1", tc.limits)
			if err != nil {
				t.Fatalf("resolveStageConcurrency: %v", err)
			}
			set = applyHostImplementCeiling(set, "h1", tc.limits.implementCeiling())
			hasPT := false
			for _, g := range set {
				hasPT = hasPT || g.Key == pt
			}
			if hasPT != tc.wantPT {
				t.Fatalf("precondition: resolved set %+v holds %s = %v, want %v", set, pt, hasPT, tc.wantPT)
			}
			prov := hostGroupProvenance(set, "h1", tc.limits)
			states := make([]concurrency.GroupState, 0, len(set))
			for _, g := range set {
				states = append(states, concurrency.GroupState{Key: g.Key, Limit: g.Limit})
			}
			s.emitStageConcurrencyQueued(ctx, stage, set, "h1", concurrency.Admission{Position: 1, NewlyQueued: true, Groups: states}, prov)
			s.emitStageConcurrencyAdmitted(ctx, stage, set, concurrency.Admission{Admitted: true, Groups: states}, prov)
			queued := fakeCategoryPayloads(t, fake, CategoryStageConcurrencyQueued)
			admitted := fakeCategoryPayloads(t, fake, CategoryStageConcurrencyAdmitted)
			if len(queued) != 1 || len(admitted) != 1 {
				t.Fatalf("rows: %d queued, %d admitted; want one each", len(queued), len(admitted))
			}
			for who, p := range map[string]map[string]any{"queued": queued[0], "admitted": admitted[0]} {
				if tc.wantPT {
					assertProvEntry(t, who, p, pt, tc.ptLimit, tc.ptSrc, tc.ptTok)
				} else if _, ok := provEntry(p, pt); ok {
					t.Errorf("%s: groups = %v, want no %s entry", who, p["groups"], pt)
				}
				assertProvEntry(t, who, p, cp, 5, tc.capSrc, "")
			}
		})
	}
}

// admittedRaw POSTs the marker, requires a 200, and fails when any entry of
// the body's concurrency.groups carries source, declaring_token_id or
// ignored_declaration: the marker body never carries provenance (#5672,
// ADR-154 D3).
func (f *scPG) admittedRaw(st *run.Stage, body string) {
	f.t.Helper()
	w := f.mark(st, body)
	if w.Code != http.StatusOK {
		f.t.Fatalf("marker %s = %d, want 200:\n%s", st.ID, w.Code, w.Body.String())
	}
	var resp struct {
		Concurrency *struct {
			Groups []map[string]any `json:"groups"`
		} `json:"concurrency"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Concurrency == nil {
		f.t.Fatalf("decode marker 200 (%v):\n%s", err, w.Body.String())
	}
	assertNoProvKeys(f.t, "marker 200 concurrency.groups", resp.Concurrency.Groups, w.Body.String())
}

// queuedRaw POSTs the marker, requires a 409 queued, and fails when any entry
// of details.groups carries source, declaring_token_id or ignored_declaration.
func (f *scPG) queuedRaw(st *run.Stage, body string) {
	f.t.Helper()
	_, _, raw := f.queued(st, body)
	var d struct {
		Groups []map[string]any `json:"groups"`
	}
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		f.t.Fatalf("decode 409 details: %v\n%s", err, raw)
	}
	assertNoProvKeys(f.t, "marker 409 details.groups", d.Groups, raw)
}

func assertNoProvKeys(t *testing.T, who string, groups []map[string]any, raw string) {
	t.Helper()
	if len(groups) == 0 {
		t.Fatalf("%s is empty:\n%s", who, raw)
	}
	for _, g := range groups {
		for _, k := range []string{"source", "declaring_token_id", "ignored_declaration"} {
			if _, ok := g[k]; ok {
				t.Errorf("%s entry %v carries %s; the HTTP body must be unchanged:\n%s", who, g["group"], k, raw)
			}
		}
	}
}

// onlyPayload returns the one category row of stageID.
func (f *scPG) onlyPayload(category string, stageID uuid.UUID) map[string]any {
	f.t.Helper()
	ps := f.auditPayloads(category, stageID)
	if len(ps) != 1 {
		f.t.Fatalf("%s rows of %s = %d, want 1: %+v", category, stageID, len(ps), ps)
	}
	return ps[0]
}

// TestHostLimitProvenance_DeclarationRecordsTokenOnAdmittedAndQueued
// (DONE-MEANS): h1 declares host_capacity 2 as host-dispatcher/h1 (token
// tok-hd-h1). Two plans are admitted and each committed
// stage_concurrency_admitted row names host:h1:capacity {2, declaration,
// tok-hd-h1}; a third plan queues and its stage_concurrency_queued row names
// the same.
func TestHostLimitProvenance_DeclarationRecordsTokenOnAdmittedAndQueued(t *testing.T) {
	f := newHCD(t, 0, nil)
	f.declare("h1", "", 2, 0)
	for range 2 {
		st := f.plan()
		f.admittedRaw(st, hostBody("h1"))
		assertProvEntry(t, "admitted row", f.onlyPayload(CategoryStageConcurrencyAdmitted, st.ID),
			"host:h1:capacity", 2, hostCapacitySourceDeclaration, "tok-hd-h1")
	}
	third := f.plan()
	f.queuedRaw(third, hostBody("h1"))
	assertProvEntry(t, "queued row", f.onlyPayload(CategoryStageConcurrencyQueued, third.ID),
		"host:h1:capacity", 2, hostCapacitySourceDeclaration, "tok-hd-h1")
}

// TestHostLimitProvenance_FishhawkdDefaultCarriesNoToken: an implement-only
// fresh declaration (host_implement_limit 1) under fishhawkd's default
// capacity 4 and an implement spec {limit: 3}. The row is fresh, so the token
// is known; the admitted row's capacity entry is {4, fishhawkd_default} with
// NO declaring_token_id, and local-implement:h1 is {1, declaration,
// tok-hd-h1}.
func TestHostLimitProvenance_FishhawkdDefaultCarriesNoToken(t *testing.T) {
	f := newHCD(t, 4, nil)
	f.declare("h1", "", 0, 1)
	st := f.specStageOf(fhRepo, run.StageTypeImplement, implementSpec(t, 3))
	f.admittedRaw(st, hostBody("h1"))
	p := f.onlyPayload(CategoryStageConcurrencyAdmitted, st.ID)
	assertProvEntry(t, "admitted row", p, "host:h1:capacity", 4, hostCapacitySourceFishhawkdDefault, "")
	assertProvEntry(t, "admitted row", p, "local-implement:h1", 1, hostCapacitySourceDeclaration, "tok-hd-h1")
}

// TestHostLimitProvenance_ImplementCeilingSource (ADR-154 D2, D3): fishhawkd's
// --default-host-implement-limit 4 under spec {limit: 2} leaves
// local-implement:h1 at 2 with source spec (the spec governs, #5745); a
// default of 2 under spec {limit: 3} binds, and the entry at 2 reports
// fishhawkd_default with no token; with no spec declaration the stage-type
// default 1 governs below the default 4 and reports default.
func TestHostLimitProvenance_ImplementCeilingSource(t *testing.T) {
	for _, tc := range []struct {
		name              string
		defaultImpl, spec int
		wantLimit         int
		wantSrc           string
	}{
		{name: "spec governs", defaultImpl: 4, spec: 2, wantLimit: 2, wantSrc: concurrency.LimitSourceSpec},
		{name: "fishhawkd default binds", defaultImpl: 2, spec: 3, wantLimit: 2, wantSrc: hostCapacitySourceFishhawkdDefault},
		{name: "stage-type default governs", defaultImpl: 4, spec: 0, wantLimit: 1, wantSrc: concurrency.LimitSourceDefault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHCDImplement(t, 0, tc.defaultImpl, nil)
			st := f.specStageOf(fhRepo, run.StageTypeImplement, implementSpec(t, tc.spec))
			f.admittedRaw(st, hostBody("h1"))
			p := f.onlyPayload(CategoryStageConcurrencyAdmitted, st.ID)
			assertProvEntry(t, "admitted row", p, "local-implement:h1", tc.wantLimit, tc.wantSrc, "")
			assertProvEntry(t, "admitted row", p, "host:h1:capacity", concurrency.DefaultHostCapacity, hostCapacitySourceDefault, "")
		})
	}
}

// TestHostLimitProvenance_VerifyPassRecordsHostGroupSource (ADR-094 A6): h1
// declares host_group_limits {verify: 2}; an admitted merge-candidate verify
// pass's row names local-verify:h1 {2, declaration, tok-hd-h1} and
// host:h1:capacity {8, fishhawkd_default} with no token.
func TestHostLimitProvenance_VerifyPassRecordsHostGroupSource(t *testing.T) {
	f := newHGL(t, nil, nil)
	f.declareGroups("", map[string]int{"verify": 2})
	st := f.pass("", "main", "aaaa0001")
	f.admittedRaw(st, hostBody("h1"))
	p := f.onlyPayload(CategoryStageConcurrencyAdmitted, st.ID)
	assertProvEntry(t, "admitted row", p, "local-verify:h1", 2, hostCapacitySourceDeclaration, "tok-hd-h1")
	assertProvEntry(t, "admitted row", p, "host:h1:capacity", hglHostCapacity, hostCapacitySourceFishhawkdDefault, "")
}

// TestHostLimitProvenance_A8PreviewTargetDefault (ADR-094 A8 default through
// the A6 ladder): an undeclared host-local acceptance A (org/one) is admitted
// and B (org/two) queues on host:h1:preview-target at limit 1. A's admitted
// row and B's queued row name host:h1:preview-target with the rung that sized
// it, and host:h1:capacity {8, fishhawkd_default} with no token.
func TestHostLimitProvenance_A8PreviewTargetDefault(t *testing.T) {
	for _, tc := range []struct {
		name     string
		defaults map[string]int
		declare  bool
		src, tok string
	}{
		{name: "declaration", declare: true, src: hostCapacitySourceDeclaration, tok: "tok-hd-h1"},
		{name: "fishhawkd_default", defaults: map[string]int{"preview-target": 1}, src: hostCapacitySourceFishhawkdDefault},
		{name: "default", src: hostCapacitySourceDefault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHGL(t, tc.defaults, nil)
			if tc.declare {
				f.declareGroups("", map[string]int{"preview-target": 1})
			}
			doc := stageEnvAdmissionSpec(t, false, "")
			a := f.specStageOf("org/one", run.StageTypeAcceptance, doc)
			b := f.specStageOf("org/two", run.StageTypeAcceptance, doc)
			f.admittedRaw(a, hostBody("h1"))
			f.queuedRaw(b, hostBody("h1"))
			for who, p := range map[string]map[string]any{
				"A admitted row": f.onlyPayload(CategoryStageConcurrencyAdmitted, a.ID),
				"B queued row":   f.onlyPayload(CategoryStageConcurrencyQueued, b.ID),
			} {
				assertProvEntry(t, who, p, "host:h1:preview-target", 1, tc.src, tc.tok)
				assertProvEntry(t, who, p, "host:h1:capacity", hglHostCapacity, hostCapacitySourceFishhawkdDefault, "")
			}
		})
	}
}

// TestStageGroupProvenance (ADR-154 D3, #5745): one row per group kind and
// rung of stageGroupProvenance over a one-group set on h1 (or "", read as
// concurrency.UnknownHost). want == provNone means the key is absent. Every
// row also renders the entry through toConcurrencyAuditGroupRefs and checks
// that `ignored_declaration` is present exactly when a reason is, and its
// `limit` exactly when the reason is stale.
//
// Mechanisms: "implement spec equal to declaration" is spec-sized at 3 under
// a declared 3, so only the host-binding equality keeps the host rung
// (`c > 0 && g.Limit == c` mutated to `<` falls through to spec). The stale
// rows carry a value for ANOTHER ladder field beside the asked one where
// that isolates the per-field lookup.
func TestStageGroupProvenance(t *testing.T) {
	stale := func(capacity, implement int, groups map[string]int) *hostStaleDeclaration {
		return &hostStaleDeclaration{capacity: capacity, implement: implement, groups: groups}
	}
	src := func(s string) hostLimitProvenance { return hostLimitProvenance{Source: s} }
	withStale := func(s string, n int) hostLimitProvenance {
		return hostLimitProvenance{Source: s, IgnoredDeclaration: concurrency.IgnoredDeclarationStale, IgnoredDeclarationLimit: n}
	}
	withDropped := func(s string) hostLimitProvenance {
		return hostLimitProvenance{Source: s, IgnoredDeclaration: concurrency.IgnoredDeclarationDropped}
	}
	const (
		spec = concurrency.LimitSourceSpec
		decl = hostCapacitySourceDeclaration
		fhd  = hostCapacitySourceFishhawkdDefault
		def  = hostCapacitySourceDefault
	)
	for _, tc := range []struct {
		name      string
		host      string // "-" = the empty host, else h1
		key       string
		limit     int
		specSized bool
		limits    hostLimits
		want      hostLimitProvenance
	}{
		// Capacity: the host rung, plus an ignored declaration.
		{name: "capacity on declaration", key: "host:h1:capacity", limit: 4,
			limits: hostLimits{capacity: 4, source: decl, declaringTokenID: "tok-1"},
			want:   hostLimitProvenance{Source: decl, DeclaringTokenID: "tok-1"}},
		{name: "capacity fishhawkd_default beside a stale capacity", key: "host:h1:capacity", limit: 2,
			limits: hostLimits{capacity: 2, source: fhd, stale: stale(7, 0, nil)}, want: withStale(fhd, 7)},
		{name: "capacity default beside a dropped declaration", key: "host:h1:capacity", limit: 3,
			limits: hostLimits{capacity: 3, source: def, droppedDeclaration: true}, want: withDropped(def)},
		{name: "capacity with a stale implement value only", key: "host:h1:capacity", limit: 3,
			limits: hostLimits{capacity: 3, source: def, stale: stale(0, 4, map[string]int{"verify": 2})}, want: src(def)},
		// local-implement: host rung when it binds, else spec or default.
		{name: "implement spec equal to declaration", key: "local-implement:h1", limit: 3, specSized: true,
			limits: hostLimits{implementLimit: 3, declaringTokenID: "tok-1"},
			want:   hostLimitProvenance{Source: decl, DeclaringTokenID: "tok-1"}},
		{name: "implement spec equal to fishhawkd default", key: "local-implement:h1", limit: 2, specSized: true,
			limits: hostLimits{defaultImplement: 2}, want: src(fhd)},
		{name: "implement spec below the host value", key: "local-implement:h1", limit: 1, specSized: true,
			limits: hostLimits{implementLimit: 4, declaringTokenID: "tok-1"}, want: src(spec)},
		{name: "implement shorthand with no host value", key: "local-implement:h1", limit: 2, specSized: true,
			want: src(spec)},
		{name: "implement stage-type default", key: "local-implement:h1", limit: concurrency.DefaultLimit,
			want: src(def)},
		{name: "implement {implement, host} entry below the host value", key: "local-implement:h1", limit: concurrency.DefaultLimit,
			limits: hostLimits{defaultImplement: 3}, want: src(def)},
		{name: "implement fishhawkd_default beside a stale implement", key: "local-implement:h1", limit: 2, specSized: true,
			limits: hostLimits{defaultImplement: 2, stale: stale(5, 3, nil)}, want: withStale(fhd, 3)},
		{name: "implement spec beside a stale implement", key: "local-implement:h1", limit: 1, specSized: true,
			limits: hostLimits{stale: stale(0, 3, nil)}, want: withStale(spec, 3)},
		{name: "implement default beside a dropped declaration", key: "local-implement:h1", limit: 1,
			limits: hostLimits{droppedDeclaration: true}, want: withDropped(def)},
		{name: "implement with a stale capacity value only", key: "local-implement:h1", limit: 1,
			limits: hostLimits{stale: stale(5, 0, nil)}, want: src(def)},
		// Host groups: the A6 rung, plus an ignored declaration.
		{name: "verify fishhawkd_default beside a stale verify", key: "local-verify:h1", limit: 3,
			limits: hostLimits{defaultGroups: map[string]int{"verify": 3}, stale: stale(5, 2, map[string]int{"verify": 4})}, want: withStale(fhd, 4)},
		{name: "verify built-in beside a dropped declaration", key: "local-verify:h1", limit: concurrency.DefaultVerifyLimit,
			limits: hostLimits{droppedDeclaration: true}, want: withDropped(def)},
		{name: "preview-target built-in beside a stale preview-target", key: "host:h1:preview-target", limit: 1,
			limits: hostLimits{stale: stale(0, 0, map[string]int{"preview-target": 2})}, want: withStale(def, 2)},
		{name: "named host group with a stale value for another name", key: "host:h1:deploy", limit: 1,
			limits: hostLimits{stale: stale(5, 2, map[string]int{"verify": 4})}, want: src(def)},
		{name: "host group declared", key: "host:h1:deploy", limit: 2,
			limits: hostLimits{declaredGroups: map[string]int{"deploy": 2}, declaringTokenID: "tok-1"},
			want:   hostLimitProvenance{Source: decl, DeclaringTokenID: "tok-1"}},
		// Repository groups: spec, never an ignored declaration.
		{name: "repository group", key: "spec:o/r:x", limit: 2, specSized: true,
			limits: hostLimits{droppedDeclaration: true}, want: src(spec)},
		{name: "repository group beside a stale row", key: "spec:o/r:x", limit: 2, specSized: true,
			limits: hostLimits{stale: stale(5, 2, map[string]int{"x": 3})}, want: src(spec)},
		{name: "repository group named like the host", key: "spec:h1:implement", limit: 1,
			limits: hostLimits{stale: stale(0, 3, nil)}, want: src(spec)},
		// Absent.
		{name: "another host's group", key: "host:h2:preview-target", limit: 1,
			limits: hostLimits{droppedDeclaration: true}},
		{name: "another host's implement group", key: "local-implement:h2", limit: 1, specSized: true},
		{name: "unparseable key", key: "not-a-group-key", limit: 1, specSized: true,
			limits: hostLimits{droppedDeclaration: true}},
		{name: "unknown host implement default", host: "-", key: concurrency.DefaultGroupKey(concurrency.UnknownHost), limit: 1,
			want: src(def)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := "h1"
			if tc.host == "-" {
				host = ""
			}
			set := []concurrency.GroupRequest{{Key: tc.key, Limit: tc.limit}}
			var sized map[string]bool
			if tc.specSized {
				sized = map[string]bool{tc.key: true}
			}
			got := stageGroupProvenance(set, host, tc.limits, sized)
			want := map[string]hostLimitProvenance{}
			if tc.want != provNone {
				want[tc.key] = tc.want
			}
			if !maps.Equal(got, want) {
				t.Fatalf("stageGroupProvenance(%s) = %+v, want %+v", tc.key, got, want)
			}
			raw, err := json.Marshal(toConcurrencyAuditGroupRefs([]concurrency.GroupState{{Key: tc.key, Limit: tc.limit}}, got))
			if err != nil {
				t.Fatal(err)
			}
			var entries []map[string]any
			if err := json.Unmarshal(raw, &entries); err != nil || len(entries) != 1 {
				t.Fatalf("audit refs = %s (%v), want one entry", raw, err)
			}
			ign, hasIgn := entries[0]["ignored_declaration"].(map[string]any)
			if hasIgn != (tc.want.IgnoredDeclaration != "") {
				t.Fatalf("audit entry = %s, want ignored_declaration present = %v", raw, tc.want.IgnoredDeclaration != "")
			}
			if hasIgn {
				_, hasLimit := ign["limit"]
				if ign["reason"] != tc.want.IgnoredDeclaration || hasLimit != (tc.want.IgnoredDeclaration == concurrency.IgnoredDeclarationStale) {
					t.Fatalf("audit entry = %s, want ignored_declaration reason %q with a limit only when stale", raw, tc.want.IgnoredDeclaration)
				}
			}
		})
	}
}

// TestStageGroupProvenance_SpecSizedKeys: resolveStageConcurrencySet marks
// exactly the keys the stage's declaration sized. Bare {limit: N} sizes
// local-implement:h1; the named shorthand sizes spec:<repo>:<name> and NOT the
// implement default; a `groups` list sizes its repository entries and never a
// host entry ({implement, host} takes the forced DefaultLimit); an undeclared
// stage sizes nothing. The provenance column follows.
func TestStageGroupProvenance_SpecSizedKeys(t *testing.T) {
	const repo = "org/one"
	for _, tc := range []struct {
		name  string
		block string
		want  map[string]string // key -> source
	}{
		{name: "undeclared", block: "",
			want: map[string]string{"local-implement:h1": concurrency.LimitSourceDefault, "host:h1:capacity": hostCapacitySourceDefault}},
		{name: "bare limit", block: "\n          limit: 2",
			want: map[string]string{"local-implement:h1": concurrency.LimitSourceSpec, "host:h1:capacity": hostCapacitySourceDefault}},
		{name: "named shorthand", block: "\n          group: x\n          limit: 2",
			want: map[string]string{"local-implement:h1": concurrency.LimitSourceDefault, "spec:org/one:x": concurrency.LimitSourceSpec, "host:h1:capacity": hostCapacitySourceDefault}},
		{name: "groups list", block: groupsSpec(groupEntry("implement", "host", 0), groupEntry("deploy", "repository", 2), groupEntry("docs", "host", 0)),
			want: map[string]string{"local-implement:h1": concurrency.LimitSourceDefault, "spec:org/one:deploy": concurrency.LimitSourceSpec,
				"host:h1:docs": hostCapacitySourceDefault, "host:h1:capacity": hostCapacitySourceDefault}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Addr: "127.0.0.1:0"})
			runRow := &run.Run{ID: uuid.New(), Repo: repo, WorkflowID: "wf", WorkflowSpec: []byte(mustParseSpec(t, typedSpec(run.StageTypeImplement, tc.block)))}
			stage := &run.Stage{ID: uuid.New(), RunID: runRow.ID, Type: run.StageTypeImplement}
			limits := hostLimits{capacity: 3, source: hostCapacitySourceDefault}
			set, sized, err := s.resolveStageConcurrencySet(context.Background(), runRow, stage, "h1", limits)
			if err != nil {
				t.Fatalf("resolveStageConcurrencySet: %v", err)
			}
			prov := stageGroupProvenance(set, "h1", limits, sized)
			got := map[string]string{}
			for _, g := range set {
				got[g.Key] = prov[g.Key].Source
			}
			if !maps.Equal(got, tc.want) {
				t.Fatalf("set %+v sized %v: sources = %v, want %v", set, sized, got, tc.want)
			}
		})
	}
}

// hbReadErrRepo is a heartbeat repository whose Get answers rec as FOUND and
// an error together, so a reader that ignored the error would see a stale
// declaration.
type hbReadErrRepo struct {
	dispatcherheartbeat.Repository
	rec dispatcherheartbeat.Record
}

func (r hbReadErrRepo) Get(context.Context, string, string) (dispatcherheartbeat.Record, bool, error) {
	return r.rec, true, errors.New("heartbeat read failed")
}

// stageProvOver resolves the implement stage of doc on h1 through the REAL
// readHostLimits over repo (the server clock at hcdT0), the ceiling and
// stageGroupProvenance, and returns the limits and the provenance.
func stageProvOver(t *testing.T, repo dispatcherheartbeat.Repository, defaultImpl int, doc string) (hostLimits, []concurrency.GroupRequest, map[string]hostLimitProvenance) {
	t.Helper()
	s := New(Config{Addr: "127.0.0.1:0", HostDispatcherHeartbeatRepo: repo, DefaultHostImplementLimit: defaultImpl})
	s.nowFunc = func() time.Time { return hcdT0 }
	runRow := &run.Run{ID: uuid.New(), Repo: fhRepo, WorkflowID: "wf", WorkflowSpec: []byte(doc)}
	stage := &run.Stage{ID: uuid.New(), RunID: runRow.ID, Type: run.StageTypeImplement}
	limits := s.resolveHostLimits(context.Background(), runRow, "h1")
	set, sized, err := s.resolveStageConcurrencySet(context.Background(), runRow, stage, "h1", limits)
	if err != nil {
		t.Fatalf("resolveStageConcurrencySet: %v", err)
	}
	set = applyHostImplementCeiling(set, "h1", limits.implementCeiling())
	return limits, set, stageGroupProvenance(set, "h1", limits, sized)
}

// memHeartbeat is a memory heartbeat repository holding one h1 row.
func memHeartbeat(t *testing.T, rec dispatcherheartbeat.Record) dispatcherheartbeat.Repository {
	t.Helper()
	mem := dispatcherheartbeat.NewMemoryRepository()
	rec.HostLabel = "h1"
	if err := mem.Upsert(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return mem
}

// TestStageGroupProvenance_StaleDeclarationBesideFallback (ADR-154 D3): an
// exact-account row received beyond StaleAfter (30s interval: 90s) declaring
// host_implement_limit 3, under fishhawkd's --default-host-implement-limit 2
// and spec {limit: 4}, resolves local-implement:h1 to 2 from
// fishhawkd_default with ignored_declaration {stale, 3}. The row is found
// but not fresh, so only the stale capture (`out.stale =
// staleHostDeclaration(rec)`) puts its value beside the fallback. A row
// beyond FutureSkew is not fresh either and is captured the same way. A
// stale row whose only value is invalid (65) records nothing, and a read
// error that also answers a found row records nothing (unknown is not
// stale).
func TestStageGroupProvenance_StaleDeclarationBesideFallback(t *testing.T) {
	doc := implementSpec(t, 4)
	staleRec := dispatcherheartbeat.Record{
		Heartbeat:  hostdispatcher.Heartbeat{IntervalSeconds: 30, HostImplementLimit: hcdIntp(3)},
		ReceivedAt: hcdT0.Add(-2 * time.Minute),
	}
	future := staleRec
	future.ReceivedAt = hcdT0.Add(hostdispatcher.FutureSkew + time.Minute)
	invalid := staleRec
	invalid.Heartbeat.HostImplementLimit = hcdIntp(65)
	fhd := hostLimitProvenance{Source: hostCapacitySourceFishhawkdDefault}
	for _, tc := range []struct {
		name string
		repo func(t *testing.T) dispatcherheartbeat.Repository
		want hostLimitProvenance
	}{
		{name: "stale row", repo: func(t *testing.T) dispatcherheartbeat.Repository { return memHeartbeat(t, staleRec) },
			want: hostLimitProvenance{Source: hostCapacitySourceFishhawkdDefault, IgnoredDeclaration: concurrency.IgnoredDeclarationStale, IgnoredDeclarationLimit: 3}},
		{name: "row beyond future skew", repo: func(t *testing.T) dispatcherheartbeat.Repository { return memHeartbeat(t, future) },
			want: hostLimitProvenance{Source: hostCapacitySourceFishhawkdDefault, IgnoredDeclaration: concurrency.IgnoredDeclarationStale, IgnoredDeclarationLimit: 3}},
		{name: "stale row with only an invalid value", repo: func(t *testing.T) dispatcherheartbeat.Repository { return memHeartbeat(t, invalid) },
			want: fhd},
		{name: "read error with a found stale row", repo: func(*testing.T) dispatcherheartbeat.Repository { return hbReadErrRepo{rec: staleRec} },
			want: fhd},
		{name: "no row", repo: func(*testing.T) dispatcherheartbeat.Repository { return dispatcherheartbeat.NewMemoryRepository() },
			want: fhd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits, set, prov := stageProvOver(t, tc.repo(t), 2, doc)
			if limits.droppedDeclaration {
				t.Fatalf("limits.droppedDeclaration = true, want false (no fresh row)")
			}
			var implLimit int
			for _, g := range set {
				if g.Key == "local-implement:h1" {
					implLimit = g.Limit
				}
			}
			if implLimit != 2 {
				t.Fatalf("local-implement:h1 limit = %d, want 2 (fishhawkd default caps spec 4): %+v", implLimit, set)
			}
			if got := prov["local-implement:h1"]; got != tc.want {
				t.Fatalf("local-implement:h1 provenance = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestReadHostLimits_DroppedDeclarationFlag (ADR-154 D3, ADR-094 A6 item 1):
// a FRESH row whose dropped_declaration names host_implement_limit (ingest
// cleared all three parts) marks every host-ladder group of the set
// (capacity, local-implement, local-verify, preview-target) {dropped}, and
// the repository group none. The row declares nothing, so without the flag
// assignment no entry carries a reason. A STALE row with the same drop is
// not marked (the flag reads a fresh row only), and a fresh row whose stored
// dropped_declaration does not re-validate (renderableDroppedDeclaration) is
// not marked either.
func TestReadHostLimits_DroppedDeclarationFlag(t *testing.T) {
	doc := mustParseSpec(t, typedSpec(run.StageTypeImplement,
		groupsSpec(groupEntry("deploy", "repository", 2), groupEntry("preview-target", "host", 0))))
	fresh := dispatcherheartbeat.Record{
		Heartbeat:          hostdispatcher.Heartbeat{IntervalSeconds: 30},
		DroppedDeclaration: hostdispatcher.DeclarationFieldHostImplementLimit,
		ReceivedAt:         hcdT0,
	}
	stale := fresh
	stale.ReceivedAt = hcdT0.Add(-2 * time.Minute)
	junk := fresh
	junk.DroppedDeclaration = "not a declaration field"
	hostKeys := []string{"host:h1:capacity", "local-implement:h1", "host:h1:preview-target"}
	for _, tc := range []struct {
		name        string
		rec         dispatcherheartbeat.Record
		wantDropped bool
	}{
		{name: "fresh dropped row", rec: fresh, wantDropped: true},
		{name: "stale dropped row", rec: stale},
		{name: "fresh row with an unrenderable drop", rec: junk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits, set, prov := stageProvOver(t, memHeartbeat(t, tc.rec), 0, doc)
			if limits.droppedDeclaration != tc.wantDropped || limits.stale != nil {
				t.Fatalf("limits dropped=%v stale=%+v, want dropped=%v stale=nil", limits.droppedDeclaration, limits.stale, tc.wantDropped)
			}
			if len(set) != 4 {
				t.Fatalf("set = %+v, want capacity, implement, preview-target and the repository group", set)
			}
			wantReason := ""
			if tc.wantDropped {
				wantReason = concurrency.IgnoredDeclarationDropped
			}
			for _, k := range hostKeys {
				if p := prov[k]; p.IgnoredDeclaration != wantReason || p.IgnoredDeclarationLimit != 0 {
					t.Errorf("%s provenance = %+v, want ignored_declaration %q with no limit", k, p, wantReason)
				}
			}
			if p := prov["spec:"+fhRepo+":deploy"]; p != (hostLimitProvenance{Source: concurrency.LimitSourceSpec}) {
				t.Errorf("repository group provenance = %+v, want {spec} with no ignored declaration", p)
			}
		})
	}
	// The verify pass carries local-verify:h1; it is a host-ladder group too.
	t.Run("verify group", func(t *testing.T) {
		limits := hostLimits{capacity: 3, source: hostCapacitySourceDefault, droppedDeclaration: true}
		set := []concurrency.GroupRequest{{Key: "local-verify:h1", Limit: 1}, {Key: "host:h1:capacity", Limit: 3}}
		prov := stageGroupProvenance(set, "h1", limits, nil)
		for _, g := range set {
			if prov[g.Key].IgnoredDeclaration != concurrency.IgnoredDeclarationDropped {
				t.Errorf("%s provenance = %+v, want dropped", g.Key, prov[g.Key])
			}
		}
	})
}

// TestToStageConcurrency_RendersRecordedProvenance: the Stage block's groups
// render each group's RECORDED provenance (GroupState.Provenance) as source
// and ignored_declaration, queued and held; the 409 details' projection of
// the same groups (toConcurrencyGroupStates) carries neither key.
func TestToStageConcurrency_RendersRecordedProvenance(t *testing.T) {
	groups := []concurrency.GroupState{
		{Key: "host:h1:capacity", Limit: 3, Position: 1, Provenance: concurrency.LimitProvenance{Source: concurrency.LimitSourceDefault, IgnoredDeclaration: concurrency.IgnoredDeclarationDropped}},
		{Key: "local-implement:h1", Limit: 2, Position: 1, Provenance: concurrency.LimitProvenance{Source: concurrency.LimitSourceFishhawkdDefault, IgnoredDeclaration: concurrency.IgnoredDeclarationStale, IgnoredDeclarationLimit: 3}},
		{Key: "spec:o/r:x", Limit: 1, Position: 1, Provenance: concurrency.LimitProvenance{Source: concurrency.LimitSourceUnavailable}},
	}
	want := []struct {
		source string
		ign    *concurrencyIgnoredDeclaration
	}{
		{concurrency.LimitSourceDefault, &concurrencyIgnoredDeclaration{Reason: concurrency.IgnoredDeclarationDropped}},
		{concurrency.LimitSourceFishhawkdDefault, &concurrencyIgnoredDeclaration{Reason: concurrency.IgnoredDeclarationStale, Limit: 3}},
		{concurrency.LimitSourceUnavailable, nil},
	}
	for _, state := range []concurrency.SlotState{concurrency.SlotQueued, concurrency.SlotHeld} {
		blk := toStageConcurrency(concurrency.Status{State: state, GroupKey: "local-implement:h1", Limit: 2, Groups: groups})
		if len(blk.Groups) != len(want) {
			t.Fatalf("%s block groups = %+v, want %d", state, blk.Groups, len(want))
		}
		for i, w := range want {
			g := blk.Groups[i]
			if g.Source != w.source || (g.IgnoredDeclaration == nil) != (w.ign == nil) || (w.ign != nil && *g.IgnoredDeclaration != *w.ign) {
				t.Errorf("%s block %s = {%q, %+v}, want {%q, %+v}", state, g.Group, g.Source, g.IgnoredDeclaration, w.source, w.ign)
			}
		}
	}
	raw, err := json.Marshal(toConcurrencyGroupStates(groups, true))
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	assertNoProvKeys(t, "409 details groups", entries, string(raw))
}
