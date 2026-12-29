package captainrequest

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Listing and mixed order follow ADR-159 D5. See README.md § Listing.

// The two list state words that are not a State. Any State selects exactly
// that state.
const (
	// ListStateClosed selects every terminal state.
	ListStateClosed = "closed"
	// ListStateAll selects every state.
	ListStateAll = "all"
)

// ListSource is the D5 source kind of a captain request.
const ListSource = "captain_request"

// errListNoVisibility is a List call with no Visible function. Listing never
// assumes visibility: a caller that forgot to pass one lists nothing.
var errListNoVisibility = errors.New("captainrequest: list: no repository visibility function (fail closed)")

// ListParams narrows a List. Account is the tri-state the readers share,
// minus AnyAccount: a nil Account lists only the untenanted requests, and a
// set one lists that account's. List never lists across accounts.
type ListParams struct {
	Account *uuid.UUID
	// Repository, Kind and RaisedBy narrow the candidates; "" matches any.
	Repository string
	Kind       Kind
	RaisedBy   string
	// State is a State, ListStateClosed or ListStateAll. "" selects open,
	// the route's default (D5).
	State string
	// Now is the stale reference instant; the zero value selects the Desk's
	// clock.
	Now time.Time
	// Visible reports whether the caller may see a repository. It is
	// REQUIRED: a nil Visible is refused. An error is returned unchanged
	// (wrapped), so the caller can map it.
	Visible func(ctx context.Context, repository string) (bool, error)
}

// ListResult carries the observation instant and pre-page metadata.
type ListResult struct {
	Items                 []Listed
	AsOf                  time.Time
	ClosedEscalationCount int
	EscalationsTruncated  bool
}

// Listed has exactly one of Request and Escalation set.
type Listed struct {
	Request    *Request
	Escalation *Escalation
	// OpenBlocks counts the run, campaign and request blocks in a known
	// non-terminal state (D5 Order, key 1).
	OpenBlocks int
	// Stale is display only (D4): open and older than Limits.StaleAge.
	Stale bool
}

// Source returns the D5 source kind.
func (l Listed) Source() string {
	if l.Escalation != nil {
		return "crew_escalation"
	}
	return ListSource
}

func (l Listed) timestamp() time.Time {
	if l.Escalation != nil {
		return l.Escalation.SentAt
	}
	return l.Request.RaisedAt
}

// listStateMatches reports whether a folded state passes the list's state
// word. The word was validated by List.
func listStateMatches(word string, s State) bool {
	switch word {
	case ListStateAll:
		return true
	case ListStateClosed:
		return s.Terminal()
	}
	return s == State(word)
}

// validListState reports whether word is a State, ListStateClosed or
// ListStateAll.
func validListState(word string) bool {
	return word == ListStateClosed || word == ListStateAll || State(word).Valid()
}

// List returns matching requests in raised-sequence order followed by
// visible escalation references. It uses one read-only transaction scoped
// to p.Account. SortListed applies the D5 order.
//
//  1. Candidates come from the projection (Store.List) with the account,
//     repository, kind and raiser filters and NO state filter and no limit:
//     the projection is an index, not the authority on state.
//  2. Visibility runs BEFORE anything is counted: Visible is called once per
//     distinct candidate repository, and a denied repository's candidates are
//     dropped, so hidden requests cannot reach the cap (ErrListTooBroad) or
//     the result.
//  3. Each visible repository's chain is folded. A candidate takes its FOLDED
//     request, is re-checked against the raiser filter and the state filter
//     on the folded state, and is dropped when the fold has no such request.
//  4. More than Limits.ListScanMax matching requests is ErrListTooBroad.
//  5. References share visibility decisions and have their own ranked limit.
func (d *Desk) List(ctx context.Context, p ListParams) (ListResult, error) {
	if p.Visible == nil {
		return ListResult{}, errListNoVisibility
	}
	if p.State == "" {
		p.State = string(StateOpen)
	}
	if !validListState(p.State) {
		return ListResult{}, &FieldError{Field: "state", Rule: RuleUnknown}
	}
	if p.Kind != "" && !p.Kind.Valid() {
		return ListResult{}, &FieldError{Field: "kind", Rule: RuleUnknown}
	}
	now := p.Now
	if now.IsZero() {
		now = d.now()
	}
	scanMax := d.limits.ListScanMax
	if scanMax <= 0 {
		scanMax = DefaultLimits().ListScanMax
	}

	visibleToCaller := p.Visible
	decisions := make(map[string]bool)
	p.Visible = func(ctx context.Context, repo string) (bool, error) {
		if allowed, known := decisions[repo]; known {
			return allowed, nil
		}
		allowed, err := visibleToCaller(ctx, repo)
		decisions[repo] = allowed
		return allowed, err
	}

	out := ListResult{AsOf: now}
	err := d.withTenantReadOnly(ctx, p.Account, func(tx pgx.Tx) error {
		rows, err := NewStore(tx).List(ctx, ListFilter{
			Account: p.Account, Repository: p.Repository, Kind: p.Kind, RaisedBy: p.RaisedBy,
		})
		if err != nil {
			return err
		}

		var visible []string
		byRepo := map[string][]Row{}
		for _, row := range rows {
			repo := row.Repository
			ok, err := p.Visible(ctx, repo)
			if err != nil {
				return fmt.Errorf("captainrequest: list: repository visibility: %w", err)
			}
			if !ok {
				continue
			}
			if _, seen := byRepo[repo]; !seen {
				visible = append(visible, repo)
			}
			byRepo[repo] = append(byRepo[repo], row)
		}

		type pending struct {
			req    *Request
			folded *Folded
		}
		var matched []pending
		for _, repo := range visible {
			entries, err := readRepositoryEntries(ctx, tx, p.Account, repo)
			if err != nil {
				return err
			}
			folded, err := fold(entries)
			if err != nil {
				return err
			}
			for _, row := range byRepo[repo] {
				r := folded.Lookup(p.Account, row.ID())
				if r == nil || !listCandidateMatches(r, p) {
					continue
				}
				if len(matched) == scanMax {
					return fmt.Errorf("%w: more than %d requests match", ErrListTooBroad, scanMax)
				}
				matched = append(matched, pending{req: r, folded: folded})
			}
		}
		sort.SliceStable(matched, func(i, j int) bool { return matched[i].req.RaisedSequence < matched[j].req.RaisedSequence })

		out.Items = make([]Listed, 0, len(matched))
		for _, m := range matched {
			n, err := openBlocks(ctx, tx, m.req, m.folded)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, Listed{Request: m.req, OpenBlocks: n, Stale: m.req.Stale(now, d.limits.StaleAge)})
		}

		crew, err := readEscalations(ctx, tx, p, now, d.limits.StaleAge)
		if err != nil {
			return err
		}
		out.ClosedEscalationCount = crew.ClosedEscalationCount
		refs := make([]Listed, len(crew.Items))
		for i := range crew.Items {
			e := &crew.Items[i]
			refs[i] = Listed{Escalation: e, OpenBlocks: e.OpenBlocks}
		}
		limit := d.limits.EscalationListMax
		if limit <= 0 {
			limit = DefaultLimits().EscalationListMax
		}
		if len(refs) > limit {
			SortListed(refs)
			refs = refs[:limit]
			out.EscalationsTruncated = true
		}
		out.Items = append(out.Items, refs...)
		return nil
	})
	if err != nil {
		return ListResult{}, err
	}
	return out, nil
}

// listCandidateMatches re-checks a folded request against the filters the
// projection cannot be trusted for. The raiser is read from the raised entry's
// actor, so a projection row whose raised_by_subject disagrees with its fold
// is dropped. Repository and kind need no re-check: the fold is one
// repository's, and Lookup keys on the row's kind. The state filter is
// applied ONLY here, to the folded state.
func listCandidateMatches(r *Request, p ListParams) bool {
	if p.RaisedBy != "" && r.RaisedBySubject != p.RaisedBy {
		return false
	}
	return listStateMatches(p.State, r.State)
}

// openBlocks counts r's blocks in a known non-terminal state (ADR-159 D5
// Order, key 1). A run or campaign counts when its row, read in the request's
// account AND repository, is in a state runStateTerminal or
// campaignStateTerminal classifies as non-terminal. A request counts when it
// folds open in the same repository's fold. Issue and pull-request blocks
// never count. A reference that is missing, unparseable, in another account
// or repository, or in an unknown state does not count; any other read error
// is returned.
func openBlocks(ctx context.Context, q queryer, r *Request, folded *Folded) (int, error) {
	n := 0
	for _, b := range r.Raised.Blocks {
		var open bool
		var err error
		switch b.Kind {
		case BlockRun:
			open, err = blockStateOpen(ctx, q, runStateSQL, "run", runStateTerminal, r, b.Ref)
		case BlockCampaign:
			open, err = blockStateOpen(ctx, q, campaignStateSQL, "campaign", campaignStateTerminal, r, b.Ref)
		case BlockRequest:
			if id, perr := ParseID(b.Ref); perr == nil {
				ref := folded.Lookup(r.AccountID, id)
				open = ref != nil && ref.Open()
			}
		}
		if err != nil {
			return 0, err
		}
		if open {
			n++
		}
	}
	return n, nil
}

// blockStateOpen reads one run or campaign block's state in the request's
// account and repository and reports whether it is a KNOWN non-terminal
// state. Not found, unparseable and unknown-state are "not open", not errors.
func blockStateOpen(ctx context.Context, q queryer, sql, kind string, terminal func(string) (bool, error), r *Request, ref string) (bool, error) {
	id, err := parseUUIDRef(ref)
	if err != nil {
		return false, nil
	}
	state, err := readState(ctx, q, sql, kind, id, r.AccountID, r.Repository())
	if errors.Is(err, ErrReferenceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	done, err := terminal(state)
	if errors.Is(err, errUnknownEvidence) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !done, nil
}

// SortListed orders by open blocks descending, exact raise or send time,
// source, then request kind and number or numeric crew sequence.
func SortListed(items []Listed) {
	sort.SliceStable(items, func(i, j int) bool { return listedLess(items[i], items[j]) })
}

func listedLess(a, b Listed) bool {
	if a.OpenBlocks != b.OpenBlocks {
		return a.OpenBlocks > b.OpenBlocks
	}
	if at, bt := a.timestamp(), b.timestamp(); !at.Equal(bt) {
		return at.Before(bt)
	}
	if a.Source() != b.Source() {
		return a.Source() < b.Source()
	}
	if a.Escalation != nil {
		return a.Escalation.SentSequence < b.Escalation.SentSequence
	}
	ak, bk := a.Request.Raised.Kind.Word(), b.Request.Raised.Kind.Word()
	if ak != bk {
		return ak < bk
	}
	return a.Request.Raised.Number < b.Request.Raised.Number
}
