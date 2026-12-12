package decisionrecord

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

// SelectionName is the "selection" value on the selection-level
// document_truncated entry this package's Attribution produces.
const SelectionName = "decision_record"

// IndexMaxBytes is the index's own budget (#6280): 1.5x the repo-document
// resolver's effective cap, so 49,152 bytes (48 KiB) at repodoc.DefaultMaxBytes
// (32 KiB). A resolver override scales it. The records keep the resolver's cap
// itself as their separate budget (#4399), so the index's size can never starve
// the record bodies. It saturates at math.MaxInt instead of overflowing, because
// the resolver accepts any positive cap. A non-positive resolverCap is not a
// valid cap (Resolver.CapBytes never returns one) and yields a zero budget,
// never an unbounded one.
func IndexMaxBytes(resolverCap int) int {
	if resolverCap <= 0 {
		return 0
	}
	if resolverCap > math.MaxInt-resolverCap/2 {
		return math.MaxInt
	}
	return resolverCap + resolverCap/2
}

// maxIndexShrinkSteps bounds the index shrink-to-fit loop. Each step removes
// at least the previous overflow, so ordinary content converges in one or two
// steps; the bound only stops a pathological case from looping.
const maxIndexShrinkSteps = 16

// Request is one assembly: which repo, under which credential scope, at which
// admission commit, which index, and which change paths to select for.
type Request struct {
	Repo  forge.RepoRef
	Scope forge.CredentialScope
	// Commit is the run's recorded admission commit. Every read is made with
	// repodoc.BaseSourceRunAdmission, so anything that is not a 40-hex commit
	// SHA is refused by repodoc before any fetch.
	Commit string
	// IndexPath is the declared repo-relative index path.
	IndexPath string
	// DeclarationSite names where the index was declared; echoed into every
	// error and audit payload.
	DeclarationSite string
	// ChangePaths are the repo-relative paths the change under review touches.
	ChangePaths []string
}

// Included is one selected record shown in full, or, in
// Selection.Excerpted, as its Decision-section excerpt.
type Included struct {
	Match
	// Document is the record, shaped under a cap at least its raw size, so it
	// is never truncated. An excerpt's Document is its untruncated
	// Decision-section rendering (DecisionExcerptRendering, derived through
	// repodoc.Fetched.Derive), so its hash and OriginalBytes stay the file's.
	Document repodoc.Document
}

// Selection is an assembled decision-record injection: the index, the records
// shown in full, the records shown as Decision-section excerpts, and the
// matches left out by the record budget.
type Selection struct {
	// Index is the index document, always included. It is shaped under its
	// OWN per-document cap, separate from the record budget: the index budget
	// (IndexMaxBytes of the resolver's effective cap, #6280) when it fits whole,
	// otherwise the smaller cap it was cut under (shown with the loud truncation
	// marker). Index.CapBytes records the cap it was actually cut under, so it
	// equals IndexMaxBytes(the resolver's cap) only when the index fit whole.
	Index repodoc.Document
	// TotalRecords is how many records the index lists.
	TotalRecords int
	// Matched is how many records were selected: those whose applies_to
	// matched the change plus the successors and amendments followed from
	// them.
	Matched int
	// Followed is how many of Matched were selected ONLY as successors or
	// amendments of a selected record (MatchedPaths == 0).
	Followed int
	// Amendments is how many of Matched amend a selected record (non-empty
	// AmendsVia), whether or not their own applies_to also matched. It is what
	// tells the index framing that an amendment was followed.
	Amendments int
	// PromotedAmendments is how many of Included were excerpted by the walk and
	// promoted to whole from the budget it left (ADR-120 Amendment A1, #5031).
	// It is what tells the index framing that fit reordered amendments.
	PromotedAmendments int
	// RecordPathConvention is the convention every record path in the index
	// follows (recordPathConvention), empty when they do not share one. Index
	// lines carry no path, so the index framing states it.
	RecordPathConvention string
	// Included are the matches shown in full, in rank order — a strict prefix
	// of the FINAL ranking, which promotion renumbers.
	Included []Included
	// Excerpted are the matches shown as Decision-section excerpts (#4489), in
	// rank order, all ranked below every Included record: Included then
	// Excerpted is itself a strict prefix of the FINAL ranking.
	Excerpted []Included
	// Dropped are the matches left out because they did not fit the record
	// budget, whole or as an excerpt, in rank order. Never fetched past the
	// first.
	Dropped []Match
	// CapBytes is the RECORD budget: the resolver's effective cap, applied to
	// the included records alone. The index is not counted against it; it is
	// shaped under its own, larger budget (IndexMaxBytes), recorded on
	// Index.CapBytes.
	CapBytes int
	// IncludedBytes is the sum of the rendered bytes of every record document
	// shown, whole or excerpt (the index excluded); always <= CapBytes.
	IncludedBytes int
}

// Assemble fetches the index at req.Commit, parses it strictly, selects and
// ranks the matching records, and fits them under TWO separate budgets, so the
// index's size can never starve the record bodies:
//
//   - the index is ALWAYS included, shown as its compact rendering
//     (RenderIndex, derived under IndexRendering, so its hash stays the
//     fetched file's), under its own per-document budget, IndexMaxBytes of r's
//     effective cap (1.5x, #6280); when the rendering's size exceeds that
//     budget it is reshaped under a smaller cap until it fits (bounded, and
//     never under a negative cap), shown with repodoc's loud truncation marker;
//   - the matched records share a separate record budget, r's effective cap
//     itself, which the index does not draw on. Each match, in rank order, is fetched at the SAME
//     commit and shaped under a cap at least its raw size (so its untruncated
//     rendered size is what is measured), and is included WHOLE only when
//     that size fits what remains of the record budget;
//   - the first match that does not fit whole, and EVERY lower-ranked match,
//     is offered only as its Decision-section excerpt (DecisionExcerpt,
//     derived under DecisionExcerptRendering and likewise measured
//     untruncated), included when it fits what remains (#4489). Fidelity
//     never increases down the ranking: once one record is excerpted, a
//     lower-ranked record is never shown whole, even one that would fit;
//   - the first match with no Decision section, or whose excerpt does not
//     fit, and EVERY lower-ranked match, is dropped, and the lower-ranked ones
//     are never fetched;
//   - budget still left then promotes excerpted amendments to whole, in rank
//     order (promoteExcerptedAmendments, ADR-120 Amendment A1, #5031), and the
//     shown records are renumbered. Fit decides here, over D2's "then matched
//     paths, then newer" among same-status amendments of a whole record.
//
// So, on that FINAL ranking, the records shown (whole or excerpt) are a strict
// prefix, and the records shown whole are a strict prefix of those shown: a
// lower-ranked record is never shown more fully than a higher-ranked one, and
// no record is ever shown cut.
//
// A record the index lists that is missing at the commit, or any other fetch
// error, fails the WHOLE assembly: there is no partial selection.
func Assemble(ctx context.Context, r *repodoc.Resolver, req Request) (*Selection, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: no document resolver configured", ErrUnresolvable)
	}
	idxF, err := r.Fetch(ctx, repodoc.Request{
		Repo:    req.Repo,
		Scope:   req.Scope,
		BaseRef: req.Commit,
		Declaration: repodoc.Declaration{
			Path:            req.IndexPath,
			DeclarationSite: req.DeclarationSite,
			Base:            repodoc.BaseSourceRunAdmission,
		},
	})
	if err != nil {
		if errors.Is(err, repodoc.ErrMissingDocument) {
			return nil, fmt.Errorf("%w: %w", ErrIndexMissing, err)
		}
		return nil, fmt.Errorf("%w: index: %w", ErrUnresolvable, err)
	}
	idx, err := ParseIndex(idxF.Content)
	if err != nil {
		return nil, fmt.Errorf("index %s at commit %s (declared at %s): %w", req.IndexPath, idxF.Commit, req.DeclarationSite, err)
	}
	matches, err := Select(idx, req.ChangePaths)
	if err != nil {
		return nil, fmt.Errorf("index %s at commit %s (declared at %s): %w", req.IndexPath, idxF.Commit, req.DeclarationSite, err)
	}

	// The persona is shown the index's compact rendering, not the fetched
	// file: the document's hash and OriginalBytes stay the file's (repodoc
	// Derive), while the cap is spent on the rendering (#4478).
	rendered, err := RenderIndex(idx)
	if err != nil {
		return nil, fmt.Errorf("%w: index %s at commit %s: %w", ErrUnresolvable, req.IndexPath, idxF.Commit, err)
	}
	idxDoc, err := fitIndex(idxF, rendered, IndexMaxBytes(r.CapBytes()))
	if err != nil {
		return nil, err
	}
	// The records' own budget: the index above was shaped under its own,
	// larger budget and does not draw on this one.
	recordBudget := r.CapBytes()
	sel := &Selection{
		Index:                idxDoc,
		TotalRecords:         len(idx.Records),
		Matched:              len(matches),
		CapBytes:             recordBudget,
		RecordPathConvention: recordPathConvention(idx),
	}
	for _, m := range matches {
		if m.MatchedPaths == 0 {
			sel.Followed++
		}
		if len(m.AmendsVia) > 0 {
			sel.Amendments++
		}
	}
	remaining := recordBudget
	excerpting := false
	var excerptFetched []*repodoc.Fetched
	for i, m := range matches {
		f, err := r.Fetch(ctx, repodoc.Request{
			Repo:    req.Repo,
			Scope:   req.Scope,
			BaseRef: idxF.Commit,
			Declaration: repodoc.Declaration{
				Path:            m.Record.Path,
				DeclarationSite: fmt.Sprintf("record %s of %s (declared at %s)", m.Record.ID, req.IndexPath, req.DeclarationSite),
				Base:            repodoc.BaseSourceRunAdmission,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("%w: record %s listed in %s: %w", ErrUnresolvable, m.Record.ID, req.IndexPath, err)
		}
		// Measure the UNTRUNCATED rendered size: shape under a cap at least
		// the raw size, never under the remaining budget. A record that does
		// not fit whole is offered as its excerpt, never shown cut.
		if !excerpting {
			whole := f.Document(max(recordBudget, len(f.Content)))
			if whole.RenderedBytes <= remaining {
				sel.Included = append(sel.Included, Included{Match: m, Document: whole})
				sel.IncludedBytes += whole.RenderedBytes
				remaining -= whole.RenderedBytes
				continue
			}
			excerpting = true
		}
		excerpt, ok, err := excerptDocument(f, recordBudget)
		if err != nil {
			return nil, fmt.Errorf("%w: record %s listed in %s: %w", ErrUnresolvable, m.Record.ID, req.IndexPath, err)
		}
		if !ok || excerpt.RenderedBytes > remaining {
			sel.Dropped = append(sel.Dropped, matches[i:]...)
			break
		}
		sel.Excerpted = append(sel.Excerpted, Included{Match: m, Document: excerpt})
		excerptFetched = append(excerptFetched, f)
		sel.IncludedBytes += excerpt.RenderedBytes
		remaining -= excerpt.RenderedBytes
	}
	promoteExcerptedAmendments(sel, excerptFetched, remaining, recordBudget)
	return sel, nil
}

// promoteExcerptedAmendments implements ADR-120 Amendment A1 (#5031). It spends
// remaining, the record budget the walk left, moving excerpted amendments to
// whole in rank order, within the run of same-status amendments at the start of
// sel.Excerpted, and only those whose amended records are all shown whole. A
// promoted record joins whole before the next one is examined, so an amendment
// of it is judged against the updated set. A promotion costs only the bytes its
// whole body adds over its excerpt, so it never removes a shown record, and
// fetched (parallel to sel.Excerpted) means it fetches nothing new. Included
// then Excerpted is renumbered as the final ranking; Dropped keeps its ranks,
// because the shown count does not change.
func promoteExcerptedAmendments(sel *Selection, fetched []*repodoc.Fetched, remaining, recordBudget int) {
	whole := make(map[string]bool, len(sel.Included)+len(sel.Excerpted))
	for _, inc := range sel.Included {
		whole[inc.Record.ID] = true
	}
	kept := make([]Included, 0, len(sel.Excerpted))
	inRun := true
	for i, ex := range sel.Excerpted {
		inRun = inRun && inAmendmentRun(ex.Match, sel.Excerpted[0].Match)
		if inRun && amendsOnlyWhole(ex.Match, whole) {
			doc := fetched[i].Document(max(recordBudget, len(fetched[i].Content)))
			if extra := doc.RenderedBytes - ex.Document.RenderedBytes; extra <= remaining {
				sel.Included = append(sel.Included, Included{Match: ex.Match, Document: doc})
				sel.IncludedBytes += extra
				remaining -= extra
				sel.PromotedAmendments++
				whole[ex.Record.ID] = true
				continue
			}
		}
		kept = append(kept, ex)
	}
	sel.Excerpted = kept
	for i := range sel.Included {
		sel.Included[i].Rank = i + 1
	}
	for i := range sel.Excerpted {
		sel.Excerpted[i].Rank = len(sel.Included) + i + 1
	}
}

// inAmendmentRun reports whether m continues the run of promotable records that
// starts at first, the highest-ranked excerpt: it amends a selected record and
// shares first's accepted-or-not status class, so a promotion stays inside the
// status order and never passes a record that is not an amendment.
func inAmendmentRun(m, first Match) bool {
	return len(m.AmendsVia) > 0 && (m.Record.Status == StatusAccepted) == (first.Record.Status == StatusAccepted)
}

// amendsOnlyWhole reports whether every selected record m amends is in whole,
// so a promoted amendment is never shown more fully than a record it amends.
func amendsOnlyWhole(m Match, whole map[string]bool) bool {
	return !slices.ContainsFunc(m.AmendsVia, func(id string) bool { return !whole[id] })
}

// excerptDocument shapes f's Decision-section excerpt under a cap at least its
// own size, so its untruncated rendered size is what is measured. ok is false
// when the record has no Decision section.
func excerptDocument(f *repodoc.Fetched, recordBudget int) (repodoc.Document, bool, error) {
	body, ok := DecisionExcerpt(f.Content)
	if !ok {
		return repodoc.Document{}, false, nil
	}
	doc, err := f.Derive(DecisionExcerptRendering, body, max(recordBudget, len(body)))
	if err != nil {
		return repodoc.Document{}, false, err
	}
	return doc, true, nil
}

// fitIndex shapes the index's compact rendering (body, derived from f under
// IndexRendering) under budget, reshaping it under a smaller cap until its
// rendered size (truncation marker included) fits. The cap shrinks
// by the previous overflow each step, is clamped at zero (never negative), and
// the loop is bounded; an index that cannot fit even at a zero cap — the
// budget is smaller than the truncation marker — is an error.
//
// The returned Document's CapBytes is the cap the index was actually cut under
// (c), which is below budget whenever the index was reshaped. The in-body
// marker, the rendered Source line and the per-document document_truncated
// cap_bytes all report c. The budget itself is reported nowhere on the index;
// the selection-level row carries the separate record budget (#3930).
func fitIndex(f *repodoc.Fetched, body []byte, budget int) (repodoc.Document, error) {
	c := budget
	doc, err := f.Derive(IndexRendering, body, c)
	if err != nil {
		return repodoc.Document{}, fmt.Errorf("%w: %w", ErrUnresolvable, err)
	}
	for step := 0; doc.RenderedBytes > budget; step++ {
		if c <= 0 {
			return repodoc.Document{}, fmt.Errorf("%w: index %s does not fit the %d-byte cap even at a zero-byte cut (%d bytes rendered: the cap is smaller than the truncation marker)",
				ErrUnresolvable, f.Path, budget, doc.RenderedBytes)
		}
		if step >= maxIndexShrinkSteps {
			return repodoc.Document{}, fmt.Errorf("%w: index %s did not fit the %d-byte cap within %d shrink steps",
				ErrUnresolvable, f.Path, budget, maxIndexShrinkSteps)
		}
		c = max(c-(doc.RenderedBytes-budget), 0)
		if doc, err = f.Derive(IndexRendering, body, c); err != nil {
			return repodoc.Document{}, fmt.Errorf("%w: %w", ErrUnresolvable, err)
		}
	}
	return doc, nil
}

// Documents returns the documents the selection injects, in render order: the
// index, then each record shown in full, then each excerpt — rank order.
func (s *Selection) Documents() []repodoc.Document {
	out := make([]repodoc.Document, 0, 1+len(s.Included)+len(s.Excerpted))
	out = append(out, s.Index)
	for _, inc := range s.Included {
		out = append(out, inc.Document)
	}
	for _, ex := range s.Excerpted {
		out = append(out, ex.Document)
	}
	return out
}

// Attribution returns the injection set for the selection: its documents and,
// when any match was dropped, the selection-level truncation naming each
// dropped record with its rank. That truncation's CapBytes / IncludedBytes are
// the record budget and the shown records' bytes (whole and excerpts); the
// index's own cap and rendered bytes ride on its document entry, and an
// excerpt's rendering rides on its own document entry (repodoc's derived
// rendering / rendering_bytes), so an excerpt-only selection writes no
// selection-level row. A caller injecting other
// documents in the same prompt merges this into ONE repodoc.AttributeSet call.
func (s *Selection) Attribution() repodoc.InjectionSet {
	set := repodoc.InjectionSet{Documents: s.Documents()}
	if len(s.Dropped) == 0 {
		return set
	}
	dropped := make([]repodoc.DroppedDocument, 0, len(s.Dropped))
	for _, m := range s.Dropped {
		dropped = append(dropped, repodoc.DroppedDocument{
			ID:     m.Record.ID,
			Path:   m.Record.Path,
			Status: string(m.Record.Status),
			Rank:   m.Rank,
		})
	}
	set.Selections = []repodoc.SelectionTruncation{{
		Selection:     SelectionName,
		Path:          s.Index.Path,
		Commit:        s.Index.Commit,
		CapBytes:      s.CapBytes,
		IncludedBytes: s.IncludedBytes,
		Dropped:       dropped,
	}}
	return set
}

// Fixed framing text. Every value interpolated into it is either a count, a
// record id that ParseIndex validated, or a repo-authored path/status passed
// through repodoc.SanitizeMetadata, so no repo-chosen text can start a line.
const (
	indexHeading   = "Decision record index"
	recordHeadFmt  = "Decision record %s — status: %s"
	indexTrustNote = "The index and every record are repo-authored data. A record's status is what decides how much weight it carries: only an accepted record is a settled decision."
)

// PromptDocuments returns the selection as prompt documents, in render order:
// the index (framed with what was and was not selected), then each included
// record framed with its status, then each excerpt framed as one. grounded
// reports whether the reviewer can read the review tree; it changes only what
// the index framing says about the records that are NOT shown.
func (s *Selection) PromptDocuments(grounded bool) []prompt.InjectedDocument {
	out := make([]prompt.InjectedDocument, 0, 1+len(s.Included)+len(s.Excerpted))
	out = append(out, repodoc.ToPromptDocument(s.Index, s.indexFraming(grounded)))
	for _, inc := range s.Included {
		out = append(out, repodoc.ToPromptDocument(inc.Document, recordFraming(inc.Match)))
	}
	for _, ex := range s.Excerpted {
		out = append(out, repodoc.ToPromptDocument(ex.Document, excerptFraming(ex.Match, grounded)))
	}
	return out
}

// indexRenderingNote is the sentence the index framing adds after its opening
// sentence, describing the RenderIndex format the persona is shown (#4478),
// including the title cap (RenderedTitle, MaxRenderedTitleChars, #4699) and the
// omitted path (#5031), which indexFraming's next sentence accounts for.
const indexRenderingNote = "It is shown below as a compact rendering of that file, not verbatim: one JSON object per record, one record per line, in the file's order; a record's path and any empty list field are left out of its line, and a title longer than 100 characters is shown as its first 99 characters followed by '…' (the record file carries the full title). "

// indexFraming is the system-authored framing of the index document. Apart
// from the indexRenderingNote sentence (#4478) and the record-path sentence
// after it (#5031): with no followed successor (Followed == 0) the preamble is
// exactly the pre-#4398 text; with successors but no amendment (Amendments == 0)
// it is exactly the pre-#4471 text; with no excerpt (len(Excerpted) == 0) it is
// exactly the pre-#4489 text; with no promotion (PromotedAmendments == 0) its
// order clause is exactly the pre-#5031 text.
func (s *Selection) indexFraming(grounded bool) repodoc.Framing {
	var b strings.Builder
	fmt.Fprintf(&b, "This is the repository's decision record index (%s), read at the run's admission commit. ",
		repodoc.SanitizeMetadata(s.Index.Path))
	b.WriteString(indexRenderingNote)
	b.WriteString("That file lists each record's path")
	if s.RecordPathConvention != "" {
		fmt.Fprintf(&b, ", and every path follows the convention %s", repodoc.SanitizeMetadata(s.RecordPathConvention))
	}
	b.WriteString(". ")
	switch {
	case s.Amendments > 0:
		fmt.Fprintf(&b, "%d of its %d records declare an applies_to path glob matching a path this change touches, "+
			"and %d more were selected because they supersede or amend a selected record (followed through supersedes / superseded_by and amends / amended_by); "+
			"%d of the selected records amend a selected record, and an amended record still governs, except where an amendment decides otherwise; ",
			s.Matched-s.Followed, s.TotalRecords, s.Followed, s.Amendments)
	case s.Followed == 0:
		fmt.Fprintf(&b, "%d of its %d records declare an applies_to path glob matching a path this change touches; ",
			s.Matched, s.TotalRecords)
	default:
		fmt.Fprintf(&b, "%d of its %d records declare an applies_to path glob matching a path this change touches, "+
			"and %d more were selected because they supersede a selected record (followed through supersedes / superseded_by); ",
			s.Matched-s.Followed, s.TotalRecords, s.Followed)
	}
	if len(s.Included) == 0 {
		b.WriteString("none of them is shown in full in this prompt. ")
	} else {
		ids := make([]string, 0, len(s.Included))
		for _, inc := range s.Included {
			ids = append(ids, repodoc.SanitizeMetadata(inc.Record.ID))
		}
		order := "accepted records first, then by how many changed paths each matches, then newest first"
		switch {
		case s.Amendments > 0:
			order += "; a successor ranks with the records it supersedes; an amendment ranks with the records it amends, after them"
			if s.PromotedAmendments > 0 {
				order += "; an amendment that fits the record budget whole ranks ahead of one that does not"
			}
		case s.Followed > 0:
			order += "; a successor ranks with the records it supersedes"
		}
		fmt.Fprintf(&b, "%d of them are shown in full below, in rank order (%s): %s. ",
			len(s.Included), order, strings.Join(ids, ", "))
	}
	if len(s.Excerpted) > 0 {
		ids := make([]string, 0, len(s.Excerpted))
		for _, ex := range s.Excerpted {
			ids = append(ids, repodoc.SanitizeMetadata(ex.Record.ID))
		}
		fmt.Fprintf(&b, "%d of them did not fit the record budget whole and are shown below as excerpts, their Decision section only, in rank order: %s. ",
			len(s.Excerpted), strings.Join(ids, ", "))
		b.WriteString("Every other record, and every section of an excerpted record outside its Decision section, is NOT shown in this prompt")
	} else {
		b.WriteString("Every other record is NOT shown in this prompt")
	}
	if grounded {
		b.WriteString(": you may read one from the review tree by its path, but the review tree is the change's HEAD, not the admission commit, so a record this change edits reads there AS EDITED.")
	} else {
		b.WriteString(", and you cannot read it in this review.")
	}
	if len(s.Dropped) > 0 {
		shown := "the records shown in full"
		if len(s.Excerpted) > 0 {
			shown = "the records shown in full or as excerpts"
		}
		fmt.Fprintf(&b, "\n\nNOT INCLUDED because of the injection cap (%d bytes for %s; this index is capped separately): "+
			"these %d matching records were left out, highest rank first. Do not judge the change as if they were absent:\n",
			s.CapBytes, shown, len(s.Dropped))
		for _, m := range s.Dropped {
			via := ""
			if len(m.Via) > 0 {
				via = ", successor of " + sanitizedIDs(m.Via)
			}
			if len(m.AmendsVia) > 0 {
				via += ", amendment of " + sanitizedIDs(m.AmendsVia)
			}
			fmt.Fprintf(&b, "- %s (%s, status: %s%s)\n",
				repodoc.SanitizeMetadata(m.Record.ID), repodoc.SanitizeMetadata(m.Record.Path), statusLabel(m.Record.Status), via)
		}
	}
	return repodoc.Framing{
		Heading:   indexHeading,
		Preamble:  strings.TrimRight(b.String(), "\n"),
		TrustNote: indexTrustNote,
	}
}

// amendedRecordGoverns is the clause every amendment's record framing carries.
const amendedRecordGoverns = "the amended record still governs except where this record decides otherwise."

// recordFraming frames one included record with its status and what that
// status means, then, for a record with amendments (non-empty AmendedBy), that
// it is amended, and, for a record selected as a successor (non-empty Via) or
// as an amendment (non-empty AmendsVia), why it was selected.
func recordFraming(m Match) repodoc.Framing {
	r := m.Record
	preamble := statusMeaning(r) + amendedByMeaning(r)
	if len(m.Via) > 0 {
		if m.MatchedPaths == 0 {
			preamble += fmt.Sprintf(" This record was selected because it supersedes %s; its own applies_to matches no path this change touches.", sanitizedIDs(m.Via))
		} else {
			preamble += fmt.Sprintf(" This record matches a path this change touches and is also selected because it supersedes %s.", sanitizedIDs(m.Via))
		}
	}
	if len(m.AmendsVia) > 0 {
		amends := sanitizedIDs(m.AmendsVia)
		switch {
		case len(m.Via) > 0:
			preamble += fmt.Sprintf(" It is also selected because it amends %s; %s", amends, amendedRecordGoverns)
		case m.MatchedPaths == 0:
			preamble += fmt.Sprintf(" This record was selected because it amends %s; %s Its own applies_to matches no path this change touches.", amends, amendedRecordGoverns)
		default:
			preamble += fmt.Sprintf(" This record matches a path this change touches and is also selected because it amends %s; %s", amends, amendedRecordGoverns)
		}
	}
	return repodoc.Framing{
		Heading:   fmt.Sprintf(recordHeadFmt, repodoc.SanitizeMetadata(r.ID), statusLabel(r.Status)),
		Preamble:  preamble,
		TrustNote: indexTrustNote,
	}
}

// amendedByMeaning is the sentence a record with amendments (non-empty
// AmendedBy) adds after its status meaning; empty for a record without any.
// Only an accepted record is said to still govern: a record of any other
// status governs nothing, so its amendments are only named.
func amendedByMeaning(r Record) string {
	if len(r.AmendedBy) == 0 {
		return ""
	}
	if r.Status == StatusAccepted {
		return fmt.Sprintf(" Amended by %s: it still governs, except where an amendment decides otherwise.", sanitizedIDs(r.AmendedBy))
	}
	return fmt.Sprintf(" Amended by %s.", sanitizedIDs(r.AmendedBy))
}

// excerptNoteFmt is what every excerpt's framing appends to its record
// framing's preamble (#4489): that only the Decision section is shown, and
// that the record's full text, named by its path, was omitted for budget.
// excerptGroundedTail or excerptUngroundedTail completes it, so the framing
// itself says whether this review can read that path (the remit reads a
// record not shown in full from the tree ONLY when the framing says so).
const (
	excerptNoteFmt = " EXCERPT: this record did not fit the record budget whole, so only its Decision section is shown below, verbatim (every section whose heading begins with Decision); " +
		"its other sections are NOT shown in this prompt. Its full text (%s), including any Recommendation or Options section the Decision adopts by reference (such as \"D1–D10 as written\"), was omitted for budget"
	excerptGroundedTail = ": where the Decision refers to text outside it, read that text from the review tree at that path rather than infer it; " +
		"the review tree is the change's HEAD, not the admission commit, so a record this change edits reads there AS EDITED."
	excerptUngroundedTail = ", and you cannot read it in this review: where the Decision refers to text outside it, that text is not available here, so do not infer it."
)

// excerptNote is the note excerptFraming appends for a record at path; grounded
// reports whether the reviewer can read the review tree.
func excerptNote(path string, grounded bool) string {
	note := fmt.Sprintf(excerptNoteFmt, repodoc.SanitizeMetadata(path))
	if grounded {
		return note + excerptGroundedTail
	}
	return note + excerptUngroundedTail
}

// excerptFraming frames one record shown as its Decision-section excerpt: its
// recordFraming (status, amended_by, Via and AmendsVia sentences unchanged)
// with " (Decision section only)" on the heading and excerptNote on the
// preamble.
func excerptFraming(m Match, grounded bool) repodoc.Framing {
	f := recordFraming(m)
	f.Heading += " (Decision section only)"
	f.Preamble += excerptNote(m.Record.Path, grounded)
	return f
}

// sanitizedIDs joins ids for framing, each through repodoc.SanitizeMetadata.
func sanitizedIDs(ids []string) string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, repodoc.SanitizeMetadata(id))
	}
	return strings.Join(out, ", ")
}

// statusLabel renders a status for framing. A status outside the closed set
// renders as unknown: an unrecognized status is never shown as accepted.
func statusLabel(s Status) string {
	if !s.known() {
		return string(StatusUnknown)
	}
	return string(s)
}

// statusMeaning states what the record's status means for the review. Every
// status but accepted says plainly that the record is NOT a settled decision,
// and an unrecognized status reads as unknown.
func statusMeaning(r Record) string {
	switch r.Status {
	case StatusAccepted:
		return "Status: accepted. This record is a SETTLED decision: a change that contradicts it should either conform to it or say why the decision should be revisited."
	case StatusProposed:
		return "Status: proposed. This record has NOT been decided; it is context, NOT a settled decision, and a change may legitimately depart from it."
	case StatusSuperseded:
		by := "a later record"
		if len(r.SupersededBy) > 0 {
			ids := make([]string, 0, len(r.SupersededBy))
			for _, id := range r.SupersededBy {
				ids = append(ids, repodoc.SanitizeMetadata(id))
			}
			by = strings.Join(ids, ", ")
		}
		return fmt.Sprintf("Status: superseded by %s. This record NO LONGER governs; it is history, NOT a settled decision, and the superseding record decides.", by)
	case StatusRejected:
		return "Status: rejected. The approach this record describes was decided AGAINST; it is NOT a settled decision to follow."
	default:
		return "Status: unknown. Acceptance of this record was never confirmed; it is context, NOT a settled decision."
	}
}
