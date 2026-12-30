package server

// The repository all stop (ADR-151 D5, E116.1 / #5710): the server's seam
// over backend/internal/allstop, the admission-scope helper every admission
// point calls, and the caller-aware renders shared by the 409 / 503 writers
// and the run-status and campaign-status blocks. The record, its fold and
// the verbs' rules live in backend/internal/allstop (see its README).

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
)

const (
	// allStopCode is the 409 an admission point answers while a stop binds
	// the repository for the run's (base's, campaign's, job's) partition.
	allStopCode = "repository_all_stop"
	// allStopUnavailableCode is the 503 an admission point answers when the
	// stop read fails: the point fails closed, it never admits on an
	// unreadable record.
	allStopUnavailableCode = "repository_all_stop_unavailable"
	// allStopNextStep is the verb that reads and releases a stop.
	allStopNextStep = "fishhawk_all_stop"
	// allStopReleaseRule names who may release, without naming any subject
	// (ADR-151 D5): the human who engaged the stop, or a captain-tier human
	// in a partition the stop binds.
	allStopReleaseRule = "the human who engaged the stop, from the stop's own partition; " +
		"or a captain-tier human (the sitting captain, or a human meeting the repository's " +
		"strictest human gate predicate) in a partition the stop binds"
	// allStopReleaseRuleWatch is the rule when a prose-visible stop was
	// engaged by the officer of the watch (#6185): its owner is the watch
	// seat of the engaging grant generation. It names no subject.
	allStopReleaseRuleWatch = allStopReleaseRule + "; for a stop the officer of the watch engaged: " +
		"the watch seat whose current grant generation engaged it, from the stop's own partition, " +
		"in place of the human who engaged it, but only if there is no applicable active charter lease"
	// allStopReleaseRuleOwnerWithheld is the rule whenever a render withholds
	// any stop's owner (renderIDsOnly, or a stop whose prose the caller may not
	// read). It is the SAME text for a withheld human stop and a withheld
	// watch stop, so it discloses no owner kind.
	allStopReleaseRuleOwnerWithheld = "the owner who engaged the stop, from the stop's own partition " +
		"(a human, or, if there is no applicable active charter lease, " +
		"the watch seat whose current grant generation engaged it); " +
		"or a captain-tier human (the sitting captain, or a human meeting the repository's " +
		"strictest human gate predicate) in a partition the stop binds"
	// allStopReleaseVerb is how a release is asked for.
	allStopReleaseVerb = "fishhawk_all_stop action=release (POST /v0/all-stop/release) with the stop_id and an acknowledgment of its reason"
)

// AllStopStore is the repository all stop's store seam: allstop.Store in
// production (wired by fishhawkd serve.go), fakeAllStopStore in tests. Read
// is one partition's fold; ReadAdmission is the fold every admission point
// enforces; ReadVisible backs GET /v0/all-stop; Related is the strict
// own-partition relation read a release uses; Apply runs a verb under the
// record's advisory lock.
type AllStopStore interface {
	Read(ctx context.Context, partition *uuid.UUID, repo string) (allstop.State, error)
	ReadAdmission(ctx context.Context, scope allstop.AdmissionScope) (allstop.State, error)
	ReadVisible(ctx context.Context, accountID *uuid.UUID, repo string) (*allstop.Visible, error)
	Related(ctx context.Context, partition *uuid.UUID, repo string) (bool, error)
	Apply(ctx context.Context, p allstop.ApplyParams, decide func(allstop.State) (allstop.Event, error)) (*allstop.Applied, error)
}

var _ AllStopStore = (*allstop.Store)(nil)

// allStopPartition maps a run, base, campaign, job or identity account id to
// a partition: "" is the untenanted partition (nil). An unparseable non-empty
// id is an ERROR, never the untenanted scope: an untenanted admission read
// sees every partition's stops, so silently widening a garbled account to it
// would be the wrong scope, and narrowing it to nothing would miss stops.
func allStopPartition(accountID string) (*uuid.UUID, error) {
	if accountID == "" {
		return nil, nil
	}
	u, err := uuid.Parse(accountID)
	if err != nil {
		return nil, fmt.Errorf("all stop: unparseable account id %q: %w", accountID, err)
	}
	return &u, nil
}

// repositoryAllStop returns the stops that bind repo for accountID's
// admission scope (allstop.Binds): an untenanted scope sees every partition's
// stops, a tenanted one its own partition's and the untenanted partition's.
// It is inert (nil, nil) without a store or a repo. A read failure, or an
// unparseable account id, is an error, so every caller fails closed.
func (s *Server) repositoryAllStop(ctx context.Context, accountID, repo string) ([]allstop.Stop, error) {
	if s.cfg.AllStopStore == nil || repo == "" {
		return nil, nil
	}
	partition, err := allStopPartition(accountID)
	if err != nil {
		return nil, err
	}
	st, err := s.cfg.AllStopStore.ReadAdmission(ctx, allstop.AdmissionScope{AccountID: partition, Repo: repo})
	if err != nil {
		return nil, fmt.Errorf("all stop: admission read: %w", err)
	}
	return st.Engaged, nil
}

// allStopRenderOption tunes the caller-aware render.
type allStopRenderOption int

const (
	// renderIDsOnly drops the stop's prose (reason, owner_subject,
	// owner_kind) and every subject in release_by unconditionally: the
	// specialist-job refusals use it for a repository the caller was not
	// shown to be able to see (R7).
	renderIDsOnly allStopRenderOption = iota + 1
)

// allStopStopPayload is one stop in an all_stop block or a 409's details.
// stop_id, engaged_at, expires_at and expired are rendered for every caller;
// reason, owner_subject and owner_kind only per allStopProseVisible.
type allStopStopPayload struct {
	StopID       string     `json:"stop_id"`
	EngagedAt    time.Time  `json:"engaged_at"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	Expired      bool       `json:"expired"`
	Reason       string     `json:"reason,omitempty"`
	OwnerSubject string     `json:"owner_subject,omitempty"`
	OwnerKind    string     `json:"owner_kind,omitempty"`
}

// allStopReleaseBy names who can release (allStopReleaseByFor). OwnerSubjects
// lists ONLY the owner subjects this render also shows as a stop's
// owner_subject, so a render that withholds owner_subject carries no subject
// here either.
type allStopReleaseBy struct {
	Rule          string   `json:"rule"`
	Verb          string   `json:"verb"`
	OwnerSubjects []string `json:"owner_subjects,omitempty"`
}

// allStopBlock is the all_stop block on GET /v0/runs/{id} and
// GET /v0/campaigns/{id}/status, and the details of a 409
// repository_all_stop. The MCP client mirrors decode it; the json tags MUST
// byte-match.
type allStopBlock struct {
	Repo      string               `json:"repo"`
	Stops     []allStopStopPayload `json:"stops"`
	ReleaseBy allStopReleaseBy     `json:"release_by"`
	NextStep  string               `json:"next_step"`
}

// allStopProseVisible reports whether id may read a stop's prose (reason,
// owner_subject, owner_kind). The caller must be neither anonymous nor
// run-bound (V4; isRunBoundSubject is the 'mcp:run:' prefix match, so a
// malformed run-bound subject is withheld too), and the stop must be in the
// caller's own partition, compared as SamePartition: a stop in the
// untenanted partition shows its prose only to an untenanted caller, never
// to every account whose runs it binds. The rule is the same for a human and
// an agent subject (operator ruling, #5710 final fix-up): a same-partition
// operator-agent reads a stop's reason as it reads run.dispatch_hold.reason.
// A caller whose account id does not parse reads no prose. It only withholds
// fields from a render; it refuses no caller. The release 200 body's
// stop_reason and notice_to are NOT gated by it (handleAllStopRelease).
func allStopProseVisible(id Identity, stop allstop.Stop) bool {
	if id.IsAnonymous() || isRunBoundSubject(id.Subject) {
		return false
	}
	callerPartition, err := allStopPartition(id.AccountID)
	if err != nil {
		return false
	}
	return allstop.SamePartition(stop.Partition, callerPartition)
}

// allStopReleaseByFor is the caller-aware release_by of stops. The rule is
// allStopReleaseRuleOwnerWithheld when idsOnly or when ANY stop's prose is
// withheld from id; else allStopReleaseRuleWatch when any stop is
// watch-owned; else allStopReleaseRule. owner_subjects lists only the owners
// of prose-visible stops, deduplicated, in stop order. Because the withheld
// text is chosen whenever any owner is withheld, whatever its kind, the rule
// never discloses that a withheld stop is watch-owned; a prose-visible
// human-only render keeps the human rule byte-identically.
func allStopReleaseByFor(id Identity, stops []allstop.Stop, idsOnly bool) allStopReleaseBy {
	rb := allStopReleaseBy{Rule: allStopReleaseRule, Verb: allStopReleaseVerb}
	withheld, watch := false, false
	seen := map[string]bool{}
	for _, st := range stops {
		if idsOnly || !allStopProseVisible(id, st) {
			withheld = true
			continue
		}
		if st.WatchOwned() {
			watch = true
		}
		if st.OwnerSubject != "" && !seen[st.OwnerSubject] {
			seen[st.OwnerSubject] = true
			rb.OwnerSubjects = append(rb.OwnerSubjects, st.OwnerSubject)
		}
	}
	switch {
	case withheld:
		rb.Rule = allStopReleaseRuleOwnerWithheld
	case watch:
		rb.Rule = allStopReleaseRuleWatch
	}
	return rb
}

// renderAllStopBlock is the one caller-aware render of the stops binding
// repo. Free text never enters a message string; it is only ever a field of
// this block, and only per allStopProseVisible. release_by is
// allStopReleaseByFor over the same stops and the same visibility.
func renderAllStopBlock(id Identity, repo string, stops []allstop.Stop, now time.Time, opts ...allStopRenderOption) *allStopBlock {
	idsOnly := false
	for _, o := range opts {
		if o == renderIDsOnly {
			idsOnly = true
		}
	}
	b := &allStopBlock{
		Repo:      repo,
		Stops:     make([]allStopStopPayload, 0, len(stops)),
		ReleaseBy: allStopReleaseByFor(id, stops, idsOnly),
		NextStep:  allStopNextStep,
	}
	for _, st := range stops {
		p := allStopStopPayload{
			StopID:    st.StopID,
			EngagedAt: st.EngagedAt.UTC(),
			ExpiresAt: st.ExpiresAt,
			Expired:   st.Expired(now),
		}
		if !idsOnly && allStopProseVisible(id, st) {
			p.Reason, p.OwnerSubject, p.OwnerKind = st.Reason, st.OwnerSubject, st.OwnerKind
		}
		b.Stops = append(b.Stops, p)
	}
	return b
}

// writeRepositoryAllStop is the shared 409 repository_all_stop writer. The
// details are the caller-aware all_stop block (repo, stops, release_by and
// next_step fishhawk_all_stop); opts may force renderIDsOnly.
func (s *Server) writeRepositoryAllStop(w http.ResponseWriter, r *http.Request, repo string, stops []allstop.Stop, opts ...allStopRenderOption) {
	b := renderAllStopBlock(IdentityFrom(r.Context()), repo, stops, s.nowFunc().UTC(), opts...)
	s.writeError(w, r, http.StatusConflict, allStopCode,
		"a repository all stop is engaged on this repository; nothing new is admitted until every binding stop is released",
		map[string]any{
			"repo":       b.Repo,
			"stops":      b.Stops,
			"release_by": b.ReleaseBy,
			"next_step":  b.NextStep,
		})
}

// writeRepositoryAllStopUnavailable is the shared 503 writer for a failed
// stop read: the admission point fails closed. The /v0/all-stop
// routes answer through writeAllStopUnconfirmed instead. The read error is logged, never
// rendered (writeError's 5xx allow-list keeps only repo).
func (s *Server) writeRepositoryAllStopUnavailable(w http.ResponseWriter, r *http.Request, repo string, err error) {
	s.cfg.Logger.Warn("repository all stop read failed; refusing admission",
		"repo", repo, "error", err.Error())
	s.writeError(w, r, http.StatusServiceUnavailable, allStopUnavailableCode,
		"could not read the repository all stop record, so nothing is admitted; retry, or read the stop with fishhawk_all_stop action=status",
		map[string]any{"repo": repo})
}

// allStopStatusBlock computes a status read's all_stop block for
// (accountID, repo) under the caller-aware render: (block, false) when a
// stop binds, (nil, false) when none does, and (nil, true) when the read
// failed, which the status reads report as all_stop_unavailable. It never
// fails the read: every admission point re-checks fail closed.
func (s *Server) allStopStatusBlock(ctx context.Context, id Identity, accountID, repo string) (*allStopBlock, bool) {
	stops, err := s.repositoryAllStop(ctx, accountID, repo)
	if err != nil {
		s.cfg.Logger.Warn("repository all stop read failed; reporting all_stop_unavailable",
			"repo", repo, "error", err.Error())
		return nil, true
	}
	if len(stops) == 0 {
		return nil, false
	}
	return renderAllStopBlock(id, repo, stops, s.nowFunc().UTC()), false
}
