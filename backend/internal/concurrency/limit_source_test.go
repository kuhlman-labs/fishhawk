package concurrency

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Limit provenance (ADR-154 D3, #5745; README.md § "Limit provenance
// (ADR-154 D3)"): every Admit writes each group's source trio on its slot row,
// a held row keeps its admission pair, and StatusForStages reads it back with
// NULL → LimitSourceUnavailable.

func prov(src, ign string, lim int) LimitProvenance {
	return LimitProvenance{Source: src, IgnoredDeclaration: ign, IgnoredDeclarationLimit: lim}
}

func grp(key string, limit int, p LimitProvenance) GroupRequest {
	return GroupRequest{Key: key, Limit: limit, Provenance: p}
}

// rawProvenance is one slot row's three provenance columns, NULL-preserving.
type rawProvenance struct {
	source, ignored *string
	ignoredLimit    *int32
}

func (f *fixture) rawProvenance(stageID uuid.UUID, group string) rawProvenance {
	f.t.Helper()
	var r rawProvenance
	if err := f.pool.QueryRow(context.Background(), `SELECT limit_source, ignored_declaration, ignored_declaration_limit
FROM stage_concurrency_slots WHERE stage_id = $1 AND group_key = $2`, stageID, group).Scan(&r.source, &r.ignored, &r.ignoredLimit); err != nil {
		f.t.Fatalf("read provenance of %s/%s: %v", stageID, group, err)
	}
	return r
}

func strPtr(p *string) string {
	if p == nil {
		return "NULL"
	}
	return "'" + *p + "'"
}

func intPtr(p *int32) string {
	if p == nil {
		return "NULL"
	}
	return strconv.Itoa(int(*p))
}

func (r rawProvenance) String() string {
	return "{" + strPtr(r.source) + ", " + strPtr(r.ignored) + ", " + intPtr(r.ignoredLimit) + "}"
}

// statusProvenance reads one stage's per-group provenance through
// StatusForStages, keyed by group.
func (f *fixture) statusProvenance(stageID uuid.UUID) map[string]LimitProvenance {
	f.t.Helper()
	st, err := f.store.StatusForStages(context.Background(), []uuid.UUID{stageID})
	if err != nil {
		f.t.Fatalf("StatusForStages(%s): %v", stageID, err)
	}
	s, ok := st[stageID]
	if !ok {
		f.t.Fatalf("StatusForStages(%s): no active status", stageID)
	}
	out := map[string]LimitProvenance{}
	for _, g := range s.Groups {
		out[g.Key] = g.Provenance
	}
	return out
}

// TestRecordedLimitSource: a recorded value reads as itself and an
// unrecorded (NULL, so invalid pgtype.Text) one reads `unavailable`, never
// `default`. COUNTERFACTUAL: `return LimitSourceUnavailable` →
// `return LimitSourceDefault` reddens the NULL row.
func TestRecordedLimitSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   pgtype.Text
		want string
	}{
		{"NULL (pre-0130 row)", pgtype.Text{}, LimitSourceUnavailable},
		{"spec", pgtype.Text{String: LimitSourceSpec, Valid: true}, LimitSourceSpec},
		{"declaration", pgtype.Text{String: LimitSourceDeclaration, Valid: true}, LimitSourceDeclaration},
		{"fishhawkd_default", pgtype.Text{String: LimitSourceFishhawkdDefault, Valid: true}, LimitSourceFishhawkdDefault},
		{"default", pgtype.Text{String: LimitSourceDefault, Valid: true}, LimitSourceDefault},
	} {
		if got := recordedLimitSource(tc.in); got != tc.want {
			t.Errorf("recordedLimitSource(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestRequestValidate_LimitProvenance calls validate() directly, with no
// database, so the 0130 CHECKs cannot mask a missing Go check: each refusal
// row is a request that is valid in every other respect. COUNTERFACTUAL:
// delete the g.Provenance.validate() call in Request.validate → every refusal
// row reddens on "validate() = nil".
func TestRequestValidate_LimitProvenance(t *testing.T) {
	t.Parallel()
	base := func(p LimitProvenance) Request {
		return Request{
			StageID: uuid.New(), RunID: uuid.New(), From: run.StageStateAwaitingHostDispatch, Host: "h1",
			Groups: []GroupRequest{grp(CapacityGroupKey("h1"), 3, LimitProvenance{}), grp(testGroup, 2, p)},
		}
	}
	for _, tc := range []struct {
		name    string
		p       LimitProvenance
		message string // a fragment only the provenance check produces
	}{
		{"unknown source", prov("host", "", 0), `limit source "host" is not writable`},
		{"unavailable written", prov(LimitSourceUnavailable, "", 0), `limit source "unavailable" is not writable`},
		{"unknown ignored reason", prov(LimitSourceDefault, "expired", 0), `unknown ignored declaration reason "expired"`},
		{"stale without a limit", prov(LimitSourceFishhawkdDefault, IgnoredDeclarationStale, 0), "stale ignored declaration limit 0 outside 1..64"},
		{"stale limit 65", prov(LimitSourceFishhawkdDefault, IgnoredDeclarationStale, 65), "stale ignored declaration limit 65 outside 1..64"},
		{"stale negative limit", prov(LimitSourceDefault, IgnoredDeclarationStale, -1), "stale ignored declaration limit -1 outside 1..64"},
		{"dropped with a limit", prov(LimitSourceDefault, IgnoredDeclarationDropped, 3), `ignored declaration "dropped" carries limit 3`},
		{"empty reason with a limit", prov(LimitSourceSpec, "", 2), `ignored declaration "" carries limit 2`},
	} {
		t.Run("refuses/"+tc.name, func(t *testing.T) {
			err := base(tc.p).validate()
			if err == nil {
				t.Fatalf("validate() = nil, want ErrInvalidRequest for provenance %+v", tc.p)
			}
			if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), tc.message) || !strings.Contains(err.Error(), testGroup) {
				t.Fatalf("validate() = %v, want ErrInvalidRequest naming group %q and %q", err, testGroup, tc.message)
			}
		})
	}
	for _, tc := range []struct {
		name string
		p    LimitProvenance
	}{
		{"not recorded", LimitProvenance{}},
		{"spec", prov(LimitSourceSpec, "", 0)},
		{"declaration", prov(LimitSourceDeclaration, "", 0)},
		{"fishhawkd_default", prov(LimitSourceFishhawkdDefault, "", 0)},
		{"default", prov(LimitSourceDefault, "", 0)},
		{"fishhawkd_default beside stale 1", prov(LimitSourceFishhawkdDefault, IgnoredDeclarationStale, 1)},
		{"default beside stale 64", prov(LimitSourceDefault, IgnoredDeclarationStale, MaxLimit)},
		{"default beside dropped", prov(LimitSourceDefault, IgnoredDeclarationDropped, 0)},
		{"fishhawkd_default beside dropped", prov(LimitSourceFishhawkdDefault, IgnoredDeclarationDropped, 0)},
	} {
		t.Run("accepts/"+tc.name, func(t *testing.T) {
			if err := base(tc.p).validate(); err != nil {
				t.Fatalf("validate() = %v, want nil for provenance %+v", err, tc.p)
			}
		})
	}
}

// TestAdmit_RecordsLimitProvenancePerGroup: each group's trio persists on
// its own row exactly (approval condition C2: a fully populated row reads
// back {declaration, stale, N}, a not-recorded row reads three NULLs), the
// Admission echoes it per group, and StatusForStages reads it back. The store
// judges only the vocabulary, never the cross-field ladder semantics (the
// server never pairs `declaration` with an ignored declaration), so the
// populated row pins the round trip of all three columns at once.
// COUNTERFACTUAL (C2): swapping any NULLIF to sentinel-first
// (NULLIF(”, g.src), NULLIF(”, g.ign), NULLIF(0, g.ign_lim)) writes the
// sentinel for a populated row, which the 0130 CHECK refuses → the admit
// assertion reddens.
func TestAdmit_RecordsLimitProvenancePerGroup(t *testing.T) {
	f := newFixture(t)
	st := f.stage()
	capKey := CapacityGroupKey("h1")
	named := NamedGroupKey("o/r", "x")
	verify := VerifyGroupKey("h1")
	want := map[string]LimitProvenance{
		capKey:    prov(LimitSourceDeclaration, IgnoredDeclarationStale, 7),
		testGroup: prov(LimitSourceFishhawkdDefault, IgnoredDeclarationDropped, 0),
		named:     prov(LimitSourceSpec, "", 0),
		verify:    {},
	}
	groups := []GroupRequest{grp(named, 1, want[named]), grp(capKey, 3, want[capKey]), grp(testGroup, 1, want[testGroup]), grp(verify, 1, want[verify])}
	a, err := f.store.Admit(context.Background(), setReq(st, groups...))
	if err != nil {
		t.Fatalf("Admit with every provenance shape = %v, want nil (the trio must persist as given)", err)
	}
	if !a.Admitted {
		t.Fatalf("Admit = queued %+v, want admitted", a.Groups)
	}
	for _, g := range a.Groups {
		if g.Provenance != want[g.Key] {
			t.Errorf("Admission group %s provenance = %+v, want %+v", g.Key, g.Provenance, want[g.Key])
		}
	}

	for key, wantRaw := range map[string]string{
		capKey:    "{'declaration', 'stale', 7}",
		testGroup: "{'fishhawkd_default', 'dropped', NULL}",
		named:     "{'spec', NULL, NULL}",
		verify:    "{NULL, NULL, NULL}",
	} {
		if got := f.rawProvenance(st.ID, key).String(); got != wantRaw {
			t.Errorf("slot row %s columns = %s, want %s", key, got, wantRaw)
		}
	}

	got := f.statusProvenance(st.ID)
	for key, w := range want {
		if key == verify {
			w = prov(LimitSourceUnavailable, "", 0)
		}
		if got[key] != w {
			t.Errorf("StatusForStages group %s provenance = %+v, want %+v", key, got[key], w)
		}
	}
}

// TestAdmit_LimitSourceTracksLatestEvaluation: a queued row's trio follows
// every evaluation (decided and contended alike) and a held row keeps the
// pair its admission wrote. The fixture re-evaluates the SAME queued row with
// a different source, so only the ON CONFLICT arm's write distinguishes the
// reads. COUNTERFACTUAL: `limit_source = EXCLUDED.limit_source,` →
// `limit_source = s.limit_source,` reddens the second read (still
// fishhawkd_default).
func TestAdmit_LimitSourceTracksLatestEvaluation(t *testing.T) {
	f := newFixture(t)
	holder, waiter, later := f.stage(), f.stage(), f.stage()
	ctx := context.Background()

	f.mustAdmitSet(holder, grp(testGroup, 1, prov(LimitSourceSpec, "", 0)))

	// (1) First evaluation: queued behind the live holder. The queued
	// verdict echoes the request's provenance per group too.
	q := f.mustQueueSet(waiter, 1, grp(testGroup, 1, prov(LimitSourceFishhawkdDefault, IgnoredDeclarationStale, 2)))
	if len(q.Groups) != 1 || q.Groups[0].Provenance != prov(LimitSourceFishhawkdDefault, IgnoredDeclarationStale, 2) {
		t.Fatalf("queued Admission.Groups = %+v, want one group echoing {fishhawkd_default, stale, 2}", q.Groups)
	}
	if got, want := f.statusProvenance(waiter.ID)[testGroup], prov(LimitSourceFishhawkdDefault, IgnoredDeclarationStale, 2); got != want {
		t.Fatalf("after the first evaluation: waiter provenance = %+v, want %+v", got, want)
	}

	// (2) Decided re-evaluation, still queued: the row now carries it.
	f.mustQueueSet(waiter, 1, grp(testGroup, 1, prov(LimitSourceDeclaration, "", 0)))
	if got, want := f.statusProvenance(waiter.ID)[testGroup], prov(LimitSourceDeclaration, "", 0); got != want {
		t.Fatalf("after a decided re-evaluation: waiter provenance = %+v, want %+v (the latest evaluation)", got, want)
	}

	// (3) Contended re-evaluation (lock miss, queued without deciding): the
	// upsert runs on this path too, so the row still tracks the latest.
	release := f.holdGroupLock()
	a, err := f.store.Admit(ctx, setReq(waiter, grp(testGroup, 1, prov(LimitSourceDefault, IgnoredDeclarationDropped, 0))))
	release()
	if err != nil || a.Admitted || !a.Contended {
		t.Fatalf("contended Admit = %+v, %v; want a contended queue", a, err)
	}
	if got, want := f.statusProvenance(waiter.ID)[testGroup], prov(LimitSourceDefault, IgnoredDeclarationDropped, 0); got != want {
		t.Fatalf("after a contended re-evaluation: waiter provenance = %+v, want %+v", got, want)
	}

	// (4) The holder settles; the waiter's admitting evaluation writes the
	// admission pair.
	f.to(holder.ID, run.StageStateRunning, run.StageStateSucceeded)
	admitted := prov(LimitSourceDeclaration, "", 0)
	f.mustAdmitSet(waiter, grp(testGroup, 1, admitted))

	// (5) Another stage's evaluation in the group, with a different source,
	// leaves the held row's pair untouched; its own row carries its own.
	f.mustQueueSet(later, 1, grp(testGroup, 1, prov(LimitSourceFishhawkdDefault, "", 0)))
	// (6) A re-ask by the held stage itself never reaches the upsert: the
	// drift check refuses it before any slot-row write.
	_, err = f.store.Admit(ctx, setReq(waiter, grp(testGroup, 1, prov(LimitSourceSpec, "", 0))))
	var drift run.StageStateChangedError
	if !errors.As(err, &drift) {
		t.Fatalf("held stage re-ask = %v, want run.StageStateChangedError", err)
	}
	if got := f.statusProvenance(waiter.ID)[testGroup]; got != admitted {
		t.Errorf("held row provenance = %+v, want the admission pair %+v", got, admitted)
	}
	if got, want := f.statusProvenance(later.ID)[testGroup], prov(LimitSourceFishhawkdDefault, "", 0); got != want {
		t.Errorf("later waiter provenance = %+v, want %+v", got, want)
	}
}

// TestStatusForStages_UnrecordedSourceReadsUnavailable: a row whose source
// was never recorded reads `unavailable` with no ignored declaration, on a
// held and a queued status alike. The held fixture is admitted with a full
// trio and then nulled (the pre-0130 row shape), so a reading that reused the
// request or guessed `default` would differ from the recorded NULL.
func TestStatusForStages_UnrecordedSourceReadsUnavailable(t *testing.T) {
	f := newFixture(t)
	held, queued, shorthand := f.stage(), f.stage(), f.stage()
	f.mustAdmitSet(held, grp(testGroup, 1, prov(LimitSourceFishhawkdDefault, IgnoredDeclarationStale, 4)))
	f.mustQueueSet(queued, 1, grp(testGroup, 1, prov(LimitSourceSpec, "", 0)))
	f.exec(`UPDATE stage_concurrency_slots SET limit_source = NULL, ignored_declaration = NULL, ignored_declaration_limit = NULL
WHERE stage_id = ANY($1)`, []uuid.UUID{held.ID, queued.ID})
	// The single-group shorthand carries no provenance, so it records NULLs.
	f.mustQueue(shorthand, 2)

	unavailable := prov(LimitSourceUnavailable, "", 0)
	for name, id := range map[string]uuid.UUID{"held": held.ID, "queued": queued.ID, "shorthand": shorthand.ID} {
		if got := f.statusProvenance(id)[testGroup]; got != unavailable {
			t.Errorf("%s: provenance = %+v, want %+v", name, got, unavailable)
		}
	}
}

// TestSlotRow_LimitSourceCheckRefusesOutOfVocabulary pins the 0130 CHECKs
// against raw writes that bypass validate(): each out-of-vocabulary value is
// refused with check_violation (23514), and every shape the store writes is
// accepted. COUNTERFACTUAL: remove the migration's limit_source CHECK on a
// fresh test database → the "source host" row reddens; remove its
// stale_limit_required CHECK → the "stale without a limit" row reddens.
func TestSlotRow_LimitSourceCheckRefusesOutOfVocabulary(t *testing.T) {
	f := newFixture(t)
	st := f.stage()
	f.mustAdmitSet(st, grp(testGroup, 1, LimitProvenance{}))
	set := func(src, ign, lim string) error {
		_, err := f.pool.Exec(context.Background(), `UPDATE stage_concurrency_slots
SET limit_source = `+src+`, ignored_declaration = `+ign+`, ignored_declaration_limit = `+lim+`
WHERE stage_id = $1`, st.ID)
		return err
	}
	for _, tc := range []struct{ name, src, ign, lim string }{
		{"source host", "'host'", "NULL", "NULL"},
		{"source unavailable", "'unavailable'", "NULL", "NULL"},
		{"source empty", "''", "NULL", "NULL"},
		{"ignored expired", "'default'", "'expired'", "NULL"},
		{"ignored empty", "'default'", "''", "NULL"},
		{"stale limit 0", "'default'", "'stale'", "0"},
		{"stale limit 65", "'default'", "'stale'", "65"},
		{"stale without a limit", "'default'", "'stale'", "NULL"},
		{"dropped with a limit", "'default'", "'dropped'", "3"},
		{"limit without a reason", "'default'", "NULL", "3"},
	} {
		if err := set(tc.src, tc.ign, tc.lim); err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("%s: UPDATE err = %v, want a CHECK violation (23514)", tc.name, err)
		}
	}
	for _, tc := range []struct{ name, src, ign, lim string }{
		{"all NULL", "NULL", "NULL", "NULL"},
		{"spec", "'spec'", "NULL", "NULL"},
		{"declaration", "'declaration'", "NULL", "NULL"},
		{"fishhawkd_default beside stale 64", "'fishhawkd_default'", "'stale'", "64"},
		{"default beside stale 1", "'default'", "'stale'", "1"},
		{"default beside dropped", "'default'", "'dropped'", "NULL"},
	} {
		if err := set(tc.src, tc.ign, tc.lim); err != nil {
			t.Errorf("%s: UPDATE = %v, want accepted", tc.name, err)
		}
	}
}
