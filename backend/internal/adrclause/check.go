package adrclause

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

// Query separates the archive commit from the evaluated artifact and the
// independent repository identity and approval snapshot.
type Query struct {
	Index            repodoc.Request
	Repository       Repository
	Snapshot         time.Time
	Paths            []string
	ArtifactRevision string
}

// Result keeps the evidence and structural findings even for withheld claims.
type Result struct {
	Archive          Archive
	Report           Report
	Authority        map[string]Authority
	ArtifactRevision string
	Paths            map[string]*Projection
	Complete         bool
	Markers
}

// Accounting describes the approved basis for covering one record on a path.
type Accounting string

// Coverage bases for an indexed record.
const (
	Positive Accounting = "positive"
	Residual Accounting = "exclusion"
	Unmapped Accounting = "unmapped"
)

// Projection contains rule blockers only. Copy diagnostics live in Report
// and deviation resolution has its own evidence requirements.
type Projection struct {
	Accounts map[string]Accounting
	Clauses  map[string]*Conclusion
	Complete bool
	Markers
}

// Check evaluates the full archive once, independent of discovery.
func Check(ctx context.Context, resolver repodoc.Resolver, q Query, provider EvidenceProvider) Result {
	a := Load(ctx, resolver, q.Index)
	r := Result{
		Archive: a, Report: Validate(a),
		Authority:        VerifyAuthority(ctx, q.Repository, q.Snapshot, provider, a),
		ArtifactRevision: q.ArtifactRevision, Paths: map[string]*Projection{},
	}
	if len(q.Paths) == 0 {
		r.gap("empty_query", "")
	}
	for _, path := range slices.Compact(slices.Sorted(slices.Values(q.Paths))) {
		p := r.project(path)
		r.Paths[path] = p
		r.merge(p.Markers)
	}
	r.Complete = !r.blocked()
	return r
}

func (m Markers) blocked() bool { return len(m.Incomplete)+len(m.Conflict) > 0 }

func (m *Markers) gap(code, id string) {
	if m.Incomplete == nil {
		m.Incomplete = ReasonSet{}
	}
	m.Incomplete[Reason{code, id}] = struct{}{}
}

func (m *Markers) merge(other Markers) {
	for k := range other.Incomplete {
		m.gap(k.Code, k.CauseID)
	}
	if len(other.Conflict) != 0 {
		if m.Conflict == nil {
			m.Conflict = ReasonSet{}
		}
		maps.Copy(m.Conflict, other.Conflict)
	}
}

// A declaration can have a bad reference and still support an independent
// clause. Keep its matched inventory separate from its coverage credit.
type scope struct {
	*Result
	view     *Projection
	claims   map[string]Markers
	positive map[string]*Declaration
}

func (r *Result) project(path string) *Projection {
	p := &Projection{Accounts: map[string]Accounting{}, Clauses: map[string]*Conclusion{}}
	if repodoc.ValidatePath(path) != nil {
		p.gap("invalid_path", path)
		return p
	}
	if len(r.Archive.Order) == 0 {
		p.gap("unmapped", r.Archive.Index.Path)
		for _, f := range r.Archive.Findings {
			p.merge(f.Markers)
		}
		return p
	}
	s := scope{r, p, map[string]Markers{}, map[string]*Declaration{}}
	for _, f := range r.Report.Findings {
		key := f.ClaimID
		if f.Field == "status" {
			// A status finding belongs to the record, even for an empty inventory.
			key = f.RecordID
		}
		if key != "" {
			m := s.claims[key]
			m.merge(f.Markers)
			s.claims[key] = m
		}
	}
	for _, id := range r.Archive.Order {
		s.account(id, path)
	}
	dangling := s.dependencies()
	s.incoming(dangling)
	p.resolve()
	p.Complete = !p.blocked()
	return p
}

// A present declaration needs current approval before candidate prose can
// retire its effects. Legacy sources without a sidecar retain the status test.
func (s scope) inactive(id string) bool {
	r := s.Archive.Records[id]
	return r != nil && (r.Sidecar.State == Absent || s.Authority[id].Manual) &&
		(r.Status == decisionrecord.StatusProposed || r.Status == decisionrecord.StatusRejected)
}

func (s scope) account(id, path string) {
	r, a, p := s.Archive.Records[id], s.Authority[id], s.view
	var match PathMatch
	if r.Declaration != nil {
		var err error
		match, err = r.Declaration.Match(path)
		if err != nil {
			p.gap("invalid_glob", id)
		}
	}
	if match.InScope {
		s.positive[id] = r.Declaration
	}
	basis := Unmapped
	if a.Manual && s.Report.RecordValid[id] {
		if match.InScope {
			basis = Positive
		} else if match.Excluded {
			basis = Residual
		}
	}
	p.Accounts[id] = basis
	if basis == Unmapped {
		p.gap("unmapped", id)
		p.merge(a.Markers)
		if r.Source.State != Available {
			p.merge(fileFinding(id, "source", r.Source).Markers)
		}
		if r.Sidecar.State != Available {
			p.merge(fileFinding(id, "declaration", r.Sidecar).Markers)
		}
		if !s.Report.RecordValid[id] {
			p.gap("invalid_record", id)
		}
	}
	for _, key := range match.Clauses {
		c := &Conclusion{Citation: r.Selectors[key].Citation, State: Governing}
		p.Clauses[key] = c
		if s.inactive(id) {
			c.State = Inactive
			continue
		}
		c.merge(a.Markers)
		c.merge(s.claims[key])
		c.merge(s.claims[id])
		if r.Status != decisionrecord.StatusAccepted {
			c.gap("status_uncertain", id)
		}
	}
}

// Deviations accompany the named clauses. Even a closed owner issue supplies
// no evidence of a check at this revision (#6344).
func (s scope) deviations(d *Declaration) {
	for _, v := range d.Deviations {
		if s.Report.Invalid[v.ID] {
			continue
		}
		row := Departure{ID: v.ID, OwnerIssue: v.OwnerIssue, ClosureCheck: v.ClosureCheck, ArtifactRevision: s.ArtifactRevision}
		if row.ArtifactRevision == "" {
			row.Resolution.gap("missing_artifact_revision", v.ID)
		}
		row.Resolution.gap("missing_check", v.ID)
		for _, id := range slices.Compact(slices.Sorted(slices.Values(v.Affected))) {
			if c := s.view.Clauses[id]; c != nil {
				c.Deviations = append(c.Deviations, row)
			}
		}
	}
}
