package adrclause

import (
	"maps"
	"reflect"
	"slices"
	"unicode"

	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// All interpretations are independent, synthetic observations from the
// sealed provider. None of these facts asserts authority or applicability.
type rulingLocation struct {
	Repo                   Repository
	Issue, Revision, Event string
	Block                  rulingPassage
}

type scopeFact struct {
	Passage rulingPassage
	Kind    string // "issue" or "paths"
	Globs   []string
}

func (s scopeFact) equal(other scopeFact) bool {
	return s.Passage == other.Passage && s.Kind == other.Kind &&
		slices.Equal(slices.Sorted(slices.Values(s.Globs)), slices.Sorted(slices.Values(other.Globs)))
}

// Alternatives names the mutually exclusive choices for one question.
type rulingAnswer struct {
	Question     string
	Alternatives []string
	Answer       string
}

type claimFact struct {
	Placement rulingLocation
	Passage   rulingPassage
	// If a claim shares the block scope, cite that same explicit passage.
	BlockScope, Scope scopeFact
	Meaning           rulingAnswer
}

type clauseFact struct {
	Citation Citation
	Meaning  rulingAnswer
}

// A separate condition or exception has its own citation and interpretation.
// Passage offsets here are relative to the start of the cited quotation.
type restrictionFact struct {
	Citation Citation
	Scope    scopeFact
}

// Required identifies all relevant clause IDs independently of the supplied
// readings. A non-nil empty list explicitly attests no ADR answer on this path.
type questionEvidence struct {
	Placement             rulingLocation
	Claim                 rulingPassage
	Path, ArchiveRevision string
	Question              string
	Alternatives          []string
	Complete              bool
	Required              []string
	Clauses               []clauseFact
	Restrictions          []restrictionFact
}

type boundClaim struct {
	claimFact
	Path    string
	InScope bool
	Markers
}

// The caller binds the target issue. A false match without a reason is
// a proven miss. Validate the entire disjunction before matching one path.
func matchRulingScope(outer rulingPassage, path string, s scopeFact) (bool, string) {
	switch {
	case repodoc.ValidatePath(path) != nil:
		return false, "invalid_path"
	case s.Kind == "":
		return false, "missing_scope"
	case !exactPassage(outer, s.Passage) || !validText(s.Passage.Quote):
		return false, "scope_passage"
	case s.Kind == "issue":
		if len(s.Globs) != 0 {
			return false, "ambiguous_scope"
		}
		return true, ""
	case s.Kind != "paths":
		return false, "unsupported_scope"
	case len(s.Globs) == 0:
		return false, "empty_scope"
	case validateGlobs("ruling", s.Globs) != nil:
		return false, "invalid_scope_glob"
	}
	return matchRulingPaths(spec.Predicate{Paths: s.Globs}, path)
}

func matchRulingPaths(p spec.Predicate, path string) (bool, string) {
	ok, err := p.Match(spec.Change{Paths: []string{path}})
	if err != nil {
		return false, "scope_match"
	}
	return ok, ""
}

// Require substantive text in the exact passage. Markdown punctuation
// left around a masked quotation or code span cannot supply a claim.
func (b rulingBlock) visible(p rulingPassage) bool {
	for i, r := range b.prose {
		if i+b.Start >= p.Start && i+b.Start < p.End && (unicode.IsLetter(r) || unicode.IsNumber(r)) {
			return true
		}
	}
	return false
}

func bindRulingClaim(pin pinnedPlacement, issue, path string, f claimFact) boundClaim {
	b := boundClaim{claimFact: f, Path: path}
	block := pin.Block
	key := rulingLocation{pin.Repo, pin.Issue, pin.Revision, pin.Event.ID, block.rulingPassage}
	switch {
	case issue != pin.Issue:
		return b
	case f.Placement != key:
		b.gap("claim_placement", block.Decision)
	case !exactPassage(block.rulingPassage, f.Passage) || !block.visible(f.Passage):
		b.gap("claim_passage", block.Decision)
	default:
		blockOK, blockGap := matchRulingScope(block.rulingPassage, path, f.BlockScope)
		claimOK, claimGap := matchRulingScope(block.rulingPassage, path, f.Scope)
		for _, reason := range []string{blockGap, claimGap} {
			if reason != "" {
				b.gap(reason, block.Decision)
			}
		}
		if !b.blocked() && (!block.visible(f.BlockScope.Passage) || !block.visible(f.Scope.Passage)) {
			b.gap("opaque_scope", block.Decision)
		}
		if !b.blocked() && f.BlockScope.Passage == f.Scope.Passage && !f.BlockScope.equal(f.Scope) {
			b.gap("ambiguous_scope", block.Decision)
		}
		b.InScope = blockOK && claimOK && !b.blocked()
	}
	return b
}

// Match every field, including the full heading ancestry and source span.
func matchRulingCitation(c *Citation, fact Citation) bool {
	return reflect.DeepEqual(c, &fact)
}

type rulingLimits struct {
	Allowed   bool
	Citations []Citation
	readings  []restrictionFact
	Markers
}

// Use the same on-path qualifier dependencies for a grant and for a rule
// answering a question. Amendments and incorporations are already settled
// by the projection and do not themselves express scope restrictions.
func checkRulingRestrictions(r Result, path, id string, facts []restrictionFact) rulingLimits {
	view := r.Paths[path]
	out := rulingLimits{Allowed: true}
	for _, dep := range view.Clauses[id].Dependencies {
		d, ok := r.Report.Clauses[dep]
		if !ok {
			out.gap("missing_dependency", dep)
			continue
		}
		if !slices.Contains(d.Qualifies, id) {
			continue
		}
		c := view.Clauses[dep]
		if c == nil || c.State != Governing || c.Citation == nil {
			out.gap("restriction_unavailable", dep)
			continue
		}
		cite := *c.Citation
		out.Citations = append(out.Citations, cite)
		outer := rulingPassage{0, len(cite.Quote), cite.Span, cite.Quote}
		var found *scopeFact
		for _, f := range facts {
			if f.Citation.ClauseID != dep {
				continue
			}
			if !matchRulingCitation(c.Citation, f.Citation) {
				out.gap("restriction_citation", dep)
				continue
			}
			if found != nil && !found.equal(f.Scope) {
				out.gap("ambiguous_restriction", dep)
			}
			found = &f.Scope
			out.readings = append(out.readings, f)
			match, gap := matchRulingScope(outer, path, f.Scope)
			switch {
			case gap != "":
				out.gap(gap, dep)
			case d.Kind == "condition" && !match:
				out.Allowed = false
			case d.Kind == "exception" && match:
				out.Allowed = false
			}
		}
		if found == nil {
			out.gap("missing_restriction", dep)
		}
	}
	out.Allowed = out.Allowed && !out.blocked()
	return out
}

// Winner is set only for a single settled ADR answer. Keep every supported
// answer and its citations even beside an independent gap or disagreement.
type rulingComparison struct {
	Answers   map[string]string // clause ID -> eligible answer
	exact     map[string]string // exact readings, independent of qualifier evidence
	Citations []Citation
	readings  []restrictionFact
	Winner    string
	Markers
}

func (q questionEvidence) supports(a rulingAnswer) bool {
	return a.Question == q.Question && slices.Contains(q.Alternatives, a.Answer) &&
		slices.Equal(slices.Sorted(slices.Values(a.Alternatives)), slices.Sorted(slices.Values(q.Alternatives)))
}

func (q questionEvidence) binding(b boundClaim, revision string) string {
	switch {
	case !q.Complete || q.Required == nil:
		return "missing_comparison"
	case q.Placement != b.Placement || q.Claim != b.Passage || q.Path != b.Path:
		return "comparison_binding"
	case !validText(revision) || q.ArchiveRevision != revision:
		return "comparison_revision"
	}
	if gap := questionGap(q.Question, q.Alternatives); gap != "" {
		return gap
	}
	if !q.supports(b.Meaning) {
		return "claim_meaning"
	}
	return ""
}

func questionGap(question string, alternatives []string) string {
	if !validText(question) || len(alternatives) < 2 {
		return "invalid_question"
	}
	seen := map[string]bool{}
	for _, a := range alternatives {
		if !validText(a) || seen[a] {
			return "invalid_alternatives"
		}
		seen[a] = true
	}
	return ""
}

func compareRulingAnswers(b boundClaim, q questionEvidence, r Result) rulingComparison {
	out := collectRulingAnswers(b, q, r)
	out.decide(b.Meaning.Question, b.Meaning.Answer)
	return out
}

// Collect evidence without deriving opposition until all deliveries for
// this question have been reconciled. A restriction miss is evidence too.
func collectRulingAnswers(b boundClaim, q questionEvidence, r Result) rulingComparison {
	var out rulingComparison
	out.merge(b.Markers)
	if !b.InScope {
		return out
	}
	if reason := q.binding(b, r.Archive.Revision); reason != "" {
		out.gap(reason, b.Placement.Event)
		return out
	}
	view := r.Paths[b.Path]
	if view == nil {
		out.gap("missing_projection", b.Path)
		return out
	}
	byID := map[string][]clauseFact{}
	for _, id := range q.Required {
		byID[id] = nil
	}
	for _, f := range q.Clauses {
		id := f.Citation.ClauseID
		if _, ok := byID[id]; !ok {
			out.gap("unexpected_comparison", id)
			continue
		}
		byID[id] = append(byID[id], f)
	}
	out.Answers = map[string]string{}
	out.exact = map[string]string{}
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		if view.Accounts[clauseOwner(id)] == Residual {
			continue
		}
		c := view.Clauses[id]
		switch {
		case c == nil:
			out.gap("missing_clause", id)
		case c.State == Inactive || c.State == Displaced:
			continue
		case c.State != Governing:
			out.merge(c.Markers)
			out.gap("withheld_clause", id)
		default:
			// Exact restriction readings stand independently of the answer.
			limits := checkRulingRestrictions(r, b.Path, id, q.Restrictions)
			out.readings = append(out.readings, limits.readings...)
			answer, gaps := q.clauseAnswer(id, c.Citation, byID[id])
			out.merge(gaps)
			// Only an exact, supported reading establishes a source. A bad
			// twin leaves a local gap without erasing that reading.
			if answer == "" {
				continue
			}
			out.merge(limits.Markers)
			out.Citations = append(out.Citations, *c.Citation)
			out.Citations = append(out.Citations, limits.Citations...)
			out.exact[id] = answer
			if _, disputed := gaps.Incomplete[Reason{"ambiguous_answer", id}]; disputed || !limits.Allowed {
				continue
			}
			out.Answers[id] = answer
		}
	}
	return out
}

func (out *rulingComparison) decide(question, claim string) {
	distinct := map[string]bool{}
	for id, answer := range out.Answers {
		distinct[answer] = true
		if answer != claim {
			out.merge(Markers{Conflict: ReasonSet{{"ruling_opposition", id}: {}}})
		}
	}
	if len(distinct) > 1 {
		out.merge(Markers{Conflict: ReasonSet{{"adr_disagreement", question}: {}}})
	} else if len(out.Incomplete) == 0 {
		for answer := range distinct {
			out.Winner = answer
		}
	}
}

func (q questionEvidence) clauseAnswer(id string, c *Citation, facts []clauseFact) (string, Markers) {
	var gaps Markers
	var answer string
	if len(facts) == 0 {
		gaps.gap("missing_answer", id)
	}
	for _, f := range facts {
		switch {
		case !matchRulingCitation(c, f.Citation):
			gaps.gap("comparison_citation", id)
		case !q.supports(f.Meaning):
			gaps.gap("clause_meaning", id)
		case answer != "" && answer != f.Meaning.Answer:
			gaps.gap("ambiguous_answer", id)
		default:
			answer = f.Meaning.Answer
		}
	}
	return answer, gaps
}
