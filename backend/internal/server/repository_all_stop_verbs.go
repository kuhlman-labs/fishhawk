package server

// The repository all stop's REST verbs (ADR-151 D5, E116.1 / #5710):
// GET /v0/all-stop, POST /v0/all-stop/engage and POST /v0/all-stop/release.
// The record and the verbs' rules live in backend/internal/allstop; this file
// is the credential ladder, the captain-tier resolution in the caller's own
// partition, the wire bodies, and the queue resume after each release.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const (
	// allStopNoticeLimit bounds the notices GET returns.
	allStopNoticeLimit = 20
	// allStopBodyLimit bounds a verb's request body.
	allStopBodyLimit = 16 << 10
)

// allStopVerbGuard is the credential ladder both mutations share, in order
// and each before anything is read or written: a run-bound subject (the
// 'mcp:run:' prefix, a malformed suffix included) is 403
// run_token_forbidden; then write:runs (401 anonymous, 403
// insufficient_scope); then any other agent subject (operator-agent,
// first-officer seat, host dispatcher, watch seat) is 403
// all_stop_agent_forbidden; then a cookie session with no resolved account is
// 403 account_unresolved, as memberWrite answers. It returns the caller's
// partition (nil = untenanted). Registered under ADR-143 D2 exclusion (v)
// (human_only_actions.go): ADR-151 D5 states the credential rule.
//
// The officer of the watch's arm (ADR-151 D2(b)/D5, #6185) sits after
// write:runs and BEFORE the agent refusal: a watch subject (watchseat.IsSubject)
// with a seat on the context holding all_stop passes with partition = the
// seat's account and the seat returned; without the grant it is 403
// watch_grant_not_held. A watch subject with no seat on the context falls
// through to the agent refusal (403 all_stop_agent_forbidden). A human caller
// returns a nil seat.
func (s *Server) allStopVerbGuard(w http.ResponseWriter, r *http.Request) (*uuid.UUID, *watchseat.Seat, bool) {
	id := IdentityFrom(r.Context())
	if isRunBoundSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound token cannot engage or release a repository all stop; use a human credential", nil)
		return nil, nil, false
	}
	if !s.requireWriteScope(w, r, "write:runs") {
		return nil, nil, false
	}
	if _, hasSeat := watchSeatFrom(r.Context()); hasSeat && watchseat.IsSubject(id.Subject) {
		seat, ok := s.allStopWatchSeat(w, r)
		if !ok {
			return nil, nil, false
		}
		partition, err := allStopPartition(seat.AccountID)
		if err != nil {
			s.writeError(w, r, http.StatusForbidden, "account_unresolved",
				"this watch seat's workspace account could not be resolved", nil)
			return nil, nil, false
		}
		return partition, seat, true
	}
	if isAgentSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "all_stop_agent_forbidden",
			"an agent subject cannot engage or release a repository all stop (ADR-151 D5); use a human credential", nil)
		return nil, nil, false
	}
	if id.SessionID != "" && id.TokenID == "" && id.AccountID == "" {
		s.writeError(w, r, http.StatusForbidden, "account_unresolved",
			"this session has no resolved workspace account; sign in again before engaging or releasing an all stop", nil)
		return nil, nil, false
	}
	partition, err := allStopPartition(id.AccountID)
	if err != nil {
		s.writeError(w, r, http.StatusForbidden, "account_unresolved",
			"this credential's workspace account could not be resolved", nil)
		return nil, nil, false
	}
	return partition, nil, true
}

// allStopStoreOr503 answers 503 repository_all_stop_unavailable when no store
// is wired: the verbs never pretend a stop was recorded.
func (s *Server) allStopStoreOr503(w http.ResponseWriter, r *http.Request, repo string) bool {
	if s.cfg.AllStopStore != nil {
		return true
	}
	s.writeRepositoryAllStopUnavailable(w, r, repo, errors.New("no all stop store is wired"))
	return false
}

// allStopValidRepo reports whether repo is an owner/name coordinate,
// compared as exact text (no ADR-105 case folding), OR a nested
// group/sub/project coordinate the watch-seat grammar admits (#6185). It only
// widens the owner/name rule, decided per input shape: a TWO-segment input is
// decided by the unchanged owner/name rule, which admits `group/..` (owner
// "group", name "..") as it did before; a THREE-or-more segment input fails
// that rule (the name holds a '/') and is decided by
// watchseat.ValidateRepository, which refuses any empty, '.' or '..'
// segment (`a/b/..`, `a//b`, `a/./b`).
func allStopValidRepo(repo string) bool {
	owner, name, ok := splitRepoFullName(repo)
	return (ok && owner+"/"+name == repo) || watchseat.ValidateRepository(repo) == nil
}

// decodeAllStopBody strictly decodes a verb body: unknown keys and trailing
// data are refused 400 validation_failed.
func (s *Server) decodeAllStopBody(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, allStopBodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"invalid request body: "+err.Error(), nil)
		return false
	}
	if dec.More() {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"invalid request body: trailing data", nil)
		return false
	}
	return true
}

// allStopReadScope is the scope GET /v0/all-stop requires.
const allStopReadScope = "read:runs"

// allStopReadVerdict is allStopReadAuthz's answer: granted, or the first leg
// that refused.
type allStopReadVerdict uint8

const (
	allStopReadGranted        allStopReadVerdict = iota
	allStopReadScopeMissing                      // anonymous, or a bearer without read:runs
	allStopReadRepoHidden                        // the repository-visibility mirror denies repo
	allStopReadRepoUnresolved                    // the mirror or its role lookup faulted
)

// allStopReadAuthz is the ONE read authorization of a repository's all-stop
// record, writing nothing: the read:runs scope (requireWriteScope's rule: a
// cookie session carries no scope list), then, when repo is non-empty, the
// repository-visibility mirror. handleGetAllStop answers its refusals
// (writeAllStopReadRefusal); writeAllStopVerbError names a release
// refusal's owner only on allStopReadGranted, so a caller GET refuses (a
// write:runs-only bearer, a mirror-denied session, a mirror fault) never
// learns the engager from the 403 (#6185). The mirror never decides a
// mutation (repovisibility.go): the release's own answer does not depend on
// this verdict.
func (s *Server) allStopReadAuthz(r *http.Request, repo string) allStopReadVerdict {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() || (id.TokenID != "" && !hasScope(id, allStopReadScope)) {
		return allStopReadScopeMissing
	}
	if repo == "" {
		return allStopReadGranted
	}
	f, err := s.repoFilterFor(r.Context())
	if err != nil {
		return allStopReadRepoUnresolved
	}
	ok, err := f.allows(r.Context(), repo)
	switch {
	case err != nil:
		return allStopReadRepoUnresolved
	case !ok:
		return allStopReadRepoHidden
	}
	return allStopReadGranted
}

// writeAllStopReadRefusal writes GET's answer to a refusing verdict through
// the canonical writers: requireWriteScope's 401/403 and the point read's
// 403 repo_forbidden (repoVisibleOr403 over a deny-all filter, which asks
// nothing) or 503.
func (s *Server) writeAllStopReadRefusal(w http.ResponseWriter, r *http.Request, repo string, v allStopReadVerdict) {
	switch v {
	case allStopReadScopeMissing:
		s.requireWriteScope(w, r, allStopReadScope)
	case allStopReadRepoHidden:
		s.repoVisibleOr403(w, r, &repoFilter{denyAll: true}, repo)
	case allStopReadRepoUnresolved:
		s.writeRepoFilterUnavailable(w, r)
	}
}

func (s *Server) writeAllStopRepoInvalid(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusBadRequest, "validation_failed",
		"repo is required as owner/name or group/sub/project", map[string]any{"field": "repo"})
}

// --- GET /v0/all-stop -------------------------------------------------------

type allStopVisibleStopPayload struct {
	allStopStopPayload
	BindsAccount    bool `json:"binds_account"`
	BindsUntenanted bool `json:"binds_untenanted"`
}

type allStopNoticePayload struct {
	StopID           string    `json:"stop_id"`
	ReleasedAt       time.Time `json:"released_at"`
	ReleaserSubject  string    `json:"releaser_subject"`
	ReleaseBasis     string    `json:"release_basis"`
	IdentityVerified bool      `json:"identity_verified"`
	CrossPartition   bool      `json:"cross_partition"`
	StopReason       string    `json:"stop_reason"`
	Acknowledgment   string    `json:"acknowledgment"`
}

type allStopStatusResponse struct {
	Repo   string                      `json:"repo"`
	Frozen bool                        `json:"frozen"`
	Stops  []allStopVisibleStopPayload `json:"stops"`
	// ReleaseBy is present when frozen: allStopReleaseByFor over every
	// listed stop (the same visibility the stops' prose follows).
	ReleaseBy *allStopReleaseBy      `json:"release_by,omitempty"`
	Notices   []allStopNoticePayload `json:"notices"`
}

// handleGetAllStop is GET /v0/all-stop?repo=owner/name: every stop an
// admission point enforces against a run the caller can see (the caller's own
// admission scope and the untenanted scope), each tagged by what it binds,
// and the release notices addressed to the caller. A run-bound caller is
// refused by subject prefix; the repository-visibility mirror gates THIS read
// only (it must never decide a mutation, repovisibility.go).
//
// A watch subject (#6185) reads only with a seat holding all_stop
// (allStopWatchSeat), only its own repository (watchAllStopRepoBound), in the
// seat's partition, and every refusal it receives makes its ONE
// watch_action_refused append attempt: a writeError 403 through writeError's
// hook, any other refusal (a non-writeError 403 included) through
// watchAllStopRefusalWriter.
// release_by (present when frozen) is allStopReleaseByFor over every listed
// stop.
func (s *Server) handleGetAllStop(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if isRunBoundSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound token cannot read the repository all stop record", nil)
		return
	}
	// The scope leg first (repo is not yet validated), the mirror leg below:
	// both through allStopReadAuthz, the authorization the release refusal's
	// owner naming also applies.
	if v := s.allStopReadAuthz(r, ""); v != allStopReadGranted {
		s.writeAllStopReadRefusal(w, r, "", v)
		return
	}
	var seat *watchseat.Seat
	if watchseat.IsSubject(id.Subject) {
		var ok bool
		if seat, ok = s.allStopWatchSeat(w, r); !ok {
			return
		}
		ww, rec := s.watchAllStopRefusals(w, r, *seat)
		defer rec.record()
		w = ww
	}
	repo := r.URL.Query().Get("repo")
	if !allStopValidRepo(repo) {
		s.writeAllStopRepoInvalid(w, r)
		return
	}
	if !s.watchAllStopRepoBound(w, r, seat, repo) {
		return
	}
	if v := s.allStopReadAuthz(r, repo); v != allStopReadGranted {
		s.writeAllStopReadRefusal(w, r, repo, v)
		return
	}
	if !s.allStopStoreOr503(w, r, repo) {
		return
	}
	accountID := id.AccountID
	if seat != nil {
		accountID = seat.AccountID
	}
	partition, err := allStopPartition(accountID)
	if err != nil {
		s.writeRepositoryAllStopUnavailable(w, r, repo, err)
		return
	}
	vis, err := s.cfg.AllStopStore.ReadVisible(r.Context(), partition, repo)
	if err != nil {
		s.writeRepositoryAllStopUnavailable(w, r, repo, err)
		return
	}
	now := time.Now().UTC()
	out := allStopStatusResponse{Repo: repo, Stops: []allStopVisibleStopPayload{}, Notices: []allStopNoticePayload{}}
	for _, vs := range vis.Stops {
		b := renderAllStopBlock(id, repo, []allstop.Stop{vs.Stop}, now)
		out.Stops = append(out.Stops, allStopVisibleStopPayload{
			allStopStopPayload: b.Stops[0], BindsAccount: vs.BindsAccount, BindsUntenanted: vs.BindsUntenanted,
		})
	}
	out.Frozen = len(out.Stops) > 0
	if out.Frozen {
		listed := make([]allstop.Stop, 0, len(vis.Stops))
		for _, vs := range vis.Stops {
			listed = append(listed, vs.Stop)
		}
		rb := allStopReleaseByFor(id, listed, false)
		out.ReleaseBy = &rb
	}
	for _, n := range allstop.Notices(vis.Released, partition, id.Subject, allStopNoticeLimit) {
		out.Notices = append(out.Notices, allStopNoticePayload{
			StopID: n.Stop.StopID, ReleasedAt: n.ReleasedAt.UTC(), ReleaserSubject: n.ReleaserSubject,
			ReleaseBasis: string(n.ReleaseBasis), IdentityVerified: n.IdentityVerified,
			CrossPartition: n.CrossPartition, StopReason: n.Stop.Reason, Acknowledgment: n.Acknowledgment,
		})
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// --- the verb responses -----------------------------------------------------

type allStopVerbResponse struct {
	Repo               string               `json:"repo"`
	Stop               allStopStopPayload   `json:"stop"`
	Stops              []allStopStopPayload `json:"stops"`
	Frozen             bool                 `json:"frozen"`
	AuditSequence      int64                `json:"audit_sequence"`
	StopReason         string               `json:"stop_reason,omitempty"`
	Acknowledgment     string               `json:"acknowledgment,omitempty"`
	ReleaseBasis       string               `json:"release_basis,omitempty"`
	IdentityVerified   *bool                `json:"identity_verified,omitempty"`
	CrossPartition     *bool                `json:"cross_partition,omitempty"`
	NoticeTo           string               `json:"notice_to,omitempty"`
	QueueResumeStarted *bool                `json:"queue_resume_started,omitempty"`
}

// allStopVerbBody renders the act's stop and the stops still binding the
// caller's admission scope after the act. A failed re-read falls back to the
// applied partition's fold filtered by Binds (the response is informational;
// every admission point re-reads fail closed).
func (s *Server) allStopVerbBody(ctx context.Context, id Identity, partition *uuid.UUID, repo string, stop allstop.Stop, applied *allstop.Applied) allStopVerbResponse {
	now := time.Now().UTC()
	remaining, err := s.repositoryAllStop(ctx, id.AccountID, repo)
	if err != nil {
		s.cfg.Logger.Warn("repository all stop re-read after a verb failed; rendering the applied partition",
			"repo", repo, "error", err.Error())
		remaining = nil
		for _, st := range applied.State.Engaged {
			if allstop.Binds(st.Partition, partition) {
				remaining = append(remaining, st)
			}
		}
	}
	one := renderAllStopBlock(id, repo, []allstop.Stop{stop}, now)
	rest := renderAllStopBlock(id, repo, remaining, now)
	out := allStopVerbResponse{
		Repo: repo, Stop: one.Stops[0], Stops: rest.Stops, Frozen: len(rest.Stops) > 0,
	}
	if applied.Entry != nil {
		out.AuditSequence = applied.Entry.Sequence
	}
	return out
}

// --- POST /v0/all-stop/engage -----------------------------------------------

type allStopEngageRequest struct {
	Repo      string     `json:"repo"`
	Reason    string     `json:"reason"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// handleAllStopEngage engages a stop. Any human credential the route accepts
// may engage (ADR-151 D5 as ratified; operator ruling V2 removed the
// relation rule). Residual: a human holding any credential, including one
// from another account, may engage a stop on any repository name (#5742).
// The stop is recorded in the engager's partition. The repository-visibility
// mirror is NOT consulted: it must never decide a mutation. A watch seat
// (allStopVerbGuard's watch arm) engages through watchAllStopEngage.
func (s *Server) handleAllStopEngage(w http.ResponseWriter, r *http.Request) {
	partition, seat, ok := s.allStopVerbGuard(w, r)
	if !ok {
		return
	}
	if seat != nil {
		ww, rec := s.watchAllStopRefusals(w, r, *seat)
		defer rec.record()
		w = ww
	}
	var req allStopEngageRequest
	if !s.decodeAllStopBody(w, r, &req) {
		return
	}
	if !allStopValidRepo(req.Repo) {
		s.writeAllStopRepoInvalid(w, r)
		return
	}
	if seat != nil {
		s.watchAllStopEngage(w, r, *seat, partition, req)
		return
	}
	if !s.allStopStoreOr503(w, r, req.Repo) {
		return
	}
	id := IdentityFrom(r.Context())
	kind := actorKindForSubject(id.Subject)
	now := time.Now().UTC()
	applied, err := s.cfg.AllStopStore.Apply(r.Context(), allstop.ApplyParams{
		Partition: partition, Repo: req.Repo, Actor: id.Subject, ActorKind: kind, Timestamp: now,
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Engage(st, allstop.EngageInput{
			// Agent stays false: allStopVerbGuard, the one site that
			// classifies agent subjects (ADR-143 D2 exclusion (v)), refused
			// every agent subject before this point.
			Repo: req.Repo, Actor: id.Subject, ActorKind: string(kind),
			Partition: partition, Reason: req.Reason, ExpiresAt: req.ExpiresAt, Now: now,
		})
	})
	if err != nil {
		s.writeAllStopVerbError(w, r, req.Repo, err, "", nil)
		return
	}
	stop := allstop.Stop{
		StopID: applied.Event.StopID, Repo: req.Repo, Partition: partition, Reason: applied.Event.Reason,
		OwnerSubject: applied.Event.OwnerSubject, OwnerKind: applied.Event.OwnerKind, EngagedAt: now,
		ExpiresAt: applied.Event.ExpiresAt,
	}
	for _, st := range applied.State.Engaged {
		if st.StopID == applied.Event.StopID {
			stop = st
		}
	}
	s.writeJSON(w, r, http.StatusOK, s.allStopVerbBody(r.Context(), id, partition, req.Repo, stop, applied))
}

// --- POST /v0/all-stop/release ----------------------------------------------

type allStopReleaseRequest struct {
	Repo           string `json:"repo"`
	StopID         string `json:"stop_id"`
	Acknowledgment string `json:"acknowledgment"`
}

// allStopAuthority is the captain tier resolved for a non-owner releaser in
// the releaser's OWN partition (V3).
type allStopAuthority struct {
	authority allstop.ReleaseAuthority
	// unverifiedTrivial marks a claim that rests on a trivial predicate: a
	// PredicateUnverified authority, or a sitting captain seated by a trivial
	// claim (claim_verified false).
	unverifiedTrivial bool
	// viaForeignRun is set on a PredicateUnverified authority whose trivial
	// predicate was derived from a run in ANOTHER partition than the
	// caller's (the provenance of the authority, not the existence of an own
	// run or campaign): such a claim does not count (V3).
	viaForeignRun bool
	// predicateBasis is the strictest gate predicate's basis string.
	predicateBasis string
}

// errAllStopCaptainUnavailable is the captain basis being unreadable: the
// release answers 503, never 403 (operator ruling V3).
var errAllStopCaptainUnavailable = errors.New("all stop: the captain basis could not be read")

// allStopPredicateReadFailed is the set of classifyRepoPredicate bases that
// mean the predicate could not be READ (a transient failure), as opposed to
// one that was read and grants nothing: a release answers these 503
// repository_all_stop_unavailable (retry), never 403 (V3). Every other
// undeterminable basis stays 403.
var allStopPredicateReadFailed = map[string]bool{
	"undeterminable:list_runs_failed":     true,
	"undeterminable:identity_unavailable": true,
}

// errAllStopNewestRunMoved reports that the repository's newest visible run
// changed across the classification, so the run the trivial predicate was
// derived from is not pinned; the release treats it as foreign (fail closed).
var errAllStopNewestRunMoved = errors.New("the repository's newest run changed during the predicate read")

// allStopNewestRunFilter is the newest-run read classifyRepoPredicate makes
// (ListRuns, the caller's account narrowing, Limit 1).
// TestAllStopClassifyPredicate_ProvenancePinnedByBracketReads pins every
// bracketing read to the classification's own filter, so a change to that
// read in captain.go turns it RED.
func allStopNewestRunFilter(ctx context.Context, repo string) run.ListRunsFilter {
	return run.ListRunsFilter{Repo: repo, AccountID: IdentityFrom(ctx).AccountID, Limit: 1}
}

// allStopClassifyPredicate classifies through classifyRepoPredicate itself:
// the ONE ADR-083 rule-4 classification, no copy, so any tightening of the
// claim path applies to the release (operator ruling 1332dc8e; the shared
// helper inside captain.go was out of this pass's scope). For a TRIVIAL
// outcome it also reports the partition of the run the classification was
// derived from. That run is pinned by bracketing: the newest run is read with
// the same filter immediately before and after the classification, and the
// classification counts as derived from it only when both reads name the
// same run (runs are appended, so a run created in between shows in the
// second read). A changed newest run, or an unparseable account id, is
// derivingErr, which the release treats as foreign. A failed bracketing read
// is undeterminable:list_runs_failed (a 503, as the classification's own
// read failure is). Non-trivial outcomes carry no provenance: the release
// does not use it for them.
func (s *Server) allStopClassifyPredicate(ctx context.Context, repo, subject string) (outcome captain.PredicateOutcome, basis string, deriving *uuid.UUID, derivingErr error) {
	if s.cfg.RunRepo == nil {
		outcome, basis = s.classifyRepoPredicate(ctx, repo, subject)
		return outcome, basis, nil, nil
	}
	before, err := s.cfg.RunRepo.ListRuns(ctx, allStopNewestRunFilter(ctx, repo))
	if err != nil {
		return captain.PredicateUndeterminable, "undeterminable:list_runs_failed", nil, nil
	}
	outcome, basis = s.classifyRepoPredicate(ctx, repo, subject)
	if outcome != captain.PredicateTrivial {
		return outcome, basis, nil, nil
	}
	after, err := s.cfg.RunRepo.ListRuns(ctx, allStopNewestRunFilter(ctx, repo))
	if err != nil {
		return captain.PredicateUndeterminable, "undeterminable:list_runs_failed", nil, nil
	}
	if len(before) == 0 || len(after) == 0 || before[0].ID != after[0].ID {
		return outcome, basis, nil, errAllStopNewestRunMoved
	}
	deriving, derivingErr = allStopPartition(after[0].AccountID)
	return outcome, basis, deriving, derivingErr
}

// resolveAllStopAuthority computes captain tier in partition: the sitting
// captain of (partition, repo) (ADR-083 rule 2), else the strictest human
// gate predicate (rule 4: NonTrivialSatisfied is verified, Trivial is
// unverified, Rejected and Undeterminable are none). An unreadable captain
// record, or a predicate whose run list or identity read failed, is
// errAllStopCaptainUnavailable. A trivial predicate derived from a run
// outside partition is marked viaForeignRun.
func (s *Server) resolveAllStopAuthority(ctx context.Context, partition *uuid.UUID, repo, subject string) (allStopAuthority, error) {
	if s.cfg.CaptainStore == nil {
		return allStopAuthority{}, errAllStopCaptainUnavailable
	}
	snap, err := s.cfg.CaptainStore.Read(ctx, partition, repo)
	if err != nil {
		s.cfg.Logger.Warn("all stop: captain read failed; refusing the release 503", "repo", repo, "error", err.Error())
		return allStopAuthority{}, errAllStopCaptainUnavailable
	}
	if snap != nil && snap.State.Current != nil && snap.State.Current.Subject == subject {
		cur := snap.State.Current
		return allStopAuthority{
			authority:         allstop.AuthoritySittingCaptain,
			unverifiedTrivial: cur.ClaimVerified != nil && !*cur.ClaimVerified,
		}, nil
	}
	outcome, basis, deriving, derivingErr := s.allStopClassifyPredicate(ctx, repo, subject)
	switch outcome {
	case captain.PredicateNonTrivialSatisfied:
		return allStopAuthority{authority: allstop.AuthorityPredicateVerified, predicateBasis: basis}, nil
	case captain.PredicateTrivial:
		return allStopAuthority{
			authority: allstop.AuthorityPredicateUnverified, unverifiedTrivial: true, predicateBasis: basis,
			viaForeignRun: derivingErr != nil || !allstop.SamePartition(deriving, partition),
		}, nil
	default:
		if allStopPredicateReadFailed[basis] {
			s.cfg.Logger.Warn("all stop: strictest gate predicate unreadable; refusing the release 503", "repo", repo, "basis", basis)
			return allStopAuthority{}, errAllStopCaptainUnavailable
		}
		return allStopAuthority{authority: allstop.AuthorityNone, predicateBasis: basis}, nil
	}
}

// handleAllStopRelease releases one stop (ADR-151 D5, operator ruling V3).
// The stop must bind the caller's partition (else 404). The human who
// engaged it, from its own partition, may release it. Any other release
// needs captain tier resolved in the caller's own partition; an unverified
// trivial claim resolved through another partition's rows does not count.
// For a trivial predicate that is decided by PROVENANCE: the run the
// predicate was derived from must be in the caller's partition (an
// untenanted caller's newest visible run may be any account's). For a
// sitting captain seated by a trivial claim it is Store.Related (strict) on
// the caller's partition, the untenanted partition included. A predicate
// whose run list or identity read failed answers 503. The release row is
// written into the stop's partition; the 200 body always carries
// stop_reason and notice_to (operator ruling). After it commits, every active
// merge-queue base of the repository is pumped.
func (s *Server) handleAllStopRelease(w http.ResponseWriter, r *http.Request) {
	partition, seat, ok := s.allStopVerbGuard(w, r)
	if !ok {
		return
	}
	if seat != nil {
		ww, rec := s.watchAllStopRefusals(w, r, *seat)
		defer rec.record()
		w = ww
	}
	var req allStopReleaseRequest
	if !s.decodeAllStopBody(w, r, &req) {
		return
	}
	if !allStopValidRepo(req.Repo) {
		s.writeAllStopRepoInvalid(w, r)
		return
	}
	if !s.watchAllStopRepoBound(w, r, seat, req.Repo) {
		return
	}
	if _, err := uuid.Parse(req.StopID); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stop_id must be a uuid", map[string]any{"field": "stop_id"})
		return
	}
	if strings.TrimSpace(req.Acknowledgment) == "" || len(strings.TrimSpace(req.Acknowledgment)) > allstop.MaxTextBytes {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"acknowledgment is required: 1..1000 bytes acknowledging the stop's reason", map[string]any{"field": "acknowledgment"})
		return
	}
	if !s.allStopStoreOr503(w, r, req.Repo) {
		return
	}
	ctx := r.Context()
	id := IdentityFrom(ctx)

	// Resolve the stop among those binding the caller's partition.
	scope, err := s.cfg.AllStopStore.ReadAdmission(ctx, allstop.AdmissionScope{AccountID: partition, Repo: req.Repo})
	if err != nil {
		s.writeRepositoryAllStopUnavailable(w, r, req.Repo, err)
		return
	}
	var target *allstop.Stop
	for i := range scope.Engaged {
		if scope.Engaged[i].StopID == req.StopID {
			target = &scope.Engaged[i]
			break
		}
	}
	if target == nil {
		for _, rel := range scope.Released {
			if rel.Stop.StopID == req.StopID {
				s.writeAllStopVerbError(w, r, req.Repo, allstop.ErrStopAlreadyReleased, "", nil)
				return
			}
		}
		s.writeAllStopVerbError(w, r, req.Repo, allstop.ErrStopNotFound, "", nil)
		return
	}
	if seat != nil {
		s.watchAllStopRelease(w, r, *seat, partition, req, *target)
		return
	}

	in := allstop.ReleaseInput{
		Repo: req.Repo, StopID: req.StopID, Actor: id.Subject, ActorKind: string(actorKindForSubject(id.Subject)),
		Partition: partition, Acknowledgment: req.Acknowledgment, // Agent: refused by allStopVerbGuard

	}
	predicateBasis := ""
	owner := target.OwnerSubject == id.Subject && allstop.SamePartition(target.Partition, partition)
	if !owner {
		auth, err := s.resolveAllStopAuthority(ctx, partition, req.Repo, id.Subject)
		if err != nil {
			s.writeRepositoryAllStopUnavailable(w, r, req.Repo, err)
			return
		}
		in.Authority, predicateBasis = auth.authority, auth.predicateBasis
		switch {
		case auth.authority == allstop.AuthorityPredicateUnverified:
			// Provenance: the trivial predicate counts only when the run
			// it was derived from is in the caller's own partition (a nil
			// caller partition included).
			in.UnverifiedViaForeignNullRow = auth.viaForeignRun
		case auth.unverifiedTrivial:
			// A sitting captain seated by a trivial claim: the claim
			// counts only when the caller's own partition (the untenanted
			// one included) holds a run or campaign of the repository.
			related, err := s.cfg.AllStopStore.Related(ctx, partition, req.Repo)
			if err != nil {
				s.writeRepositoryAllStopUnavailable(w, r, req.Repo, err)
				return
			}
			in.UnverifiedViaForeignNullRow = !related
		}
	}

	applied, err := s.cfg.AllStopStore.Apply(ctx, allstop.ApplyParams{
		Partition: target.Partition, Repo: req.Repo, Actor: id.Subject, ActorKind: actorKindForSubject(id.Subject),
		Timestamp: time.Now().UTC(),
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Release(st, in)
	})
	if err != nil {
		s.writeAllStopVerbError(w, r, req.Repo, err, predicateBasis, target)
		return
	}
	resumed := s.resumeMergeQueueAfterAllStopRelease(ctx, req.Repo)
	s.writeAllStopReleased(w, r, id, partition, req.Repo, *target, applied, resumed)
}

// writeAllStopReleased writes a release's 200 body (the human and the watch
// release share it).
func (s *Server) writeAllStopReleased(w http.ResponseWriter, r *http.Request, id Identity, partition *uuid.UUID, repo string, target allstop.Stop, applied *allstop.Applied, resumed bool) {
	out := s.allStopVerbBody(r.Context(), id, partition, repo, target, applied)
	ev := applied.Event
	verified, cross := ev.IdentityVerified, ev.CrossPartition
	// Operator ruling (#5710 final fix-up): the caller whose release just
	// succeeded passed captain-tier authority (or ownership) for THIS stop,
	// is human (allStopVerbGuard) and has just acknowledged the reason, so
	// the 200 body always carries stop_reason and notice_to, cross-partition
	// releases included.
	out.Acknowledgment, out.ReleaseBasis = ev.Acknowledgment, string(ev.ReleaseBasis)
	out.StopReason, out.NoticeTo = ev.StopReason, ev.NoticeTo
	out.IdentityVerified, out.CrossPartition, out.QueueResumeStarted = &verified, &cross, &resumed
	s.writeJSON(w, r, http.StatusOK, out)
}

// resumeMergeQueueAfterAllStopRelease pumps every active merge-queue base of
// repo (operator R2). Each pump re-reads the stop before every fresh
// admission and admits nothing while another stop binds, so only the last
// binding release resumes admission. It adds no state, and AdmitNext admits
// at most one entry per base under the store lock, so a repeated or
// concurrent resume is idempotent. A list error is logged and reported false;
// the one-minute periodic pump is the backstop.
func (s *Server) resumeMergeQueueAfterAllStopRelease(ctx context.Context, repo string) bool {
	if s.cfg.MergeQueue == nil {
		return false
	}
	bases, err := s.cfg.MergeQueue.ActiveBases(ctx)
	if err != nil {
		s.cfg.Logger.Warn("all stop release: listing merge-queue bases failed; the periodic pump resumes held admissions",
			"repo", repo, "error", err.Error())
		return false
	}
	for _, b := range bases {
		if b.Repo == repo {
			s.pumpMergeCandidateQueueDetached(ctx, b)
		}
	}
	return true
}

// writeAllStopVerbError maps an allstop verb error to its wire answer. Free
// text never enters a message string. target, when known, is the stop a
// release named: all_stop_release_forbidden's release_by is
// allStopReleaseByFor over it, under the caller's visibility, and names its
// owner only when the caller passes GET /v0/all-stop's own authorization
// (allStopReadAuthz: read:runs AND the repository-visibility mirror): a
// caller GET refuses (a write:runs-only bearer, a mirror denial or fault)
// reads the withheld rule and no owner_subjects. The 403 itself is unchanged.
func (s *Server) writeAllStopVerbError(w http.ResponseWriter, r *http.Request, repo string, err error, predicateBasis string, target *allstop.Stop) {
	if s.writeWatchAllStopExpiryRefusal(w, r, err, time.Now().UTC()) {
		return
	}
	switch {
	case errors.Is(err, allstop.ErrReleaseForbidden):
		rb := allStopReleaseBy{Rule: allStopReleaseRule, Verb: allStopReleaseVerb}
		if target != nil {
			idsOnly := s.allStopReadAuthz(r, repo) != allStopReadGranted
			rb = allStopReleaseByFor(IdentityFrom(r.Context()), []allstop.Stop{*target}, idsOnly)
		}
		s.writeError(w, r, http.StatusForbidden, "all_stop_release_forbidden",
			"releasing a stop you did not engage needs captain tier in your own partition",
			map[string]any{
				"predicate_basis": predicateBasis,
				"release_by":      rb,
				"next_step":       allStopNextStep,
			})
	case errors.Is(err, allstop.ErrWatchStopNotOwned):
		s.writeError(w, r, http.StatusForbidden, "watch_all_stop_not_owned",
			"the officer of the watch may release only a stop its own grant generation engaged, from the stop's own partition",
			map[string]any{"repo": repo, "next_step": allStopNextStep})
	case errors.Is(err, allstop.ErrWatchOwnerInvalid):
		s.writeError(w, r, http.StatusUnauthorized, "watch_seat_invalid",
			"the watch seat carries no seat id or grant generation, so it cannot act on an all stop", nil)
	case errors.Is(err, errWatchAllStopSeatRetired):
		s.writeError(w, r, http.StatusUnauthorized, "watch_seat_retired",
			"the watch seat retired before the all-stop act committed; nothing was recorded", nil)
	case errors.Is(err, errWatchAllStopSeatStoreMissing):
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the watch seat store is not configured, so the seat's liveness cannot be locked; nothing was recorded",
			map[string]any{internalCauseKey: err.Error()})
	case errors.Is(err, errWatchAudienceUnverifiable):
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_notice_audience_unverifiable",
			"the all stop's notice audience (every non-terminal run it binds) could not be read completely, so nothing was recorded; retry shortly",
			map[string]any{"repo": repo, internalCauseKey: err.Error()})
	case errors.Is(err, allstop.ErrActorIsAgent):
		s.writeError(w, r, http.StatusForbidden, "all_stop_agent_forbidden",
			"an agent subject cannot engage or release a repository all stop (ADR-151 D5)", nil)
	case errors.Is(err, allstop.ErrStopNotFound):
		s.writeError(w, r, http.StatusNotFound, "all_stop_not_found",
			"no engaged stop with that id binds your partition on this repository", map[string]any{"repo": repo})
	case errors.Is(err, allstop.ErrStopAlreadyReleased):
		s.writeError(w, r, http.StatusConflict, "all_stop_already_released",
			"the stop is already released", map[string]any{"repo": repo})
	case errors.Is(err, allstop.ErrReasonRequired), errors.Is(err, allstop.ErrReasonTooLong):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"reason is required: 1..1000 bytes after trimming", map[string]any{"field": "reason"})
	case errors.Is(err, allstop.ErrExpiryNotFuture):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"expires_at must be in the future", map[string]any{"field": "expires_at"})
	case errors.Is(err, allstop.ErrAcknowledgmentRequired), errors.Is(err, allstop.ErrAcknowledgmentTooLong):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"acknowledgment is required: 1..1000 bytes after trimming", map[string]any{"field": "acknowledgment"})
	case errors.Is(err, allstop.ErrStopIDRequired):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stop_id is required", map[string]any{"field": "stop_id"})
	default:
		s.writeRepositoryAllStopUnavailable(w, r, repo, err)
	}
}
