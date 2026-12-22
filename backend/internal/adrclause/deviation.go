package adrclause

import "time"

type checkKey struct {
	id, name string
}

type checkOutcome struct {
	passed, failed bool
}

type checkIndex struct {
	outcomes        map[checkKey]checkOutcome
	invalidRevision bool
}

// Exact binds the source and entire declaration, including the owner and
// affected clauses. Only the declaring ADR's live member can supply proof.
func indexChecks(observations []checkObservation, authority map[string]Authority, at time.Time, revision string) *checkIndex {
	if !validText(revision) {
		return &checkIndex{invalidRevision: true}
	}
	index := make(map[checkKey]checkOutcome)
	for _, o := range observations {
		if !o.Verified || !o.AsOf.Equal(at) || o.ArtifactRevision != revision ||
			authority[clauseOwner(o.DeviationID)].Live[o.MemberDigest] != Exact {
			continue
		}
		key := checkKey{o.DeviationID, o.ClosureCheck}
		out := index[key]
		switch o.Verdict {
		case checkPass:
			out.passed = true
		case checkFail:
			out.failed = true
		default:
			continue
		}
		index[key] = out
	}
	return &checkIndex{outcomes: index}
}

func (index checkIndex) departure(v Deviation, revision string) Departure {
	row := Departure{ID: v.ID, OwnerIssue: v.OwnerIssue, ClosureCheck: v.ClosureCheck, ArtifactRevision: revision}
	out := index.outcomes[checkKey{v.ID, v.ClosureCheck}]
	switch {
	case out.passed && out.failed:
		row.Resolution.Conflict = ReasonSet{{"check_conflict", v.ID}: {}}
	case out.passed:
		row.Status = Resolved
	case out.failed:
		row.Status = Unresolved
	default:
		row.Resolution.gap("missing_check", v.ID)
		if index.invalidRevision {
			row.Resolution.gap("missing_artifact_revision", v.ID)
		}
	}
	return row
}
