package adrclause

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

// Fixed independently of the loaded archive and the check index.
func importPass() checkObservation {
	return checkObservation{
		MemberDigest: putStatement(Catalog{}, exampleStatements()["ADR-001"]),
		DeviationID:  "ADR-001.import", ClosureCheck: "Verify all imported records persist",
		ArtifactRevision: artifact, AsOf: instant(60), Verified: true, Verdict: checkPass,
	}
}

func TestDeviationEvidence(t *testing.T) {
	pass := importPass()
	authority := map[string]Authority{
		"ADR-001": {Manual: true, Live: map[string]UseClass{pass.MemberDigest: Exact, "old": Stale}},
		"ADR-004": {Manual: true, Live: exactTools()},
	}
	v := Deviation{ID: "ADR-001.import", Affected: []string{store}, OwnerIssue: 201, ClosureCheck: "Verify all imported records persist"}
	missing := Markers{Incomplete: ReasonSet{{"missing_check", v.ID}: {}}}
	conflict := Markers{Conflict: ReasonSet{{"check_conflict", v.ID}: {}}}
	check := func(t *testing.T, revision string, status DeviationStatus, reasons Markers, observations ...checkObservation) {
		t.Helper()
		want := Departure{ID: v.ID, OwnerIssue: 201, ClosureCheck: v.ClosureCheck, ArtifactRevision: revision, Status: status, Resolution: reasons}
		for range 2 {
			index := indexChecks(observations, authority, instant(60), revision)
			if got := index.departure(v, revision); !reflect.DeepEqual(got, want) {
				t.Fatalf("status=%q reasons=%v revision=%q, want %q %v %q (see adrclause/README.md and docs/spec/adr-clauses-v1.md)",
					got.Status, got.Resolution, got.ArtifactRevision, status, reasons, revision)
			}
			slices.Reverse(observations)
		}
	}
	fail, unverified, stale, wrong, unknown := pass, pass, pass, pass, pass
	fail.Verdict = checkFail
	unverified.Verified = false
	stale.AsOf = instant(60).Add(-time.Nanosecond)
	wrong.ArtifactRevision = exampleCommit
	unknown.Verdict = "pending"
	t.Run("pass", func(t *testing.T) { check(t, artifact, Resolved, Markers{}, pass) })
	t.Run("failure", func(t *testing.T) { check(t, artifact, Unresolved, Markers{}, fail) })
	t.Run("absent", func(t *testing.T) { check(t, artifact, "", missing) })
	t.Run("conflict", func(t *testing.T) { check(t, artifact, "", conflict, pass, fail) })
	t.Run("repeated", func(t *testing.T) {
		check(t, artifact, Resolved, Markers{}, pass, pass)
		check(t, artifact, Unresolved, Markers{}, fail, fail)
		check(t, artifact, "", conflict, pass, fail, pass, fail)
	})
	t.Run("same instant", func(t *testing.T) {
		local := pass
		local.AsOf = local.AsOf.In(time.FixedZone("provider", -3600))
		check(t, artifact, Resolved, Markers{}, local)
	})
	t.Run("opaque", func(t *testing.T) {
		opaque := pass
		opaque.ArtifactRevision = " build-5 "
		check(t, opaque.ArtifactRevision, Resolved, Markers{}, opaque)
		check(t, "build-5", "", missing, opaque)
	})
	for name, bad := range map[string]checkObservation{
		"unverified": unverified, "stale": stale, "archive commit": wrong, "unsupported": unknown,
	} {
		t.Run(name, func(t *testing.T) {
			check(t, artifact, "", missing, bad)
			check(t, artifact, Unresolved, Markers{}, fail, bad)
			check(t, artifact, Resolved, Markers{}, pass, bad)
		})
	}
	for name, edit := range map[string]func(*checkObservation){
		"missing time":    func(o *checkObservation) { o.AsOf = time.Time{} },
		"future":          func(o *checkObservation) { o.AsOf = instant(61) },
		"old member":      func(o *checkObservation) { o.MemberDigest = "old" },
		"foreign member":  func(o *checkObservation) { o.MemberDigest = toolsDigest },
		"other name":      func(o *checkObservation) { o.ClosureCheck += " " },
		"other ID":        func(o *checkObservation) { o.DeviationID = "ADR-001.retry" },
		"revision prefix": func(o *checkObservation) { o.ArtifactRevision = artifact[:12] },
		"other revision":  func(o *checkObservation) { o.ArtifactRevision = artifact + "0" },
		"missing verdict": func(o *checkObservation) { o.Verdict = "" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := pass
			edit(&bad)
			check(t, artifact, "", missing, bad)
		})
	}
	for name, revision := range map[string]string{"empty": "", "blank": " \t", "invalid": "a\xff", "replacement": "a\ufffd"} {
		t.Run(name, func(t *testing.T) {
			same := pass
			same.ArtifactRevision = revision
			check(t, revision, "", Markers{Incomplete: ReasonSet{{"missing_check", v.ID}: {}, {"missing_artifact_revision", v.ID}: {}}}, same)
		})
	}
}
