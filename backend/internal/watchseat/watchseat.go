// Package watchseat defines the ADR-151 D1/D2 officer-of-the-watch seat
// (E116.2 / #5711): the watch/<repository> token subject grammar, the D2(a)-(e)
// grant names and their dependency, the pinned scope profile, the route and
// /mcp tool allow-lists that fence a watch token, and (store.go) the pgx store
// over the watch_seats table with the WithLiveSeat retirement-race primitive.
// This file is standard library only, so the server, `fishhawkd token migrate`
// and the verb items that follow share ONE definition of what a watch seat
// may do. Long-form contract: README.md.
package watchseat

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"sync"
)

// SubjectPrefix is the token-subject prefix every watch seat token carries.
const SubjectPrefix = "watch/"

// MaxRepositoryLen bounds the <repository> of a watch/<repository> subject.
const MaxRepositoryLen = 255

// ErrInvalidSubject is returned for a subject that carries the watch prefix
// but not a valid watch/<repository>.
var ErrInvalidSubject = errors.New("watchseat: invalid watch subject")

// ErrInvalidRepository is returned for a repository outside the grammar.
var ErrInvalidRepository = errors.New("watchseat: invalid repository")

// IsSubject reports whether subject is a watch subject. It is a PREFIX match
// on purpose: a malformed watch/ subject is still a watch, so it is
// classified as an agent and refused, never treated as a human.
func IsSubject(subject string) bool {
	return strings.HasPrefix(subject, SubjectPrefix)
}

// ParseSubject returns the <repository> of a valid watch/<repository>
// subject, byte-exact (SubjectFor(ParseSubject(s)) == s).
func ParseSubject(subject string) (string, error) {
	repo, ok := strings.CutPrefix(subject, SubjectPrefix)
	if !ok {
		return "", fmt.Errorf("%w: %q lacks the %q prefix", ErrInvalidSubject, subject, SubjectPrefix)
	}
	if err := ValidateRepository(repo); err != nil {
		return "", fmt.Errorf("%w: %q: %v", ErrInvalidSubject, subject, err)
	}
	return repo, nil
}

// SubjectFor renders the subject for repository, validating it.
func SubjectFor(repository string) (string, error) {
	if err := ValidateRepository(repository); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidSubject, err)
	}
	return SubjectPrefix + repository, nil
}

// ValidateRepository reports whether repository is two or more
// '/'-separated segments of [A-Za-z0-9._-], with no empty, '.' or '..'
// segment, at most MaxRepositoryLen bytes. Two or more segments admit a
// GitLab nested group (group/sub/project) as well as owner/name. The
// watch_seats_repository_check CHECK (migration 0123) is the same grammar.
func ValidateRepository(repository string) error {
	if repository == "" {
		return fmt.Errorf("%w: empty", ErrInvalidRepository)
	}
	if len(repository) > MaxRepositoryLen {
		return fmt.Errorf("%w: exceeds %d characters", ErrInvalidRepository, MaxRepositoryLen)
	}
	segs := strings.Split(repository, "/")
	if len(segs) < 2 {
		return fmt.Errorf("%w: %q needs at least two '/'-separated segments", ErrInvalidRepository, repository)
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: %q has an empty, '.' or '..' segment", ErrInvalidRepository, repository)
		}
		for _, r := range seg {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			default:
				return fmt.Errorf("%w: %q contains %q (allowed: A-Z a-z 0-9 . _ - and '/' between segments)", ErrInvalidRepository, repository, r)
			}
		}
	}
	return nil
}

// The ADR-151 D2(a)-(e) grant names. A seat holds a subset, fixed at attach.
const (
	// GrantHoldDispatch is D2(a): hold a run's dispatch.
	GrantHoldDispatch = "hold_dispatch"
	// GrantAllStop is D2(b): the repository all-stop.
	GrantAllStop = "all_stop"
	// GrantPromotion is D2(c): promote a queued stage or merge-queue entry.
	GrantPromotion = "promotion"
	// GrantMaintenanceWindow is D2(d): open a maintenance window. It requires
	// GrantAllStop.
	GrantMaintenanceWindow = "maintenance_window"
	// GrantVerificationJobs is D2(e): request verification jobs, under the
	// seat's spend cap.
	GrantVerificationJobs = "verification_jobs"
)

// GrantNames returns the five grant names in D2 order (a fresh slice per
// call).
func GrantNames() []string {
	return []string{GrantHoldDispatch, GrantAllStop, GrantPromotion, GrantMaintenanceWindow, GrantVerificationJobs}
}

// grantRequires maps a grant to the grant it requires. The
// watch_seats_grant_dependency_check CHECK is the same rule.
var grantRequires = map[string]string{
	GrantMaintenanceWindow: GrantAllStop,
}

// Requires returns the grant that grant requires, or "" when it has none.
func Requires(grant string) string {
	return grantRequires[grant]
}

// Grant validation sentinels; a *GrantError wraps exactly one.
var (
	ErrUnknownGrant         = errors.New("watchseat: unknown grant")
	ErrDuplicateGrant       = errors.New("watchseat: duplicate grant")
	ErrGrantDependencyUnmet = errors.New("watchseat: grant dependency unmet")
)

// GrantError names the grant a validation refused and, for
// ErrGrantDependencyUnmet, the grant it requires.
type GrantError struct {
	Err      error
	Grant    string
	Requires string
}

func (e *GrantError) Error() string {
	if e.Requires != "" {
		return fmt.Sprintf("%v: %q requires %q", e.Err, e.Grant, e.Requires)
	}
	return fmt.Sprintf("%v: %q", e.Err, e.Grant)
}

// Unwrap returns the sentinel.
func (e *GrantError) Unwrap() error { return e.Err }

// ValidateGrant reports whether names is a valid grant: every name is one of
// GrantNames(), none repeats, and every grant's requirement is also granted.
// An empty grant is valid (a read-only seat). The error is a *GrantError.
func ValidateGrant(names []string) error {
	known := map[string]bool{}
	for _, g := range GrantNames() {
		known[g] = true
	}
	seen := map[string]bool{}
	for _, g := range names {
		if !known[g] {
			return &GrantError{Err: ErrUnknownGrant, Grant: g}
		}
		if seen[g] {
			return &GrantError{Err: ErrDuplicateGrant, Grant: g}
		}
		seen[g] = true
	}
	for _, g := range names {
		if req := grantRequires[g]; req != "" && !seen[req] {
			return &GrantError{Err: ErrGrantDependencyUnmet, Grant: g, Requires: req}
		}
	}
	return nil
}

// Holds reports whether grant is in names.
func Holds(names []string, grant string) bool {
	for _, g := range names {
		if g == grant {
			return true
		}
	}
	return false
}

// Delay threshold bounds for GrantHoldDispatch, in minutes (ADR-151 D2: "a
// few hours by default, set at attach"). The watch_seats_delay_threshold_check
// CHECK carries the same bounds.
const (
	DefaultDelayThresholdMinutes = 240
	MinDelayThresholdMinutes     = 15
	MaxDelayThresholdMinutes     = 10080
)

// Parameter names, as the attach request and the seat record name them.
const (
	ParamSpendCapUSD           = "spend_cap_usd"
	ParamDelayThresholdMinutes = "delay_threshold_minutes"
)

// Parameter validation sentinels; a *ParameterError wraps exactly one.
var (
	ErrParameterRequired   = errors.New("watchseat: parameter required by grant")
	ErrParameterNotGranted = errors.New("watchseat: parameter of an ungranted grant")
	ErrParameterOutOfRange = errors.New("watchseat: parameter out of range")
)

// ParameterError names the parameter a validation refused and its grant.
type ParameterError struct {
	Err       error
	Parameter string
	Grant     string
}

func (e *ParameterError) Error() string {
	return fmt.Sprintf("%v: %s (grant %q)", e.Err, e.Parameter, e.Grant)
}

// Unwrap returns the sentinel.
func (e *ParameterError) Unwrap() error { return e.Err }

// ValidateParameters checks the seat parameters as they will be STORED: the
// spend cap is present exactly when GrantVerificationJobs is granted and is a
// finite value >= 0; the delay threshold is present exactly when
// GrantHoldDispatch is granted and is within [MinDelayThresholdMinutes,
// MaxDelayThresholdMinutes]. A caller applying DefaultDelayThresholdMinutes
// does so before calling. The watch_seats spend-cap and delay-threshold
// CHECKs are the same rule. The error is a *ParameterError.
func ValidateParameters(grants []string, spendCapUSD *float64, delayThresholdMinutes *int) error {
	switch held := Holds(grants, GrantVerificationJobs); {
	case held && spendCapUSD == nil:
		return &ParameterError{Err: ErrParameterRequired, Parameter: ParamSpendCapUSD, Grant: GrantVerificationJobs}
	case !held && spendCapUSD != nil:
		return &ParameterError{Err: ErrParameterNotGranted, Parameter: ParamSpendCapUSD, Grant: GrantVerificationJobs}
	case held && (math.IsNaN(*spendCapUSD) || math.IsInf(*spendCapUSD, 0) || *spendCapUSD < 0):
		return &ParameterError{Err: ErrParameterOutOfRange, Parameter: ParamSpendCapUSD, Grant: GrantVerificationJobs}
	}
	switch held := Holds(grants, GrantHoldDispatch); {
	case held && delayThresholdMinutes == nil:
		return &ParameterError{Err: ErrParameterRequired, Parameter: ParamDelayThresholdMinutes, Grant: GrantHoldDispatch}
	case !held && delayThresholdMinutes != nil:
		return &ParameterError{Err: ErrParameterNotGranted, Parameter: ParamDelayThresholdMinutes, Grant: GrantHoldDispatch}
	case held && (*delayThresholdMinutes < MinDelayThresholdMinutes || *delayThresholdMinutes > MaxDelayThresholdMinutes):
		return &ParameterError{Err: ErrParameterOutOfRange, Parameter: ParamDelayThresholdMinutes, Grant: GrantHoldDispatch}
	}
	return nil
}

// Retire reasons. The watch_seats_retired_reason_check CHECK is this set.
const (
	ReasonCaptainAssigned     = "captain_assigned"
	ReasonCaptainClaimed      = "captain_claimed"
	ReasonCaptainRelinquished = "captain_relinquished"
	// ReasonCaptainChanged is the lazy per-request retirement: the captain
	// record no longer names the seat's (captain_subject, captain_sequence).
	ReasonCaptainChanged = "captain_changed"
	// ReasonRetiredByHuman is POST /v0/watch-seats/retire.
	ReasonRetiredByHuman = "retired_by_human"
	// ReasonAttachWithdrawn is an attach that could not be completed (its
	// audit append failed, or the captain changed under it).
	ReasonAttachWithdrawn = "attach_withdrawn"
)

// RetireReasons returns the closed set of retire reasons (a fresh slice).
func RetireReasons() []string {
	return []string{
		ReasonCaptainAssigned, ReasonCaptainClaimed, ReasonCaptainRelinquished,
		ReasonCaptainChanged, ReasonRetiredByHuman, ReasonAttachWithdrawn,
	}
}

// ValidRetireReason reports whether reason is in RetireReasons().
func ValidRetireReason(reason string) bool {
	for _, r := range RetireReasons() {
		if r == reason {
			return true
		}
	}
	return false
}

// ProofBasisInterimCaptainCredential is the proof basis of an attach made by
// the sitting captain's own human write:approvals bearer: the interim ADR-151
// D1 path, recorded unproven until ADR-148 Direction (e).
const ProofBasisInterimCaptainCredential = "interim_captain_credential"

// The pinned watch scope profile: read runs and their audit chain, and send
// crew messages (E116.4 / #5713, ADR-151 D7; the first-officer seat
// precedent, ADR-089). write:messages admits only the crew-message send: the
// route table below and the handler's watch lane confine it to a notice or
// an escalation, to captain or operator, anchored inside the seat's
// repository. write:runs (E116.5 / #5714, ADR-151 D2(a)) admits only POST
// /v0/runs/{run_id}/dispatch-hold under the hold_dispatch grant: every other
// write:runs route is off the route table and refused watch_route_forbidden.
// Later E116 items widen the profile together with flipping their route
// entries live.
const (
	ScopeReadRuns      = "read:runs"
	ScopeReadAudit     = "read:audit"
	ScopeWriteMessages = "write:messages"
	ScopeWriteRuns     = "write:runs"
)

// Scopes returns the fixed watch scope profile. A fresh slice per call, so no
// caller can widen the profile for every other caller by appending.
func Scopes() []string {
	return []string{ScopeReadRuns, ScopeReadAudit, ScopeWriteMessages, ScopeWriteRuns}
}

// ClampScopes returns in ∩ Scopes(), in in's order with duplicates dropped.
func ClampScopes(in []string) []string {
	allowed := map[string]bool{}
	for _, sc := range Scopes() {
		allowed[sc] = true
	}
	out := make([]string, 0, len(allowed))
	for _, sc := range in {
		if allowed[sc] {
			out = append(out, sc)
			allowed[sc] = false
		}
	}
	return out
}

// OutsideProfile returns the members of requested that are not in Scopes(),
// in requested's order. A watch token stored with any of them is over-scoped
// and refused, not silently clamped.
func OutsideProfile(requested []string) []string {
	allowed := map[string]bool{}
	for _, sc := range Scopes() {
		allowed[sc] = true
	}
	var out []string
	for _, sc := range requested {
		if !allowed[sc] {
			out = append(out, sc)
		}
	}
	return out
}

// Status is an allow-list entry's state.
type Status string

const (
	// StatusLive entries are served (after the grant and binding checks).
	StatusLive Status = "live"
	// StatusPending entries belong to a grant verb a later E116 item ships.
	// They are refused watch_verb_unavailable for EVERY seat until that item
	// flips them live together with its handler guardrails.
	StatusPending Status = "pending"
)

// Binding names how the fence binds a route's target to the seat's
// repository.
type Binding string

const (
	// BindingRunPath means the {run_id} path segment names a run that must be in
	// the seat's account and repository.
	BindingRunPath Binding = "run_path"
	// BindingRepositoryQuery means the `repository` query parameter must equal the
	// seat's repository.
	BindingRepositoryQuery Binding = "repository_query"
	// BindingRepositoryPath means the {owner} and {name} path segments, joined
	// by '/', must equal the seat's repository byte-exact (the D3 reads under
	// /v0/repos/{owner}/{name}/..., #5845). A seat whose repository has three
	// or more segments (a GitLab nested group) cannot match these two-segment
	// routes.
	BindingRepositoryPath Binding = "repository_path"
	// BindingTransport means the route is a transport (POST /mcp); each tool call
	// is fenced by the tool table and its REST dial-back by this table.
	BindingTransport Binding = "transport"
	// BindingPayload means the target is resolved by the handler from its request
	// (the body's anchor, the stored row, or the stage's run), so the fence
	// cannot bind it. Such an entry may flip live only together with a
	// handler-side repository check: POST /v0/crew-messages is bound by
	// authorizeWatchSend, GET /v0/crew-messages/{sequence} by
	// authorizeCrewRead's watch arm (server/watch_crew_message.go,
	// server/crewmessage.go), and POST /v0/stages/{stage_id}/concurrency/promote
	// by the promotion arm's stage precheck, which resolves the stage's run
	// and refuses another repository 403 watch_repository_mismatch
	// (server/watch_promotion.go watchStagePrecheck, #6019). The three
	// all-stop routes (pending, #6185) are bound by watchAllStopRepoBound,
	// which refuses a repo (query or body) other than the seat's own 403
	// watch_repository_mismatch (server/repository_all_stop_watch.go).
	BindingPayload Binding = "payload"
)

// Route is one allow-list entry.
type Route struct {
	Method  string
	Pattern string
	// Grant is the grant the route needs; empty means every seat may call it.
	Grant   string
	Status  Status
	Binding Binding
}

// String renders "METHOD /pattern".
func (r Route) String() string { return r.Method + " " + r.Pattern }

// routes is the closed set of REST routes a watch subject may reach. Every
// other route is refused 403 watch_route_forbidden before its handler.
// Widening it, or flipping an entry live, is a reviewed contract change:
// update README.md and the pin in watchseat_test.go together.
var routes = []Route{
	{Method: "GET", Pattern: "/v0/runs/{run_id}", Status: StatusLive, Binding: BindingRunPath},
	{Method: "GET", Pattern: "/v0/runs/{run_id}/stages", Status: StatusLive, Binding: BindingRunPath},
	{Method: "GET", Pattern: "/v0/runs/{run_id}/audit", Status: StatusLive, Binding: BindingRunPath},
	{Method: "GET", Pattern: "/v0/watch-seats", Status: StatusLive, Binding: BindingRepositoryQuery},
	// The watch's own D3 reads (#5845), bound to the path's owner/name. The
	// handler confines a watch subject to the seat's repository as well
	// (authorizeWatchRead), so the body carries only that repository's rows.
	{Method: "GET", Pattern: "/v0/repos/{owner}/{name}/watch-status", Status: StatusLive, Binding: BindingRepositoryPath},
	{Method: "GET", Pattern: "/v0/repos/{owner}/{name}/watch-events", Status: StatusLive, Binding: BindingRepositoryPath},
	{Method: "POST", Pattern: "/mcp", Status: StatusLive, Binding: BindingTransport},
	// The crew-message lane (E116.4 / #5713, ADR-151 D2/D7). The send and the
	// read-one are bound by their handlers (payload); the list is bound here to
	// ?repository=<seat repository>, which is also its anchor filter. Respond,
	// escalation-decision and convert-to-concern stay withheld.
	{Method: "POST", Pattern: "/v0/crew-messages", Status: StatusLive, Binding: BindingPayload},
	{Method: "GET", Pattern: "/v0/crew-messages", Status: StatusLive, Binding: BindingRepositoryQuery},
	{Method: "GET", Pattern: "/v0/crew-messages/{sequence}", Status: StatusLive, Binding: BindingPayload},
	// The watch-set dispatch hold (E116.5 / #5714, ADR-151 D2(a)): the only
	// write:runs route a watch seat reaches. The handler's watch arm (setter
	// generation, release condition, evidence, lineage, ownership) commits
	// under the live seat (server/run_dispatch_hold_watch.go).
	{Method: "POST", Pattern: "/v0/runs/{run_id}/dispatch-hold", Grant: GrantHoldDispatch, Status: StatusLive, Binding: BindingRunPath},
	// The watch promotion verbs (E5715.1 / #6019, ADR-151 D2(c)). Each
	// handler's watch arm (in-flight pass, latest non-agent or unrecorded
	// promotion, cross-repository waiter, held verify pass, grant) decides
	// inside the store's transaction and commits under the live seat
	// (server/watch_promotion.go). The stage route is payload bound: the arm
	// binds the stage's run to the seat's repository.
	{Method: "POST", Pattern: "/v0/stages/{stage_id}/concurrency/promote", Grant: GrantPromotion, Status: StatusLive, Binding: BindingPayload},
	{Method: "POST", Pattern: "/v0/runs/{run_id}/merge-queue/promote", Grant: GrantPromotion, Status: StatusLive, Binding: BindingRunPath},
	// The watch repository all stop (#6185, ADR-151 D2(b)/D5): PENDING until
	// #6186 flips them live with the charter-lease ordering and the captain
	// page. The handlers' watch arm (server/repository_all_stop_watch.go)
	// binds the request's repo (query or body) to the seat's repository
	// (403 watch_repository_mismatch), so the binding is payload.
	{Method: "GET", Pattern: "/v0/all-stop", Grant: GrantAllStop, Status: StatusPending, Binding: BindingPayload},
	{Method: "POST", Pattern: "/v0/all-stop/engage", Grant: GrantAllStop, Status: StatusPending, Binding: BindingPayload},
	{Method: "POST", Pattern: "/v0/all-stop/release", Grant: GrantAllStop, Status: StatusPending, Binding: BindingPayload},
	{Method: "POST", Pattern: "/v0/specialist-jobs", Grant: GrantVerificationJobs, Status: StatusPending, Binding: BindingPayload},
}

// Routes returns the route allow-list (a fresh slice per call).
func Routes() []Route {
	return append([]Route(nil), routes...)
}

// Match is a matched route and its path parameters.
type Match struct {
	Route  Route
	params map[string]string
}

// PathValue returns the unescaped value of the {name} segment, or "".
func (m Match) PathValue(name string) string { return m.params[name] }

// MatchRoute returns the allow-list entry that method and escapedPath (the
// request's URL.EscapedPath(), no query) match. Segments split on "/" as
// http.ServeMux splits them: a {name} segment matches one non-empty segment,
// a literal segment must equal the unescaped segment. A trailing slash, an
// empty or dot segment, an escaped slash or an unparseable escape never
// matches, and the method must match exactly (HEAD is not GET): it fails
// closed. The rules are hostdispatcher.RouteAllowed's.
func MatchRoute(method, escapedPath string) (Match, bool) {
	segs, ok := splitPath(escapedPath)
	if !ok {
		return Match{}, false
	}
	for _, rt := range routes {
		if rt.Method != method {
			continue
		}
		want, _ := splitPath(rt.Pattern)
		if len(want) != len(segs) {
			continue
		}
		params := map[string]string{}
		match := true
		for i, w := range want {
			if strings.HasPrefix(w, "{") && strings.HasSuffix(w, "}") {
				params[w[1:len(w)-1]] = segs[i]
				continue
			}
			if w != segs[i] {
				match = false
				break
			}
		}
		if match {
			return Match{Route: rt, params: params}, true
		}
	}
	return Match{}, false
}

func splitPath(p string) ([]string, bool) {
	if !strings.HasPrefix(p, "/") {
		return nil, false
	}
	raw := strings.Split(p[1:], "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		u, err := url.PathUnescape(seg)
		if err != nil || u == "" || u == "." || u == ".." || strings.Contains(u, "/") {
			return nil, false
		}
		out = append(out, u)
	}
	return out, true
}

// Tool is one /mcp tool allow-list entry.
type Tool struct {
	Name string
	// Grant is the grant the tool needs; empty means every seat may call it.
	Grant  string
	Status Status
}

// tools is the closed set of /mcp tools a watch subject may call. A tool is
// live only if every REST route it dials is a live route entry:
// fishhawk_list_audit dials GET /v0/runs/{run_id}/audit and nothing else
// (mcpserver registerListAudit); fishhawk_get_watch_status dials GET
// /v0/repos/{owner}/{name}/watch-status; fishhawk_await_watch_events dials GET
// /v0/repos/{owner}/{name}/watch-events; fishhawk_send_crew_message dials POST
// /v0/crew-messages; fishhawk_read_crew_messages dials GET
// /v0/crew-messages?repository= and GET /v0/crew-messages/{sequence} (#5845);
// fishhawk_hold_dispatch dials POST /v0/runs/{run_id}/dispatch-hold and
// nothing else (#5714); fishhawk_promote_queued_stage dials POST
// /v0/stages/{stage_id}/concurrency/promote and, for its next_action only,
// GET /v0/runs/{run_id}/stages; fishhawk_promote_merge_queue_entry dials POST
// /v0/runs/{run_id}/merge-queue/promote and nothing else (#6019);
// fishhawk_all_stop dials GET /v0/all-stop, POST /v0/all-stop/engage and POST
// /v0/all-stop/release and nothing else, and is PENDING with those routes
// (#6185) until #6186 flips them live together.
// A read_crew_messages listing by run_id, issue_ref or decision_record_id
// dials GET /v0/crew-messages without the seat's ?repository=, so the fence
// refuses it watch_repository_mismatch. fishhawk_get_run_status is NOT listed: it
// also reads the cross-chain audit and other routes outside the list.
// fishhawk_request_specialist_job is NOT listed, and stays off even when
// verification_jobs flips live: it spawns a runner on the daemon host, as for
// the first-officer seat.
var tools = []Tool{
	{Name: "fishhawk_list_audit", Status: StatusLive},
	{Name: "fishhawk_get_watch_status", Status: StatusLive},
	{Name: "fishhawk_await_watch_events", Status: StatusLive},
	{Name: "fishhawk_send_crew_message", Status: StatusLive},
	{Name: "fishhawk_read_crew_messages", Status: StatusLive},
	{Name: "fishhawk_hold_dispatch", Grant: GrantHoldDispatch, Status: StatusLive},
	{Name: "fishhawk_promote_queued_stage", Grant: GrantPromotion, Status: StatusLive},
	{Name: "fishhawk_promote_merge_queue_entry", Grant: GrantPromotion, Status: StatusLive},
	{Name: "fishhawk_all_stop", Grant: GrantAllStop, Status: StatusPending},
}

// pendingTestTools holds the entries PresentPendingToolForTest presented.
var pendingTestTools struct {
	sync.RWMutex
	tools []Tool
}

// Tools returns the /mcp tool allow-list (a fresh slice per call), followed
// by any entry a test presented through PresentPendingToolForTest.
func Tools() []Tool {
	out := append([]Tool(nil), tools...)
	pendingTestTools.RLock()
	defer pendingTestTools.RUnlock()
	return append(out, pendingTestTools.tools...)
}

// MatchTool returns the tool allow-list entry named name (exact match).
func MatchTool(name string) (Tool, bool) {
	for _, t := range Tools() {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// ErrPendingToolSeam is PresentPendingToolForTest's refusal.
var ErrPendingToolSeam = errors.New("watchseat: the pending-tool seam presents only a new grant-tagged tool")

// PresentPendingToolForTest is a TEST-ONLY seam (approval condition L1 of
// #6019): it keeps the /mcp gate's pending branch
// (server/watch_seat_identity.go authorizeWatchMCPTool, Status != StatusLive
// answers watch_verb_unavailable) a behavioural vehicle whatever the real
// table holds. fishhawk_all_stop is the one real pending tool since #6185;
// once #6186 flips it live none may be pending, and the probe still covers
// the branch. server's TestWatchSeat_MCPPendingToolGate drives every real
// pending tool and the probe through the gate. It appends a PENDING entry
// for name under grant until the returned restore runs. It can never make a
// tool live or shadow a listed one: the entry is always StatusPending, the
// grant must be a known grant (a pending entry always names one), and a name
// already on the list is refused ErrPendingToolSeam. Production code never
// calls it.
func PresentPendingToolForTest(name, grant string) (restore func(), err error) {
	if name == "" || !Holds(GrantNames(), grant) {
		return nil, ErrPendingToolSeam
	}
	if _, ok := MatchTool(name); ok {
		return nil, ErrPendingToolSeam
	}
	entry := Tool{Name: name, Grant: grant, Status: StatusPending}
	pendingTestTools.Lock()
	pendingTestTools.tools = append(pendingTestTools.tools, entry)
	pendingTestTools.Unlock()
	return func() {
		pendingTestTools.Lock()
		defer pendingTestTools.Unlock()
		for i, t := range pendingTestTools.tools {
			if t == entry {
				pendingTestTools.tools = append(pendingTestTools.tools[:i:i], pendingTestTools.tools[i+1:]...)
				return
			}
		}
	}, nil
}
