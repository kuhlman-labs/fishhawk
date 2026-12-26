package adrclause

import (
	"context"
	"slices"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

// RulingRequest selects decisions on one issue by its exact URL.
type RulingRequest struct {
	Issue     string
	Decisions []string
}

// requested reports whether Check should examine issue-body evidence.
// With no selectors even a fully populated inventory stays unused.
func (req *RulingRequest) requested() bool {
	return req != nil && len(req.Decisions) != 0
}

// Query separates the archive commit from the evaluated artifact and the
// independent repository identity and evidence snapshot.
type Query struct {
	Index            repodoc.Request
	Repository       Repository
	Snapshot         time.Time
	Paths            []string
	ArtifactRevision string
	Rulings          *RulingRequest
}

// Result keeps the evidence and structural findings even for withheld claims.
type Result struct {
	Archive          Archive
	Report           Report
	Authority        map[string]Authority
	ArtifactRevision string
	Paths            map[string]*Projection
	Rulings          []Ruling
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
	report := Validate(a)
	authority, snapshot, gaps := verifySnapshot(ctx, q.Repository, q.Snapshot, provider, a, productionLimits())
	r := Result{
		Archive: a, Report: report, Authority: authority,
		ArtifactRevision: q.ArtifactRevision, Paths: map[string]*Projection{},
	}
	checks := indexChecks(snapshot.Checks, authority, q.Snapshot, r.ArtifactRevision)
	if len(q.Paths) == 0 {
		r.gap("empty_query", "")
	}
	for _, path := range slices.Compact(slices.Sorted(slices.Values(q.Paths))) {
		p := r.project(path, checks)
		r.Paths[path] = p
		r.merge(p.Markers)
	}
	r.Complete = !r.blocked()
	// Ruling markers are local to the requested view. Resolve against
	// settled rules without changing their coverage or completeness.
	if req := q.Rulings; req.requested() {
		r.Rulings = projectRulings(snapshot.rulingInputFor(req.Issue, gaps), req.Decisions, r)
	}
	return r
}

func (m Markers) blocked() bool { return len(m.Incomplete)+len(m.Conflict) > 0 }

// A declaration can have a bad reference and still support an independent
// clause. Keep its matched inventory separate from its coverage credit.
type scope struct {
	*Result
	view     *Projection
	checks   checkIndex
	claims   map[string]Markers
	positive map[string]*Declaration
	uses     map[string][]string // incorporated clause or change source -> on-path consumers
}

func (r *Result) project(path string, checks *checkIndex) *Projection {
	p := &Projection{Accounts: map[string]Accounting{}, Clauses: map[string]*Conclusion{}}
	if repodoc.ValidatePath(path) != nil {
		p.gap("invalid_path", path)
		return p
	}
	// A cancelled enumeration retains complete pairs. Their evidence is
	// still useful, but cannot account for the unknown suffix.
	for _, f := range r.Archive.Findings {
		p.gap("unmapped", r.Archive.Index.Path)
		p.merge(f.Markers)
	}
	s := scope{Result: r, view: p, claims: map[string]Markers{}, positive: map[string]*Declaration{}}
	if checks != nil {
		s.checks = *checks
	}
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

// Absence can also mean inaccessible. Only gaps about the missing bytes
// themselves are compatible with a corroborated inactive legacy source.
// unknown_declaration means the member's source region already matched.
func (s scope) inactive(id string) bool {
	r := s.Archive.Records[id]
	if r == nil || (r.Status != decisionrecord.StatusProposed && r.Status != decisionrecord.StatusRejected) {
		return false
	}
	a := s.Authority[id]
	if r.Sidecar.State != Absent {
		return a.Manual
	}
	for reason := range a.Incomplete {
		if reason.Code != "missing_exact" && reason.Code != "unknown_declaration" {
			return false
		}
	}
	return len(a.Conflict) == 0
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
		c.merge(s.claims[key])
		if s.inactive(id) {
			c.State = Inactive
			continue
		}
		c.merge(a.Markers)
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
		row := s.checks.departure(v, s.ArtifactRevision)
		for _, id := range slices.Compact(slices.Sorted(slices.Values(v.Affected))) {
			if c := s.view.Clauses[id]; c != nil {
				c.Deviations = append(c.Deviations, row)
			}
		}
	}
}
