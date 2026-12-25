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

// This file holds the listing (ADR-159 D5 "GET /v0/captain-requests: list.
// Filters: state (default open), kind, repository and raiser. Pagination is
// bounded.") and the D5 total order restricted to requests. README.md
// § Listing is the contract.

// The two list state words that are not a State. Any State selects exactly
// that state.
const (
	// ListStateClosed selects every terminal state.
	ListStateClosed = "closed"
	// ListStateAll selects every state.
	ListStateAll = "all"
)

// ListSource is the D5 "source kind" every listed request carries. The order
// key is total over requests and crew-escalation references; #5937 merges
// escalation references under their own source kind.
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

// Listed is one listed request: the CHAIN fold's request plus the two
// display values the listing derives.
type Listed struct {
	Request *Request
	// OpenBlocks counts the run, campaign and request blocks in a known
	// non-terminal state (D5 Order, key 1).
	OpenBlocks int
	// Stale is display only (D4): open and older than Limits.StaleAge.
	Stale bool
}

// Source returns the D5 source kind, ListSource.
func (Listed) Source() string { return ListSource }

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

// List returns the requests matching p, in raised-sequence order; SortListed
// applies the D5 order. It runs in ONE read-only transaction scoped to
// p.Account and writes nothing.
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
//  4. More than Limits.ListScanMax matching items is ErrListTooBroad.
//  5. OpenBlocks and Stale are derived per item.
func (d *Desk) List(ctx context.Context, p ListParams) ([]Listed, error) {
	if p.Visible == nil {
		return nil, errListNoVisibility
	}
	if p.State == "" {
		p.State = string(StateOpen)
	}
	if !validListState(p.State) {
		return nil, &FieldError{Field: "state", Rule: RuleUnknown}
	}
	if p.Kind != "" && !p.Kind.Valid() {
		return nil, &FieldError{Field: "kind", Rule: RuleUnknown}
	}
	now := p.Now
	if now.IsZero() {
		now = d.now()
	}
	scanMax := d.limits.ListScanMax
	if scanMax <= 0 {
		scanMax = DefaultLimits().ListScanMax
	}

	var out []Listed
	err := d.withTenantReadOnly(ctx, p.Account, func(tx pgx.Tx) error {
		rows, err := NewStore(tx).List(ctx, ListFilter{
			Account: p.Account, Repository: p.Repository, Kind: p.Kind, RaisedBy: p.RaisedBy,
		})
		if err != nil {
			return err
		}

		// Visibility, once per distinct repository, before any count.
		var repos []string
		byRepo := map[string][]Row{}
		for _, row := range rows {
			if _, seen := byRepo[row.Repository]; !seen {
				repos = append(repos, row.Repository)
			}
			byRepo[row.Repository] = append(byRepo[row.Repository], row)
		}
		var visible []string
		for _, repo := range repos {
			ok, err := p.Visible(ctx, repo)
			if err != nil {
				return fmt.Errorf("captainrequest: list: repository visibility: %w", err)
			}
			if ok {
				visible = append(visible, repo)
			}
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

		out = make([]Listed, 0, len(matched))
		for _, m := range matched {
			n, err := openBlocks(ctx, tx, m.req, m.folded)
			if err != nil {
				return err
			}
			out = append(out, Listed{Request: m.req, OpenBlocks: n, Stale: m.req.Stale(now, d.limits.StaleAge)})
		}
		return nil
	})
	if err != nil {
		return nil, err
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

// SortListed orders items by the D5 total key restricted to requests: open
// blocks descending, then raise time ascending (oldest first), then source
// kind, then the ID (kind word, then number) ascending. The sort is stable
// and the key is total over one account's requests, because an ID is unique
// per account.
func SortListed(items []Listed) {
	sort.SliceStable(items, func(i, j int) bool { return listedLess(items[i], items[j]) })
}

func listedLess(a, b Listed) bool {
	if a.OpenBlocks != b.OpenBlocks {
		return a.OpenBlocks > b.OpenBlocks
	}
	if !a.Request.RaisedAt.Equal(b.Request.RaisedAt) {
		return a.Request.RaisedAt.Before(b.Request.RaisedAt)
	}
	if a.Source() != b.Source() {
		return a.Source() < b.Source()
	}
	ak, bk := a.Request.Raised.Kind.Word(), b.Request.Raised.Kind.Word()
	if ak != bk {
		return ak < bk
	}
	return a.Request.Raised.Number < b.Request.Raised.Number
}
