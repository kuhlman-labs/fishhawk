package adrclause

import (
	"context"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
)

// EvidenceProvider is the independent offline boundary for #6366. Only the
// repository and evaluation instant select the snapshot. No candidate data
// selects checks, comments, preimages, designations, seats or rulings. There is
// deliberately no live implementation. ADR-170, pending transcription:
// https://github.com/kuhlman-labs/fishhawk/issues/6354
// https://github.com/kuhlman-labs/fishhawk/issues/6354#issuecomment-7672984634
type EvidenceProvider interface {
	snapshot(context.Context, Repository, time.Time) (evidenceSnapshot, seatAdapter, error)
}

// Only the synthetic example distinguishes occurrences. The historical
// adapter uses the same bound resolver for every slot in this delivery.
type actHandle int
type seatAdapter func(actHandle, Repository, time.Time) seatResolution

// Authentication covers the entire immutable inventory, including the
// repository of each issue URL, catalog, applicability and #6365 history.
type evidenceSnapshot struct {
	Repo                       Repository
	At                         time.Time
	Authenticated, Independent bool
	Designation                designation
	Issues                     map[string]issueEvidence
	Catalog                    Catalog
	Acts                       []act
	Checks                     []checkObservation
	Rulings                    rulingInventory
	conflicting                map[string]bool
}

type checkVerdict string

const (
	checkPass checkVerdict = "pass"
	checkFail checkVerdict = "fail"
)

// AsOf is when the provider attests the result is current, independent
// of execution time. ClosureCheck is a literal name only.
type checkObservation struct {
	MemberDigest, DeviationID, ClosureCheck, ArtifactRevision string
	AsOf                                                      time.Time
	Verified                                                  bool
	Verdict                                                   checkVerdict
}

// A known empty issue proves absence. Unknown includes candidate-only claims.
type designation struct {
	Repo  Repository
	Known bool
	Issue string
}

type issueEvidence struct {
	Repo     Repository
	Complete bool // Approval comment pagination only.
}

type forgeUser struct {
	Provider, Host string
	ID             int64
	Verified       bool
}

// At identifies the version being approved, including the last relevant edit.
type comment struct {
	Issue, ID, Body string
	Author          forgeUser
	At              time.Time
	Edited          bool
}

// Separate, authenticated half-open intervals for ownership and assignment.
// An open end means the interval continues through the snapshot.
type interval struct {
	Repo        Repository
	Workspace   string
	From, Until time.Time
	Verified    bool
}

type captainSeat struct {
	interval
	Subject  string
	Holder   forgeUser
	Unmarked bool
}

// The provider attests to the explicit meaning of these exact bytes. This
// package defines no comment syntax. Digest is the displaced envelope for
// both changes. Only replace has a second envelope.
type act struct {
	Current, Attested                               comment
	Action, Digest, Replacement                     string
	Explicit, EditsVerified, TimeProven, Applicable bool
	Owner                                           interval
	Seat                                            captainSeat
	seatGap                                         captain.SeatGap
}

// observation compares the full evidence by instant. Work on a value copy
// so the provider's snapshot retains its original times and open bounds.
func (a act) observation() act {
	a.Current.At = a.Current.At.Round(0).UTC()
	a.Attested.At = a.Attested.At.Round(0).UTC()
	a.Owner.From = a.Owner.From.Round(0).UTC()
	a.Owner.Until = a.Owner.Until.Round(0).UTC()
	a.Seat.From = a.Seat.From.Round(0).UTC()
	a.Seat.Until = a.Seat.Until.Round(0).UTC()
	return a
}

func fetchEvidence(ctx context.Context, repo Repository, at time.Time, provider EvidenceProvider) (evidenceSnapshot, []string) {
	at = at.Round(0).UTC()
	var gaps []string
	if repo.validate() != nil {
		gaps = append(gaps, "invalid_repository")
	}
	if at.IsZero() {
		gaps = append(gaps, "missing_snapshot")
	}
	if provider == nil {
		gaps = append(gaps, "missing_provider")
	}
	if len(gaps) != 0 {
		return evidenceSnapshot{}, gaps
	}
	s, adapter, err := provider.snapshot(ctx, repo, at)
	if err != nil {
		return evidenceSnapshot{}, []string{"snapshot_unavailable"}
	}
	if !s.Authenticated {
		gaps = append(gaps, "unauthenticated_snapshot")
	}
	if !s.Independent {
		gaps = append(gaps, "dependent_snapshot")
	}
	if s.Repo != repo {
		gaps = append(gaps, "wrong_repository")
	}
	if !s.At.Equal(at) {
		gaps = append(gaps, "wrong_snapshot")
	}
	if len(gaps) == 0 {
		handles := make([]actHandle, len(s.Acts))
		for i := range handles {
			handles[i] = actHandle(i)
		}
		// pinComments clones in delivery order. Neither a comment ID
		// nor its timestamp identifies a unique occurrence.
		s.pinComments()
		for i := range s.Acts {
			a := &s.Acts[i]
			a.Owner, a.Seat, a.seatGap = interval{}, captainSeat{}, ""
			if adapter != nil {
				proof := adapter(handles[i], repo, a.Current.At)
				a.Owner, a.Seat, a.seatGap = proof.owner, proof.seat, proof.gap
			}
		}
	}
	return s, gaps
}

// Reconcile current versions across the snapshot before selecting records
// or ordering acts. A later observation cannot win by arriving last.
func (s *evidenceSnapshot) pinComments() {
	seen := map[string]comment{}
	s.conflicting = map[string]bool{}
	acts := make([]act, len(s.Acts))
	for i, a := range s.Acts {
		acts[i] = a.observation()
		c := acts[i].Current
		if prior, ok := seen[c.ID]; ok && validText(c.ID) && prior != c {
			s.conflicting[c.ID] = true
		}
		seen[c.ID] = c
	}
	s.Acts = acts
}

func (s evidenceSnapshot) designated() bool {
	// ADR-170 item 2 fixes this repository's sole manifest location.
	const batch = "https://github.com/kuhlman-labs/fishhawk/issues/6347"
	fixed := Repository{"github", "github.com", "1225682426"}
	return s.Designation.Known && s.Designation.Repo == s.Repo &&
		(s.Repo != fixed || s.Designation.Issue == batch)
}

func (s evidenceSnapshot) bound(issue string) bool {
	path, ok := strings.CutPrefix(issue, "https://"+s.Repo.Host)
	_, err := url.ParseRequestURI(issue)
	return ok && err == nil && utf8.ValidString(issue) && !strings.ContainsFunc(issue, unicode.IsSpace) &&
		issuePath.MatchString(path) && s.Issues[issue].Repo == s.Repo
}

// Preserve envelope failures even when there are no records. Only a bound
// issue may use the body and placement history in the pinned snapshot.
func (s evidenceSnapshot) rulingInputFor(issue string, gaps []string) rulingInput {
	if len(gaps) != 0 {
		return rulingInput{Issue: issue, Gaps: gaps}
	}
	if !s.bound(issue) {
		return rulingInput{Issue: issue, Gaps: []string{"issue_binding"}}
	}
	return rulingInput{Issue: issue, Repo: s.Repo, At: s.At, Inventory: s.Rulings}
}

func (i interval) covers(repo Repository, at time.Time) bool {
	return i.Verified && i.Repo == repo && !i.From.IsZero() && !at.Before(i.From) && (i.Until.IsZero() || at.Before(i.Until))
}

type actProof struct {
	action                              string
	gaps                                ReasonSet
	ordered, additive, ignore, seatOnly bool
}

// verifyAct is shared by all three actions. Ignore only proven exclusions.
// Missing evidence on either identity is uncertainty, even if both are equal.
func (s evidenceSnapshot) verifyAct(a act) actProof {
	c := a.Current
	gaps := ReasonSet{}
	require := func(ok bool, code string) {
		if !ok {
			gaps[Reason{code, c.ID}] = struct{}{}
		}
	}
	require(validText(c.ID) && validText(c.Body) && validText(c.Issue), "missing_comment")
	attested := a.Attested
	attested.At = c.At
	matches := !s.conflicting[c.ID] && c.At.Equal(a.Attested.At) && c == attested
	require(matches, "comment_mismatch")
	require(!c.Edited || a.EditsVerified, "edit_authorship")
	// Authority can be uncertain even when the action is clear. Unproven
	// intent or bytes leave both addition and removal possible.
	action := a.Action
	if !a.Explicit || len(gaps) != 0 {
		action = ""
	}
	additive := action == "approve" && a.Replacement == ""
	require(a.Applicable, "applicability")
	ordered := a.TimeProven && !c.At.IsZero()
	require(ordered, "act_time")
	if ordered && matches && c.At.After(s.At) {
		return actProof{ignore: true}
	}
	if !c.At.IsZero() {
		require(validText(a.Owner.Workspace) && a.Owner.covers(s.Repo, c.At), "ownership")
	}
	identity := func(role string, u forgeUser) {
		require(u.Verified, role+"_verification")
		require(u.Provider == s.Repo.Provider, role+"_provider")
		require(u.Host == s.Repo.Host, role+"_host")
		require(u.ID > 0, role+"_id")
	}
	identity("actor", c.Author)
	// Classify uncertainty at the boundary between act/actor proof and
	// seat proof. A coincident act can settle only the latter.
	intact := len(gaps) == 0
	require(a.seatGap != captain.SeatOfferUnproven, string(captain.SeatOfferUnproven))
	if !c.At.IsZero() {
		require(a.Seat.covers(s.Repo, c.At), "seat_interval")
	}
	require(a.Owner.Workspace == a.Seat.Workspace, "wrong_workspace")
	subject, qualified := strings.CutPrefix(a.Seat.Subject, s.Repo.Provider+":")
	require(qualified && validText(subject), "seat_subject")
	require(a.Seat.Unmarked, "seat_mark")
	identity("holder", a.Seat.Holder)
	if len(gaps) == 0 && c.Author.ID != a.Seat.Holder.ID {
		return actProof{ignore: true}
	}
	seatGaps := len(gaps)
	require(a.Explicit, "not_explicit")
	require(a.Action == "approve" || a.Action == "withdraw" || a.Action == "replace", "invalid_action")
	require(sha256Hex.MatchString(a.Digest), "invalid_digest")
	if a.Action == "replace" {
		require(sha256Hex.MatchString(a.Replacement), "invalid_replacement")
	} else {
		require(a.Replacement == "", "invalid_replacement")
	}
	return actProof{action: action, gaps: gaps, ordered: ordered, additive: additive,
		seatOnly: intact && action == "replace" && seatGaps > 0 && len(gaps) == seatGaps}
}
