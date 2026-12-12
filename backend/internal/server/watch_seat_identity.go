package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Officer-of-the-watch seat identity and fence (ADR-151 D1/D2, E116.2 /
// #5711). A watch token is an api token whose subject is watch/<repository>.
// bearerAuth hands every authenticated watch-subject token to
// resolveWatchSeat, which binds it to its live watch_seats row and to the
// sitting captain, then fenceWatchSeat confines it to the watchseat route
// allow-list. Every arm fails CLOSED, and every refusal served to a watch
// identity writes ONE watch_action_refused row on the account's global chain.
// Long-form contract: backend/internal/watchseat/README.md and
// backend/internal/server/docs/crew.md.

// Audit categories the watch identity writes (registered in
// backend/internal/audit/categories.go).
const (
	auditWatchSeatRetired   = "watch_seat_retired"
	auditWatchActionRefused = "watch_action_refused"
)

// watchCaptainReader reads the repository's sitting captain record: nil when
// the seat is vacant, an error when unreadable. accountID is the READER's
// account, used only for visibility; the record read is the REPOSITORY
// partition's (#6207 / Captain ruling D89, captain_partition.go). A
// resolution failure is an error wrapping errCaptainPartitionUnavailable and
// a partition another account owns is errCaptainPartitionNotVisible, never
// vacant. It is the seam the seat tests substitute; New defaults it to
// repoCaptainReader when Config.CaptainStore is wired.
type watchCaptainReader func(ctx context.Context, accountID *uuid.UUID, repo string) (*captain.Record, error)

// captainSnapshotReader is captain.Store.Read's method set, which
// repoCaptainReader implements over the repository partition.
type captainSnapshotReader interface {
	Read(ctx context.Context, accountID *uuid.UUID, repo string) (*captain.Snapshot, error)
}

// newWatchCaptainReader adapts a snapshot reader (repoCaptainReader in
// production) to the reader seam, or returns nil (watch seats unverifiable)
// when none is wired.
func newWatchCaptainReader(store captainSnapshotReader) watchCaptainReader {
	if store == nil {
		return nil
	}
	return func(ctx context.Context, accountID *uuid.UUID, repo string) (*captain.Record, error) {
		snap, err := store.Read(ctx, accountID, repo)
		if err != nil {
			return nil, err
		}
		return snap.State.Current, nil
	}
}

type ctxKeyWatchSeatT struct{}

var ctxKeyWatchSeat ctxKeyWatchSeatT

// withWatchSeat puts the resolved seat on ctx for later verb handlers. A nil
// seat leaves ctx unchanged.
func withWatchSeat(ctx context.Context, seat *watchseat.Seat) context.Context {
	if seat == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyWatchSeat, *seat)
}

// watchSeatFrom returns the live seat bearerAuth resolved for this request.
func watchSeatFrom(ctx context.Context) (watchseat.Seat, bool) {
	seat, ok := ctx.Value(ctxKeyWatchSeat).(watchseat.Seat)
	return seat, ok
}

// watchCaptainCurrent reports whether rec is the captain the seat was
// attached under: same subject AND same assigned sequence. A vacant seat
// (nil) is never current.
func watchCaptainCurrent(seat watchseat.Seat, rec *captain.Record) bool {
	return rec != nil && rec.Subject == seat.CaptainSubject && rec.AssignedSequence == seat.CaptainSequence
}

// resolveWatchSeat is the bearerAuth hook for a watch-subject api token. It
// returns the identity the request proceeds under, the live seat, and true,
// or writes the refusal (with its watch_action_refused row) and returns
// false. Order matters:
//
//  1. Clamp scopes to watchseat.ClampScopes, ALWAYS, before anything else can
//     fail, so no later arm can leak a wider identity.
//  2. An unparseable subject: 401 watch_seat_invalid.
//  3. Stored scopes outside the profile: 401 watch_seat_overscoped (refused,
//     not silently clamped).
//  4. Unwired seat / run / token repo or captain reader: 503
//     watch_seat_unverifiable (reason unconfigured).
//  5. No seat row for the token: 401 watch_seat_not_attached; a read error:
//     503 watch_seat_unverifiable, nothing revoked.
//  6. A retired row: 401 watch_seat_retired. A row of another repository or
//     account: 401 watch_seat_invalid.
//  7. The captain record: unreadable is 503 watch_seat_unverifiable; vacant,
//     or a different (subject, assigned sequence), retires the seat lazily
//     (captain_changed, its own token revoked) and answers 401
//     watch_seat_retired.
//  8. Stamp the seat's account onto the identity.
func (s *Server) resolveWatchSeat(w http.ResponseWriter, r *http.Request, id Identity) (Identity, *watchseat.Seat, bool) {
	stored := id.Scopes
	id.Scopes = watchseat.ClampScopes(id.Scopes)

	repo, err := watchseat.ParseSubject(id.Subject)
	if err != nil {
		s.refuseWatch(w, r, id, nil, http.StatusUnauthorized, "watch_seat_invalid",
			"the token subject carries the watch/ prefix but is not watch/<owner>/<repository>",
			map[string]any{"reason": "malformed_subject"})
		return Identity{}, nil, false
	}
	if outside := watchseat.OutsideProfile(stored); len(outside) > 0 {
		s.refuseWatch(w, r, id, nil, http.StatusUnauthorized, "watch_seat_overscoped",
			"this watch token is stored with scopes outside the watch profile ("+strings.Join(watchseat.Scopes(), ", ")+") and is refused; retire the seat and attach again",
			map[string]any{"outside_profile": outside})
		return Identity{}, nil, false
	}
	if s.cfg.WatchSeatRepo == nil || s.cfg.RunRepo == nil || s.cfg.APITokenRepo == nil || s.watchCaptainRead == nil {
		s.refuseWatch(w, r, id, nil, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the watch seat cannot be verified: a required repository is not configured",
			map[string]any{"reason": "unconfigured"})
		return Identity{}, nil, false
	}

	seat, err := s.cfg.WatchSeatRepo.GetByToken(r.Context(), id.AccountID, id.TokenID)
	if errors.Is(err, watchseat.ErrNotFound) {
		s.refuseWatch(w, r, id, nil, http.StatusUnauthorized, "watch_seat_not_attached",
			"this watch token is bound to no watch seat; only the sitting captain's attach mints a watch token", nil)
		return Identity{}, nil, false
	}
	if err != nil {
		s.refuseWatch(w, r, id, nil, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the watch seat could not be read; retry shortly",
			map[string]any{"reason": "seat_unreadable", internalCauseKey: err.Error()})
		return Identity{}, nil, false
	}
	if !seat.Live() {
		s.refuseWatch(w, r, id, &seat, http.StatusUnauthorized, "watch_seat_retired",
			"this watch seat is retired ("+seat.RetiredReason+"); the captain may attach a new one",
			map[string]any{"reason": seat.RetiredReason})
		return Identity{}, nil, false
	}
	if seat.Repository != repo {
		s.refuseWatch(w, r, id, &seat, http.StatusUnauthorized, "watch_seat_invalid",
			"the watch token's subject names a different repository from its seat",
			map[string]any{"reason": "repository_mismatch"})
		return Identity{}, nil, false
	}
	if seat.AccountID != id.AccountID {
		s.refuseWatch(w, r, id, &seat, http.StatusUnauthorized, "watch_seat_invalid",
			"the watch token belongs to a different account from its seat",
			map[string]any{"reason": "account_mismatch"})
		return Identity{}, nil, false
	}

	rec, err := s.watchCaptainRead(r.Context(), parseAccountUUID(seat.AccountID), seat.Repository)
	if err != nil {
		s.refuseWatch(w, r, id, &seat, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the repository's captain record could not be read, so the watch seat cannot be verified; retry shortly",
			map[string]any{"reason": "captain_unreadable", internalCauseKey: err.Error()})
		return Identity{}, nil, false
	}
	if !watchCaptainCurrent(seat, rec) {
		out := s.retireWatchSeat(context.WithoutCancel(r.Context()), seat, watchseat.ReasonCaptainChanged, "system", "", nil)
		s.refuseWatch(w, r, id, &seat, http.StatusUnauthorized, "watch_seat_retired",
			"this watch seat is retired: the captain who attached it no longer holds the seat",
			map[string]any{"reason": watchseat.ReasonCaptainChanged, "token_revoked": out.TokenRevoked})
		return Identity{}, nil, false
	}

	id.AccountID = seat.AccountID
	return id, &seat, true
}

// fenceWatchSeat is bearerAuth's post-resolution watch step. A non-watch
// identity passes untouched. A watch subject with no resolved seat (produced
// by any branch other than the api-token store) resets to anonymous. A
// resolved seat is confined to the watchseat route allow-list, in order: an
// unlisted route (watch_route_forbidden), a grant the seat does not hold
// (watch_grant_not_held), a pending entry (watch_verb_unavailable), a
// widening query (watch_route_forbidden), then the entry's repository
// binding: run_path (watch_repository_mismatch, or 404 for a run outside the
// seat's account), repository_query (the ?repository= value) or
// repository_path (the path's {owner}/{name}, the watch's own D3 reads,
// #5845), each refused watch_repository_mismatch unless it is byte-exactly
// the seat's repository.
func (s *Server) fenceWatchSeat(w http.ResponseWriter, r *http.Request, id Identity, seat *watchseat.Seat) (Identity, bool) {
	if !watchseat.IsSubject(id.Subject) {
		return id, true
	}
	if seat == nil {
		return Identity{Subject: "anonymous"}, true
	}
	m, ok := watchseat.MatchRoute(r.Method, r.URL.EscapedPath())
	if !ok {
		s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_route_forbidden",
			"a watch seat may call only the routes on the watch allow-list; this route is refused",
			map[string]any{"method": r.Method, "path": r.URL.Path})
		return id, false
	}
	if g := m.Route.Grant; g != "" && !seat.Holds(g) {
		s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_grant_not_held",
			"this watch seat was not granted "+strconv.Quote(g)+" at attach",
			map[string]any{"grant": g})
		return id, false
	}
	if m.Route.Status != watchseat.StatusLive {
		s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_verb_unavailable",
			"this watch verb is not available yet; a later release enables it",
			map[string]any{"grant": m.Route.Grant})
		return id, false
	}
	if q := watchQueryWidening(r); q != "" {
		s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_route_forbidden",
			"a watch seat may not widen a read past its own run with "+q+"; drop that query parameter",
			map[string]any{"method": r.Method, "path": r.URL.Path, "query": q})
		return id, false
	}
	switch m.Route.Binding {
	case watchseat.BindingRunPath:
		return id, s.fenceWatchRun(w, r, id, seat, m.PathValue("run_id"))
	case watchseat.BindingRepositoryQuery:
		vals := r.URL.Query()["repository"]
		if len(vals) != 1 || vals[0] != seat.Repository {
			s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_repository_mismatch",
				"a watch seat may read only its own repository: repository must be exactly "+strconv.Quote(seat.Repository), nil)
			return id, false
		}
		return id, true
	case watchseat.BindingRepositoryPath:
		return id, s.fenceWatchRepositoryPath(w, r, id, seat, m)
	case watchseat.BindingTransport, watchseat.BindingPayload:
		// Transport: each /mcp tool call is fenced by the tool table and its
		// REST dial-back by this table. Payload: the handler binds the target.
		// The live payload entries are the crew-message send
		// (authorizeWatchSend) and read-one (authorizeCrewRead's watch arm);
		// every other payload entry is pending until its handler check ships.
		return id, true
	default:
		s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_route_forbidden",
			"the watch allow-list entry for this route has no known binding and is refused",
			map[string]any{"method": r.Method, "path": r.URL.Path})
		return id, false
	}
}

// watchQueryWidening names a query parameter that widens a live read past
// the bound run, or "". include= (campaign_link, dispatch_budget) walks runs
// outside the token's own run, and chain=true is the COMPLETE feed carrying
// other runs' scope-overlap records: the same widenings a run-bound token is
// refused (runs.go parseRunIncludes, reads.go handleListRunAudit). Any
// include value and any chain=true value is refused, so the handler's own
// parse of the same r.URL.RawQuery cannot select a widening this check
// passed.
func watchQueryWidening(r *http.Request) string {
	q := r.URL.Query()
	if _, ok := q["include"]; ok {
		return "include"
	}
	for _, v := range q["chain"] {
		if v == "true" {
			return "chain=true"
		}
	}
	return ""
}

// fenceWatchRepositoryPath binds a /v0/repos/{owner}/{name}/... route to the
// seat: the two path segments (unescaped by MatchRoute, which never lets an
// escaped '/' through) joined by '/' must equal the seat's repository
// byte-exact, else 403 watch_repository_mismatch. A seat whose repository
// has three or more segments never matches.
func (s *Server) fenceWatchRepositoryPath(w http.ResponseWriter, r *http.Request, id Identity, seat *watchseat.Seat, m watchseat.Match) bool {
	owner, name := m.PathValue("owner"), m.PathValue("name")
	if owner == "" || name == "" || owner+"/"+name != seat.Repository {
		s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_repository_mismatch",
			"a watch seat may read only its own repository "+strconv.Quote(seat.Repository), nil)
		return false
	}
	return true
}

// fenceWatchRun binds a {run_id} route to the seat: a run that is missing or
// in another account is 404 run_not_found (the watch does not learn it
// exists); a run of another repository is 403 watch_repository_mismatch. The
// comparison is byte-exact.
func (s *Server) fenceWatchRun(w http.ResponseWriter, r *http.Request, id Identity, seat *watchseat.Seat, raw string) bool {
	notFound := func() bool {
		s.refuseWatch(w, r, id, seat, http.StatusNotFound, "run_not_found", "run not found", nil)
		return false
	}
	runID, err := uuid.Parse(raw)
	if err != nil {
		return notFound()
	}
	rn, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if errors.Is(err, run.ErrNotFound) {
		return notFound()
	}
	if err != nil {
		s.refuseWatch(w, r, id, seat, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the run could not be read, so the watch seat's repository binding cannot be checked; retry shortly",
			map[string]any{"reason": "run_unreadable", internalCauseKey: err.Error()})
		return false
	}
	if rn.AccountID != seat.AccountID {
		return notFound()
	}
	if rn.Repo != seat.Repository {
		s.refuseWatch(w, r, id, seat, http.StatusForbidden, "watch_repository_mismatch",
			"a watch seat may read only runs of its own repository "+strconv.Quote(seat.Repository), nil)
		return false
	}
	return true
}

// refuseWatch writes the refusal and its watch_action_refused row. bearerAuth
// has not yet put the identity on the context, so writeError's 403 hook
// cannot see it: this explicit record is the ONE row for the refusal.
func (s *Server) refuseWatch(w http.ResponseWriter, r *http.Request, id Identity, seat *watchseat.Seat, status int, code, msg string, details map[string]any) {
	s.writeError(w, r, status, code, msg, details)
	acct := id.AccountID
	if seat != nil {
		acct = seat.AccountID
	}
	s.appendWatchRefusal(r, id.Subject, seat, acct, code, details)
}

// recordWatchRefusal is writeError's 403 hook: a handler-level (or /mcp
// gate) 403 served to a watch identity already on the context also writes a
// watch_action_refused row. Best-effort; never alters the response.
func (s *Server) recordWatchRefusal(r *http.Request, code string, details map[string]any) {
	id := IdentityFrom(r.Context())
	if !watchseat.IsSubject(id.Subject) {
		return
	}
	var seat *watchseat.Seat
	if st, ok := watchSeatFrom(r.Context()); ok {
		seat = &st
	}
	s.appendWatchRefusal(r, id.Subject, seat, id.AccountID, code, details)
}

func (s *Server) appendWatchRefusal(r *http.Request, subject string, seat *watchseat.Seat, accountID, code string, details map[string]any) {
	if s.cfg.AuditRepo == nil {
		return
	}
	body := map[string]any{
		"seat_subject": subject,
		"method":       r.Method,
		"path":         r.URL.Path,
		"code":         code,
	}
	if seat != nil {
		body["seat_id"] = seat.ID
		body["generation"] = seat.Generation
		body["repository"] = seat.Repository
	}
	for _, k := range []string{"grant", "tool", "required_scope", "query"} {
		if v, ok := details[k]; ok && v != "" {
			body[k] = v
		}
	}
	payload, _ := json.Marshal(body)
	actor := audit.ActorAgent
	if _, err := s.cfg.AuditRepo.AppendGlobalChained(context.WithoutCancel(r.Context()), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: auditWatchActionRefused,
		ActorKind: &actor, ActorSubject: &subject, Payload: payload,
		AccountID: parseAccountUUID(accountID),
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "watch refusal: audit append failed",
			slog.String("seat_subject", subject), slog.String("code", code), slog.String("error", err.Error()))
	}
}

// authorizeWatchMCPTool is authorizeMCPToolCall's watch rung: a watch
// identity may call only the tools on the watch tool table. Unlisted is 403
// watch_tool_forbidden, a grant not held watch_grant_not_held, a pending tool
// watch_verb_unavailable — each before the tool registry is built, each
// recorded by writeError's 403 hook (the identity is on the context here).
// The tool's REST dial-back carries the same bearer through the REST fence.
func (s *Server) authorizeWatchMCPTool(w http.ResponseWriter, r *http.Request, id Identity, name string) bool {
	if !watchseat.IsSubject(id.Subject) {
		return true
	}
	seat, hasSeat := watchSeatFrom(r.Context())
	t, ok := watchseat.MatchTool(name)
	if !ok || !hasSeat {
		s.writeError(w, r, http.StatusForbidden, "watch_tool_forbidden",
			"a watch seat may call only the tools on the watch allow-list; tool "+strconv.Quote(name)+" is refused",
			map[string]any{"tool": name})
		return false
	}
	if t.Grant != "" && !seat.Holds(t.Grant) {
		s.writeError(w, r, http.StatusForbidden, "watch_grant_not_held",
			"this watch seat was not granted "+strconv.Quote(t.Grant)+" at attach",
			map[string]any{"tool": name, "grant": t.Grant})
		return false
	}
	if t.Status != watchseat.StatusLive {
		s.writeError(w, r, http.StatusForbidden, "watch_verb_unavailable",
			"this watch verb is not available yet; a later release enables it",
			map[string]any{"tool": name, "grant": t.Grant})
		return false
	}
	return true
}

// watchRetireOutcome reports what one retirement did. Retired is true only
// when THIS call retired the row (an already-retired row is AlreadyRetired).
// TokenRevoked states whether the revoke of the seat's own token persisted.
type watchRetireOutcome struct {
	Seat           watchseat.Seat
	Retired        bool
	AlreadyRetired bool
	RetireErr      error
	TokenRevoked   bool
	RevokeErr      error
}

// retireWatchSeat retires seat (reason, by, note), revokes exactly the seat's
// own token_id and appends watch_seat_retired. Shared by the lazy captain
// check and the lifecycle routes. The revoke runs even when the row was
// already retired or the retire failed, so a token never outlives a seat a
// caller decided to retire. extra adds payload keys (the captain hook's
// captain_event_sequence). Pass a context detached from request
// cancellation.
func (s *Server) retireWatchSeat(ctx context.Context, seat watchseat.Seat, reason, by, note string, extra map[string]any) watchRetireOutcome {
	out := watchRetireOutcome{Seat: seat}
	retired, err := s.cfg.WatchSeatRepo.Retire(ctx, seat.AccountID, seat.ID, watchseat.RetireParams{Reason: reason, By: by, Note: note})
	switch {
	case err == nil:
		out.Seat, out.Retired = retired, true
	case errors.Is(err, watchseat.ErrSeatRetired):
		out.Seat, out.AlreadyRetired = retired, true
	default:
		out.RetireErr = err
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch seat retirement: retire failed",
			slog.String("seat_id", seat.ID), slog.String("error", err.Error()))
	}
	return s.completeWatchSeatRetirement(ctx, out, by, extra)
}

// completeWatchSeatRetirement revokes exactly out.Seat.TokenID (never a
// ListForSubject sweep: watch/<repository> names a seat in every account
// partition) and, when out.Retired, appends watch_seat_retired stating
// whether the revoke persisted. The captain hook calls it after RetireLive.
func (s *Server) completeWatchSeatRetirement(ctx context.Context, out watchRetireOutcome, by string, extra map[string]any) watchRetireOutcome {
	seat := out.Seat
	if tid, err := uuid.Parse(seat.TokenID); err != nil {
		out.RevokeErr = err
	} else if _, err := s.cfg.APITokenRepo.Revoke(ctx, tid, seat.Subject()); err != nil {
		out.RevokeErr = err
	} else {
		out.TokenRevoked = true
	}
	if out.RevokeErr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "watch seat retirement: revoke failed",
			slog.String("seat_id", seat.ID), slog.String("token_id", seat.TokenID), slog.String("error", out.RevokeErr.Error()))
	}
	if !out.Retired || s.cfg.AuditRepo == nil {
		return out
	}
	body := map[string]any{
		"seat_id":       seat.ID,
		"generation":    seat.Generation,
		"repository":    seat.Repository,
		"seat_subject":  seat.Subject(),
		"reason":        seat.RetiredReason,
		"retired_by":    by,
		"token_id":      seat.TokenID,
		"token_revoked": out.TokenRevoked,
	}
	if seat.RetireNote != "" {
		body["note"] = seat.RetireNote
	}
	for k, v := range extra {
		body[k] = v
	}
	payload, _ := json.Marshal(body)
	actor := audit.ActorSystem
	var subject *string
	if by != "system" {
		actor = actorKindForSubject(by)
		subject = &by
	}
	if _, err := s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: auditWatchSeatRetired,
		ActorKind: &actor, ActorSubject: subject, Payload: payload,
		AccountID: parseAccountUUID(seat.AccountID),
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch seat retirement: audit append failed",
			slog.String("seat_id", seat.ID), slog.String("error", err.Error()))
	}
	return out
}
