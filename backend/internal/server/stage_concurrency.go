package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// Local stage concurrency groups (#3964 / ADR-087): the server half. The
// host-dispatch spawn marker (host_dispatch.go) asks Config.Concurrency for a
// slot before it moves a GROUPED host-dispatched stage to dispatched; a stage
// that cannot get one is QUEUED (409 concurrency_slot_queued, stage untouched
// at awaiting_host_dispatch). The stage reads project the slot state as the
// `concurrency` block. An operator can promote a queued waiter to the front
// of its group (stage_concurrency_promote.go, #4191), and the marker
// auto-promotes an expedited campaign hotfix's implement waiter through the
// same core (campaign_dispatch_hold.go, #4234). The slot store's
// contract (atomicity, FIFO except a promoted waiter, derived holders,
// tenancy) is backend/internal/concurrency/README.md.

// Audit categories (registered in audit/categories.go). INTERNAL and
// best-effort; deliberately NOT issue-thread activity categories.
const (
	// CategoryStageConcurrencyQueued is written once per queue episode, when
	// the marker queues a grouped stage (Admission.NewlyQueued).
	CategoryStageConcurrencyQueued = "stage_concurrency_queued"
	// CategoryStageConcurrencyAdmitted is written on every grouped admission.
	CategoryStageConcurrencyAdmitted = "stage_concurrency_admitted"
	// CategoryStageConcurrencyPromoted is written when an operator promotes a
	// queued waiter (#4191, stage_concurrency_promote.go), or when the marker
	// auto-promotes an expedited campaign hotfix's implement waiter under the
	// system actor (#4234, campaign_dispatch_hold.go), or when the marker
	// promotes a live merge-queue head's verify pass behind every promoted
	// waiter (ADR-094 A7, stage_concurrency_head_of_line.go). Unlike the two
	// above it is NOT best-effort: it is appended inside the promotion
	// transaction, so a failed append rolls the promotion back.
	CategoryStageConcurrencyPromoted = "stage_concurrency_promoted"
)

// Stage-block status values.
const (
	stageConcurrencyStatusQueued  = "awaiting_concurrency_slot"
	stageConcurrencyStatusHolding = "holding"
)

// hostDispatchBodyMax bounds the optional {"host", "admission_nonce",
// "capacity"} marker body; hostLabelMax is a DNS name's length bound;
// admissionNonceMax bounds the slot waiter's nonce (a UUID is 36).
const (
	hostDispatchBodyMax = 4 << 10
	hostLabelMax        = 253
	admissionNonceMax   = 64
)

// hostDispatchBody is the optional POST .../host-dispatch request body.
type hostDispatchBody struct {
	Host string `json:"host"`
	// AdmissionNonce is the MCP slot waiter's per-waiter nonce. An admission
	// records it on the held slot row and echoes it, so a waiter that lost
	// its admission response can tell its own admission from another
	// session's (concurrency README § "Admission nonce").
	AdmissionNonce string `json:"admission_nonce"`
	// Capacity is the host capacity the client sends (ADR-094 D4 as amended
	// by A2, #4241). Under ADR-094 A5 it is still VALIDATED
	// (1..concurrency.MaxLimit, else 400 field=capacity) but no longer sizes
	// admission: host:<host>:capacity takes the host's governing capacity
	// (resolveHostLimits). A value that differs from the governing one is
	// reported back as capacity_warning. Absent or JSON null sends none.
	Capacity *int `json:"capacity"`
}

// hostDispatchRequest is a parsed marker body.
type hostDispatchRequest struct {
	host  string
	nonce string
	// capacity is the body's validated capacity, nil when the body sent
	// none. It never sizes admission (ADR-094 A5); it only decides whether
	// the response carries a capacity_warning.
	capacity *int
}

// hostDispatchBodyShape names the body's keys in the decode-error message.
const hostDispatchBodyShape = `{"host": string, "admission_nonce": string, "capacity": integer}`

// parseHostDispatchBody reads the optional {"host": string, "admission_nonce":
// string, "capacity": integer} body. An absent or empty body, or an empty
// host, yields concurrency.UnknownHost (a pre-change client sends no body); an
// absent nonce yields ""; an absent or null capacity yields none. A malformed
// body, an unknown key, a host longer than hostLabelMax or one outside
// [A-Za-z0-9._-], a nonce longer than admissionNonceMax or outside
// [A-Za-z0-9-], or a capacity that is not an integer in
// 1..concurrency.MaxLimit answers 400 validation_failed (ok=false) before any
// stage read, so the stage is untouched and no slot row is written. A
// non-integer capacity (a string, a fraction, a boolean) is named as
// details.field=capacity, not body.
func (s *Server) parseHostDispatchBody(w http.ResponseWriter, r *http.Request) (req hostDispatchRequest, ok bool) {
	none := hostDispatchRequest{host: concurrency.UnknownHost}
	if r.Body == nil {
		return none, true
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, hostDispatchBodyMax))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("host-dispatch body must be at most %d bytes", hostDispatchBodyMax),
			map[string]any{"field": "body"})
		return hostDispatchRequest{}, false
	}
	if strings.TrimSpace(string(raw)) == "" {
		return none, true
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var body hostDispatchBody
	if err := dec.Decode(&body); err != nil {
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) && ute.Field == "capacity" {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				hostCapacityRangeMessage(),
				map[string]any{"field": "capacity", "error": err.Error()})
			return hostDispatchRequest{}, false
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"host-dispatch body must be a JSON object "+hostDispatchBodyShape,
			map[string]any{"field": "body", "error": err.Error()})
		return hostDispatchRequest{}, false
	}
	if body.AdmissionNonce != "" && !validAdmissionNonce(body.AdmissionNonce) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("admission_nonce must be 1..%d characters from [A-Za-z0-9-]", admissionNonceMax),
			map[string]any{"field": "admission_nonce"})
		return hostDispatchRequest{}, false
	}
	if body.Capacity != nil && (*body.Capacity < 1 || *body.Capacity > concurrency.MaxLimit) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			hostCapacityRangeMessage(),
			map[string]any{"field": "capacity"})
		return hostDispatchRequest{}, false
	}
	req = hostDispatchRequest{host: body.Host, nonce: body.AdmissionNonce, capacity: body.Capacity}
	if body.Host == "" {
		req.host = concurrency.UnknownHost
		return req, true
	}
	if !validHostLabel(body.Host) {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("host must be 1..%d characters from [A-Za-z0-9._-]", hostLabelMax),
			map[string]any{"field": "host"})
		return hostDispatchRequest{}, false
	}
	return req, true
}

// hostCapacityRangeMessage is the 400 message for a capacity outside the
// accepted range or of the wrong JSON type.
func hostCapacityRangeMessage() string {
	return fmt.Sprintf("capacity must be an integer in 1..%d or omitted (it is validated but does not size admission: the host's dispatcher declaration, else fishhawkd's --default-host-capacity, else %d governs host:<host>:capacity)",
		concurrency.MaxLimit, concurrency.DefaultHostCapacity)
}

func validAdmissionNonce(n string) bool {
	if len(n) == 0 || len(n) > admissionNonceMax {
		return false
	}
	for _, c := range n {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
		default:
			return false
		}
	}
	return true
}

func validHostLabel(h string) bool {
	if len(h) == 0 || len(h) > hostLabelMax {
		return false
	}
	for _, c := range h {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// resolveStageConcurrency returns the stage's concurrency group SET (ADR-094
// D2, D4, D5 as amended by A2, #4241). Every stage that reaches the marker's
// admission arm is grouped: the set is the stage type's DEFAULT set, plus
// every declared group (add-only, deduplicated by key; a declared entry's
// limit wins on a shared key), plus one slot of the host capacity group
// host:<host>:capacity at limits.capacity: the host's GOVERNING capacity,
// which the marker resolves once per request through resolveHostLimits
// (ADR-094 A5), never the request body's capacity. Every other host-scoped
// group of the set (local-verify:<host>, host:<host>:preview-target and any
// other host:<host>:<name>) then takes its governing limit from the same
// limits (applyHostGroupLimits, ADR-094 A6 item 2); local-implement:<host>
// keeps its spec value, capped later by applyHostImplementCeiling at the host
// value (a fresh declared host_implement_limit, else fishhawkd's
// --default-host-implement-limit, ADR-154 D2). Default sets, before the
// capacity group:
//
//   - implement: local-implement:<host> at DefaultLimit.
//   - a merge-candidate verify pass: local-verify:<host> at its governing
//     verify limit (the built-in DefaultVerifyLimit on the last rung), and
//     nothing declared (below).
//   - acceptance: host:<host>:preview-target when ADR-094 Amendment A8
//     classifies the stage local (acceptanceHoldsPreviewTarget: not opted
//     into a per-stage environment, and its served egress target list is
//     empty or holds a host-local entry), so the set is {capacity,
//     preview-target}; otherwise nothing, so the set is {capacity}. The
//     default is keyed on the stage type, the served targets and the opt-in
//     alone (A8 item 3), and no declaration removes it: a declared {group:
//     preview-target, scope: host} deduplicates against it by key. No
//     repository-exclusive acceptance default exists: ADR-115 D2's was
//     withdrawn (ADR-115 Amendment A3.1), so a shared off-host environment
//     declares its own group (A3.2).
//   - plan, an agent review and every other agent stage type: nothing, so
//     the set is the capacity group alone.
//
// Declaration forms, each ADDED to the default set (ADR-094 Q5 supersedes
// ADR-087's replace rule, and A2 supersedes A1 decision 5):
//
//   - {limit: N} declares local-implement:<host> at N: it resizes the
//     implement default on an implement stage, and adds that group elsewhere.
//   - {group: X, limit: N} adds the repository group spec:<repo>:X at N.
//   - a `groups` list adds each entry through declaredGroupRequests.
//
// The spec stage is matched the same way resolveAgentTimeout matches it
// (id == stage type, else type). An absent or unparseable spec declares
// nothing, so the stage keeps its default set (a parse failure logs a WARN).
// The A8 acceptance classification deliberately selects differently: it
// reads the workflow's FIRST acceptance stage, the one execution serves.
//
// ADR-092 D3 (#4200): an implement stage carrying a LIVE merge-candidate
// verify trigger is a verify-only pass (no agent), so it resolves to
// {capacity, local-verify:<host>} BEFORE the declared lookup — a
// spec-declared implement group or limit never captures a pass, and a pass
// never queues behind full implements in local-implement:<host>. This
// deliberately keeps ADR-092 D3's host verify group instead of D5's per-base
// verify group (ADR-094 A2). No declared stage shares the pass's group:
// declaredGroupRequests refuses an entry for local-verify:<host>. See
// isMergeCandidateVerifyPass for the fallback on an unreadable trigger.
//
// A non-nil err (an entry with no canonical key, or one for a reserved host
// group; both unreachable for a validated spec) fails closed: the marker
// answers 500 and admits nothing.
func (s *Server) resolveStageConcurrency(ctx context.Context, runRow *run.Run, stage *run.Stage, host string, limits hostLimits) ([]concurrency.GroupRequest, error) {
	set, _, err := s.resolveStageConcurrencySet(ctx, runRow, stage, host, limits)
	return set, err
}

// resolveStageConcurrencySet is resolveStageConcurrency plus specSized, the
// keys of set whose limit the stage's own declaration sized (ADR-154 D3,
// #5745; read by stageGroupProvenance): the bare {limit: N} form's
// local-implement:<host>, the named shorthand's spec:<repo>:<name>, and every
// repository-scope `groups` entry. A host-scope `groups` entry never reads its
// own limit (declaredGroupRequests), so it is never spec-sized, and a
// merge-candidate verify pass declares nothing. specSized is nil when nothing
// is.
func (s *Server) resolveStageConcurrencySet(ctx context.Context, runRow *run.Run, stage *run.Stage, host string, limits hostLimits) ([]concurrency.GroupRequest, map[string]bool, error) {
	if s.isMergeCandidateVerifyPass(ctx, stage) {
		set := applyHostGroupLimits([]concurrency.GroupRequest{{Key: concurrency.VerifyGroupKey(host), Limit: concurrency.DefaultVerifyLimit}}, host, limits)
		return withHostCapacity(set, host, limits.capacity), nil, nil
	}
	var set []concurrency.GroupRequest
	var specSized map[string]bool
	if stage.Type == run.StageTypeImplement {
		set = []concurrency.GroupRequest{{Key: concurrency.DefaultGroupKey(host), Limit: concurrency.DefaultLimit}}
	}
	if stage.Type == run.StageTypeAcceptance && s.acceptanceHoldsPreviewTarget(ctx, runRow) {
		set = append(set, concurrency.GroupRequest{Key: concurrency.PreviewTargetGroupKey(host), Limit: hostScopedGroupLimit})
	}
	if decl, ok := s.declaredStageConcurrency(ctx, runRow, stage.Type); ok {
		declared, err := declaredStageGroups(decl, runRow.Repo, host)
		if err != nil {
			return nil, nil, err
		}
		set = unionGroupRequests(set, declared)
		specSized = specSizedKeys(decl, declared)
	}
	set = applyHostGroupLimits(set, host, limits)
	return withHostCapacity(set, host, limits.capacity), specSized, nil
}

// specSizedKeys marks the declared keys whose limit decl itself sized: both
// shorthand forms' single entry, and a `groups` list's repository-scope
// entries (a host-scope entry's limit is forced, declaredGroupRequests).
func specSizedKeys(decl *spec.StageConcurrency, declared []concurrency.GroupRequest) map[string]bool {
	var out map[string]bool
	for _, g := range declared {
		if len(decl.Groups) > 0 && groupScopeOf(g.Key) != string(concurrency.ScopeRepository) {
			continue
		}
		if out == nil {
			out = make(map[string]bool, len(declared))
		}
		out[g.Key] = true
	}
	return out
}

// declaredStageGroups maps one declaration form onto its group requests: the
// `groups` list through declaredGroupRequests, the named shorthand onto its
// repository group, and the bare {limit: N} onto the host implement group.
func declaredStageGroups(decl *spec.StageConcurrency, repo, host string) ([]concurrency.GroupRequest, error) {
	switch {
	case len(decl.Groups) > 0:
		return declaredGroupRequests(decl, repo, host)
	case decl.Group == "":
		return []concurrency.GroupRequest{{Key: concurrency.DefaultGroupKey(host), Limit: decl.EffectiveLimit()}}, nil
	default:
		return []concurrency.GroupRequest{{Key: concurrency.NamedGroupKey(repo, decl.Group), Limit: decl.EffectiveLimit()}}, nil
	}
}

// unionGroupRequests returns base plus every add entry, deduplicated by key:
// an add entry whose key base already holds replaces that entry's limit in
// place, so {limit: N} resizes an implement stage's default group.
func unionGroupRequests(base, add []concurrency.GroupRequest) []concurrency.GroupRequest {
	out := append([]concurrency.GroupRequest(nil), base...)
	for _, g := range add {
		i := slices.IndexFunc(out, func(o concurrency.GroupRequest) bool { return o.Key == g.Key })
		if i >= 0 {
			out[i].Limit = g.Limit
			continue
		}
		out = append(out, g)
	}
	return out
}

// withHostCapacity adds the host capacity group host:<host>:capacity at limit
// (the host's governing capacity from resolveHostLimits, ADR-094 A5) to set
// (ADR-094 D4): every stage that reaches the marker's admission arm
// holds one capacity slot. The capacity group is exempt from the store's FIFO
// rule (b) and admits on condition (a) alone, where an earlier live waiter
// reserves a slot only while it is capacity-bound: every other group of its
// set would admit it now (ADR-094 A4). A stage queued only on another group
// reserves nothing, so at capacity 3 two holding implements and any number of
// implements queued on local-implement:<host> leave one slot for a plan,
// acceptance or verify pass (concurrency README § "Host capacity group").
func withHostCapacity(set []concurrency.GroupRequest, host string, limit int) []concurrency.GroupRequest {
	return unionGroupRequests(set, []concurrency.GroupRequest{{Key: concurrency.CapacityGroupKey(host), Limit: limit}})
}

// Governing host limit sources (ADR-094 A5 item 2, A6 item 2): the
// capacity_warning `source` values, and the rung a host group's governing
// limit came from (hostLimits.groupLimit). They alias the slot store's
// limit-source vocabulary (ADR-154 D3, #5745), so one vocabulary exists.
const (
	hostCapacitySourceDeclaration      = concurrency.LimitSourceDeclaration
	hostCapacitySourceFishhawkdDefault = concurrency.LimitSourceFishhawkdDefault
	hostCapacitySourceDefault          = concurrency.LimitSourceDefault
)

// hostGroupNameVerify is local-verify:<host>'s name in host_group_limits and
// in Config.DefaultHostGroupLimits (ADR-094 A6 item 1).
const hostGroupNameVerify = "verify"

// hostLimits is one marker request's governing host admission limits.
// capacity sizes host:<host>:capacity and source names the rung it came
// from; implementLimit is a fresh DECLARED host_implement_limit, or 0 for
// none, and defaultImplement fishhawkd's valid --default-host-implement-limit
// (ADR-154 D2), or 0 for none; implementCeiling resolves the two into the host
// value that caps local-implement:<host>. declaredGroups is the same fresh
// row's valid host_group_limits entries (ADR-094 A6 rung (a)) and
// defaultGroups fishhawkd's valid --default-host-group-limit entries (rung
// (b)), each keyed by group name and nil for none; groupLimit reads them.
// declaringTokenID is the fresh exact-account heartbeat row's token id, empty
// when no fresh row was read (absent, stale, another account's, or a read
// error); hostGroupProvenance attaches it only to a group on the declaration
// rung (#5672). stale and droppedDeclaration name a declaration that did NOT
// govern (ADR-154 D3, #5745), recorded beside the fallback that did
// (ignoredDeclaration). The maps make hostLimits non-comparable.
type hostLimits struct {
	capacity         int
	source           string
	implementLimit   int
	declaringTokenID string
	// defaultImplement is Config.DefaultHostImplementLimit when it is in
	// 1..concurrency.MaxLimit, else 0. It is set on every readHostLimits
	// path, including the nil-repository, no-row, stale and read-error ones.
	defaultImplement int
	declaredGroups   map[string]int
	defaultGroups    map[string]int
	// stale is the valid declaration values of a FOUND exact-account row
	// that is NOT fresh (staleHostDeclaration), nil for none. A read error
	// sets nothing: unknown is not stale.
	stale *hostStaleDeclaration
	// droppedDeclaration reports that a FRESH row's declaration was cleared
	// at ingest (its dropped_declaration re-validates through
	// renderableDroppedDeclaration): ingest drops all three declaration
	// parts together (ADR-094 A6 item 1), so every host-ladder group of the
	// host fell back.
	droppedDeclaration bool
}

// hostStaleDeclaration is the valid declaration values a stale heartbeat row
// carried (ADR-154 D3): capacity is host_capacity, implement
// host_implement_limit (0 for none), and groups the valid host_group_limits
// entries (nil for none).
type hostStaleDeclaration struct {
	capacity  int
	implement int
	groups    map[string]int
}

// staleHostDeclaration is rec's VALID declaration values, the same validity
// the fresh path applies (validHostLimit, validHostGroupLimits), or nil when
// it carries none. Pure: the caller decides rec is found and not fresh.
func staleHostDeclaration(rec dispatcherheartbeat.Record) *hostStaleDeclaration {
	var out hostStaleDeclaration
	if v := rec.Heartbeat.HostCapacity; validHostLimit(v) {
		out.capacity = *v
	}
	if v := rec.Heartbeat.HostImplementLimit; validHostLimit(v) {
		out.implement = *v
	}
	out.groups = validHostGroupLimits(rec.Heartbeat.HostGroupLimits)
	if out.capacity == 0 && out.implement == 0 && out.groups == nil {
		return nil
	}
	return &out
}

// ignoredDeclaration is the declaration that did not govern the host-ladder
// group name (capacity, implement, verify or any host:<host>:<name>), as an
// ignored-declaration reason and limit (ADR-154 D3): dropped (no limit) when
// the fresh row's declaration was dropped at ingest, else stale with the
// stale row's valid value for name's ladder field, else none ("", 0).
func (l hostLimits) ignoredDeclaration(name string) (string, int) {
	if l.droppedDeclaration {
		return concurrency.IgnoredDeclarationDropped, 0
	}
	if l.stale == nil {
		return "", 0
	}
	var n int
	switch name {
	case hostdispatcher.HostGroupLimitKeyCapacity:
		n = l.stale.capacity
	case hostdispatcher.HostGroupLimitKeyImplement:
		n = l.stale.implement
	default:
		n = l.stale.groups[name]
	}
	if n < 1 {
		return "", 0
	}
	return concurrency.IgnoredDeclarationStale, n
}

// implementCeiling is the host value for local-implement:<host> (ADR-154 D2, amending ADR-094 A5 items 1 and 5): a fresh declared host_implement_limit, else fishhawkd's --default-host-implement-limit, else 0 (no host value: the spec value governs). applyHostImplementCeiling applies it as min(spec value, host value), never raising the spec value.
func (l hostLimits) implementCeiling() int {
	if l.implementLimit > 0 {
		return l.implementLimit
	}
	return l.defaultImplement
}

// implementCeilingSource names the rung implementCeiling's value came from
// (ADR-154 D2): hostCapacitySourceDeclaration for a fresh declared
// host_implement_limit, hostCapacitySourceFishhawkdDefault for fishhawkd's
// --default-host-implement-limit, and "" when there is no host value (the
// spec value governs local-implement:<host>).
func (l hostLimits) implementCeilingSource() string {
	if l.implementLimit > 0 {
		return hostCapacitySourceDeclaration
	}
	if l.defaultImplement > 0 {
		return hostCapacitySourceFishhawkdDefault
	}
	return ""
}

// groupLimit is the governing limit of the host group name (verify for
// local-verify:<host>, preview-target or any other <name> for
// host:<host>:<name>) and the rung it came from (ADR-094 A6 item 2): (a) the
// fresh exact-account declaration's entry, source declaration; (b)
// fishhawkd's default entry, source fishhawkd_default; (c) the built-in
// builtinHostGroupLimit, source default. capacity and implement are never
// asked: A5's host_capacity and host_implement_limit size them.
func (l hostLimits) groupLimit(name string) (int, string) {
	if n, ok := l.declaredGroups[name]; ok {
		return n, hostCapacitySourceDeclaration
	}
	if n, ok := l.defaultGroups[name]; ok {
		return n, hostCapacitySourceFishhawkdDefault
	}
	return builtinHostGroupLimit(name), hostCapacitySourceDefault
}

// builtinHostGroupLimit is rung (c) of a host group's ladder, the built-in
// fallback: concurrency.DefaultVerifyLimit for verify, hostScopedGroupLimit
// for every other name.
func builtinHostGroupLimit(name string) int {
	if name == hostGroupNameVerify {
		return concurrency.DefaultVerifyLimit
	}
	return hostScopedGroupLimit
}

// applyHostGroupLimits sets the limit of every entry of set that is a
// host-scoped group of host other than capacity and implement
// (local-verify:<host>, host:<host>:preview-target, host:<host>:<name>) to
// its governing limit, limits.groupLimit(name) (ADR-094 A6 item 2). The
// capacity group is sized by withHostCapacity, local-implement:<host> keeps
// its spec value under applyHostImplementCeiling, and a repository group or
// another host's group is untouched. set is modified in place and returned.
func applyHostGroupLimits(set []concurrency.GroupRequest, host string, limits hostLimits) []concurrency.GroupRequest {
	if host == "" {
		host = concurrency.UnknownHost
	}
	for i := range set {
		g, ok := concurrency.ParseGroupKey(set[i].Key)
		if !ok || g.Scope != concurrency.ScopeHost || g.ScopeID != host ||
			g.Name == hostdispatcher.HostGroupLimitKeyCapacity || g.Name == hostdispatcher.HostGroupLimitKeyImplement {
			continue
		}
		set[i].Limit, _ = limits.groupLimit(g.Name)
	}
	return set
}

// hostLimitProvenance is where one group's governing limit came from (#5672,
// ADR-154 D3): Source is the host-ladder rung (declaration, fishhawkd_default
// or default) or, from stageGroupProvenance, spec; DeclaringTokenID the fresh
// heartbeat row's token id, set only on the declaration rung; and
// IgnoredDeclaration / IgnoredDeclarationLimit a host declaration that did
// not govern (hostLimits.ignoredDeclaration): stale with its value, or
// dropped with 0. Flat fields keep it comparable.
type hostLimitProvenance struct {
	Source                  string
	DeclaringTokenID        string
	IgnoredDeclaration      string
	IgnoredDeclarationLimit int
}

// hostGroupProvenance is the rung each host-sized group of set took its
// governing limit from, keyed by group key (#5672), for the
// stage_concurrency_queued / _admitted audit rows. It reads the same limits
// that sized set: host:<host>:capacity reports limits.source (ADR-094 A5);
// local-verify:<host> and every host:<host>:<name> group, the A8 default
// host:<host>:preview-target included, report their groupLimit rung (ADR-094
// A6); local-implement:<host> reports implementCeilingSource only when the
// host value binds, i.e. the entry's limit (already min(spec, host) after
// applyHostImplementCeiling) equals the host value, equality reporting the
// host source (ADR-154 D2). Repository groups, another host's groups, and an
// implement group the spec or stage-type value governs are absent here;
// stageGroupProvenance completes them (ADR-154 D3, #5745). The token id is
// attached on the declaration rung only, and is empty when the fresh row
// carried none.
func hostGroupProvenance(set []concurrency.GroupRequest, host string, limits hostLimits) map[string]hostLimitProvenance {
	if host == "" {
		host = concurrency.UnknownHost
	}
	out := make(map[string]hostLimitProvenance, len(set))
	for _, g := range set {
		k, ok := concurrency.ParseGroupKey(g.Key)
		if !ok || k.Scope != concurrency.ScopeHost || k.ScopeID != host {
			continue
		}
		var src string
		switch k.Name {
		case hostdispatcher.HostGroupLimitKeyCapacity:
			src = limits.source
		case hostdispatcher.HostGroupLimitKeyImplement:
			if c := limits.implementCeiling(); c > 0 && g.Limit == c {
				src = limits.implementCeilingSource()
			}
		default:
			_, src = limits.groupLimit(k.Name)
		}
		if src == "" {
			continue
		}
		p := hostLimitProvenance{Source: src}
		if src == hostCapacitySourceDeclaration {
			p.DeclaringTokenID = limits.declaringTokenID
		}
		out[g.Key] = p
	}
	return out
}

// stageGroupProvenance is the provenance of EVERY group of set (ADR-154 D3,
// #5745), completing hostGroupProvenance's host-only view, keyed by group key.
// It starts from hostGroupProvenance (so equal spec and host values keep
// reporting the host rung), then:
//
//   - local-implement:<host> that the host value does not bind reports spec
//     when the stage's declaration sized it (specSized, from
//     resolveStageConcurrencySet), else default (the stage-type DefaultLimit,
//     or a {implement, host} entry's forced DefaultLimit);
//   - a repository group reports spec (the declaration's own EffectiveLimit);
//   - every host-ladder group of host (capacity, local-implement,
//     local-verify, host:<host>:<name>) carries limits.ignoredDeclaration:
//     dropped when the fresh row's declaration was dropped at ingest, else
//     stale with the stale row's value for its ladder field. A group on the
//     declaration rung never carries one (a stale or dropped row yields no
//     declaration rung). Repository groups never do.
//
// Another host's group and an unparseable key are absent.
func stageGroupProvenance(set []concurrency.GroupRequest, host string, limits hostLimits, specSized map[string]bool) map[string]hostLimitProvenance {
	if host == "" {
		host = concurrency.UnknownHost
	}
	out := hostGroupProvenance(set, host, limits)
	for _, g := range set {
		k, ok := concurrency.ParseGroupKey(g.Key)
		if !ok {
			continue
		}
		p := out[g.Key]
		switch {
		case k.Scope == concurrency.ScopeRepository:
			p.Source = concurrency.LimitSourceSpec
		case k.Scope == concurrency.ScopeHost && k.ScopeID == host:
			if p.Source == "" && k.Name == hostdispatcher.HostGroupLimitKeyImplement {
				p.Source = concurrency.LimitSourceDefault
				if specSized[g.Key] {
					p.Source = concurrency.LimitSourceSpec
				}
			}
			p.IgnoredDeclaration, p.IgnoredDeclarationLimit = limits.ignoredDeclaration(k.Name)
		default:
			continue
		}
		out[g.Key] = p
	}
	return out
}

// withGroupProvenance stamps each group of groups with its provenance from
// prov (stageGroupProvenance), so Admit records it on the group's slot row
// (ADR-154 D3). A group prov does not name keeps the zero value (NULL
// columns). groups is modified in place and returned.
func withGroupProvenance(groups []concurrency.GroupRequest, prov map[string]hostLimitProvenance) []concurrency.GroupRequest {
	for i := range groups {
		p := prov[groups[i].Key]
		groups[i].Provenance = concurrency.LimitProvenance{
			Source:                  p.Source,
			IgnoredDeclaration:      p.IgnoredDeclaration,
			IgnoredDeclarationLimit: p.IgnoredDeclarationLimit,
		}
	}
	return groups
}

// hostLimitsRead is what readHostLimits read on the way to a hostLimits:
// configured reports a wired heartbeat repository; rec and found are the
// exact (account, host) row; fresh is hostDispatcherRecordFresh on it; err is
// the read's error (read as no fresh row). GET
// /v0/host-dispatchers/{host}/capacity reports from it (#5615).
type hostLimitsRead struct {
	configured bool
	rec        dispatcherheartbeat.Record
	found      bool
	fresh      bool
	err        error
}

// resolveHostLimits resolves the host's governing admission limits ONCE per
// marker request, before Admit (ADR-094 Amendment A5 item 2). Capacity is the
// first of:
//
//	(a) a valid host_capacity in the FRESH heartbeat row whose account
//	    EXACTLY equals the run's account and whose label equals host
//	    (dispatcherheartbeat Repository.Get; an untenanted declaration never
//	    governs a tenanted run, A5 item 7). Fresh is
//	    hostDispatcherRecordFresh: received within StaleAfter(interval) and
//	    not beyond FutureSkew (ADR-104 A2 item 6);
//	(b) Config.DefaultHostCapacity when it is in 1..concurrency.MaxLimit;
//	(c) concurrency.DefaultHostCapacity.
//
// implementLimit is the same fresh row's valid host_implement_limit, taken
// independently of host_capacity (an implement-only declaration leaves
// capacity on rung (b) or (c)); 0 means none. defaultImplement is
// Config.DefaultHostImplementLimit when valid, set on every path; the host
// value for local-implement:<host> is implementLimit, else defaultImplement
// (implementCeiling, ADR-154 D2). declaredGroups is the same
// fresh row's valid host_group_limits entries, also taken independently, and
// defaultGroups Config.DefaultHostGroupLimits' valid entries: groupLimit
// resolves each host group through (a) declaredGroups, (b) defaultGroups,
// (c) the built-in 1 (ADR-094 A6 item 2). A nil heartbeat repository skips
// rung (a). A read error WARN-logs and is read as no fresh row: it falls
// through to (b), and it ALSO drops a fresh declared host_implement_limit
// and every declared host group limit, so the declared implement ceiling falls
// to fishhawkd's implement default, else the spec value, and every other host
// group to fishhawkd's default or the built-in 1 while the read fails. Holders
// admitted earlier keep holding
// whatever the value becomes (the store is unchanged).
//
// ADR-154 D3 (#5745): a found exact-account row that is NOT fresh sets stale
// (its valid values, which never govern), and a fresh row whose declaration
// was dropped at ingest sets droppedDeclaration; stageGroupProvenance records
// either beside the fallback that governed. A read error sets neither.
func (s *Server) resolveHostLimits(ctx context.Context, runRow *run.Run, host string) hostLimits {
	limits, read := s.readHostLimits(ctx, runRow.AccountID, host)
	if read.err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"host dispatch: heartbeat declaration read failed; host limits fall back to the fishhawkd default",
			slog.String("run_id", runRow.ID.String()), slog.String("host", host), slog.String("error", read.err.Error()))
	}
	return limits
}

// readHostLimits is resolveHostLimits' ladder keyed on accountID, with what
// it read: the marker passes the run's account, GET
// /v0/host-dispatchers/{host}/capacity the caller's (#5615). It never logs;
// the caller decides what a read error means.
func (s *Server) readHostLimits(ctx context.Context, accountID, host string) (hostLimits, hostLimitsRead) {
	out := hostLimits{defaultGroups: validHostGroupLimits(s.cfg.DefaultHostGroupLimits)}
	if d := s.cfg.DefaultHostImplementLimit; validHostLimit(&d) {
		out.defaultImplement = d
	}
	var read hostLimitsRead
	if repo := s.cfg.HostDispatcherHeartbeatRepo; repo != nil {
		read.configured = true
		rec, found, err := repo.Get(ctx, accountID, host)
		read.rec, read.found, read.err = rec, found, err
		read.fresh = err == nil && found && hostDispatcherRecordFresh(rec, s.nowFunc())
		switch {
		case read.fresh:
			out.declaringTokenID = rec.TokenID
			_, out.droppedDeclaration = renderableDroppedDeclaration(rec.DroppedDeclaration)
			if v := rec.Heartbeat.HostImplementLimit; validHostLimit(v) {
				out.implementLimit = *v
			}
			out.declaredGroups = validHostGroupLimits(rec.Heartbeat.HostGroupLimits)
			if v := rec.Heartbeat.HostCapacity; validHostLimit(v) {
				out.capacity, out.source = *v, hostCapacitySourceDeclaration
				return out, read
			}
		case err == nil && found:
			// Found but not fresh (past StaleAfter, or beyond FutureSkew):
			// its values never govern, and are recorded beside the
			// fallback (ADR-154 D3).
			out.stale = staleHostDeclaration(rec)
		}
	}
	if d := s.cfg.DefaultHostCapacity; d >= 1 && d <= concurrency.MaxLimit {
		out.capacity, out.source = d, hostCapacitySourceFishhawkdDefault
		return out, read
	}
	out.capacity, out.source = concurrency.DefaultHostCapacity, hostCapacitySourceDefault
	return out, read
}

// validHostLimit reports whether a declared limit is present and within the
// slot store's range. Ingest already drops an out-of-range declaration; this
// keeps a row written around ingest from sizing a group.
func validHostLimit(v *int) bool {
	return v != nil && *v >= 1 && *v <= concurrency.MaxLimit
}

// validHostGroupLimits returns m's entries whose key is a
// hostdispatcher.ValidHostGroupLimitKey (so never capacity or implement) and
// whose value passes validHostLimit, or nil when none does. Ingest drops an
// invalid declaration and fishhawkd refuses an invalid default; this is the
// defence in depth for a row written around ingest or a hand-built Config.
func validHostGroupLimits(m map[string]int) map[string]int {
	var out map[string]int
	for k, v := range m {
		if !hostdispatcher.ValidHostGroupLimitKey(k) || !validHostLimit(&v) {
			continue
		}
		if out == nil {
			out = make(map[string]int, len(m))
		}
		out[k] = v
	}
	return out
}

// applyHostImplementCeiling caps the local-implement:<host> entry of groups
// at min(its limit, limit) when limit > 0; limit is the host value, a fresh
// declared host_implement_limit (ADR-094 A5), else fishhawkd's
// --default-host-implement-limit (ADR-154 D2), as hostLimits.implementCeiling
// resolves it. The entry may come from the implement
// default, the {limit: N} shorthand on any stage type, or a {implement, host}
// groups entry. The ceiling never raises a limit, and the spec grammar and
// its validators are untouched. groups is modified in place and returned.
func applyHostImplementCeiling(groups []concurrency.GroupRequest, host string, limit int) []concurrency.GroupRequest {
	if limit < 1 {
		return groups
	}
	key := concurrency.DefaultGroupKey(host)
	for i := range groups {
		if groups[i].Key == key {
			groups[i].Limit = min(groups[i].Limit, limit)
		}
	}
	return groups
}

// hostCapacityWarning is the additive capacity_warning on the marker's 200
// and on its 409 concurrency_slot_queued details (ADR-094 A5): the request's
// capacity differs from the governing one, which sized the admission.
type hostCapacityWarning struct {
	RequestCapacity   int    `json:"request_capacity"`
	GoverningCapacity int    `json:"governing_capacity"`
	Source            string `json:"source"`
}

// capacityWarning returns the warning for a request that sent capacity when
// it differs from limits.capacity, else nil (no capacity sent, or equal).
func capacityWarning(capacity *int, limits hostLimits) *hostCapacityWarning {
	if capacity == nil || *capacity == limits.capacity {
		return nil
	}
	return &hostCapacityWarning{RequestCapacity: *capacity, GoverningCapacity: limits.capacity, Source: limits.source}
}

// hostScopedGroupLimit is the BUILT-IN fallback slot count of a NON-legacy,
// non-capacity host-scoped group (e.g. host:<h>:preview-target): rung (c) of
// its governing ladder (builtinHostGroupLimit, ADR-094 A6 item 2). A
// host-scoped group is shared by every repository on the host, so no
// repository's spec may size it (approval condition H1); the HOST operator
// sizes it, through its dispatcher's host_group_limits declaration, else
// fishhawkd's --default-host-group-limit (applyHostGroupLimits), as it sizes
// the capacity group (ADR-094 A5) and caps local-implement:<host> through the
// declared host_implement_limit, else fishhawkd's
// --default-host-implement-limit (ADR-154 D2).
const hostScopedGroupLimit = 1

// declaredGroupRequests maps a declared `groups` list onto the store's group
// set. Each entry's key is concurrency.ScopedGroupKey with the host label as
// a host scope's id and repo as a repository scope's id, so {implement, host}
// IS the default group local-implement:<host> (ADR-094 Amendment A1).
//
// Limits: a repository entry takes its EffectiveLimit. A host entry NEVER
// reads its own Limit, unconditionally, so a stored spec (one captured under
// an older validator, or decoded around validation) can never size a group
// shared with other repositories: the entry canonicalising to
// local-implement:<host> takes DefaultLimit, and every other host entry
// (preview-target included) takes hostScopedGroupLimit, a placeholder that
// resolveStageConcurrency replaces with the host operator's governing limit
// (applyHostGroupLimits, ADR-094 A6). A scope other than host or repository,
// or an identity ScopedGroupKey refuses, answers an error and no set.
//
// Two host groups are reserved, and an entry for either answers an error and
// no set. An entry whose CANONICAL identity, its scope and name trimmed and
// lowercased, is the host capacity group concurrency.CapacityGroupKey(host):
// the server adds that group to every set at the host's governing capacity,
// so no spec may declare or size it (ADR-094 A2, A5). The fold is defence in depth for
// a declaration built in Go: the schema pattern already refuses a case or
// whitespace variant at parse time. And an entry canonicalising to
// concurrency.VerifyGroupKey(host): local-verify:<host> is reserved for
// server-decided merge-candidate verify passes and specialist jobs (ADR-094
// A1 decision 6). Both validators refuse both entries, and spec.ParseBytes
// runs the backend's, so a captured spec carrying one takes the
// unparseable-spec fallback; these refusals keep a declaration that skipped
// validation out of those groups too.
func declaredGroupRequests(decl *spec.StageConcurrency, repo, host string) ([]concurrency.GroupRequest, error) {
	out := make([]concurrency.GroupRequest, 0, len(decl.Groups))
	for i, e := range decl.Groups {
		if isHostCapacityEntry(e, host) {
			return nil, fmt.Errorf("concurrency.groups[%d]: %s is reserved: the host capacity group is added to every host-dispatched stage's set and sized by the host operator", i, concurrency.CapacityGroupKey(host))
		}
		var scopeID string
		switch e.Scope {
		case spec.ConcurrencyScopeHost:
			scopeID = host
		case spec.ConcurrencyScopeRepository:
			scopeID = repo
		default:
			return nil, fmt.Errorf("concurrency.groups[%d]: scope %q is not declarable", i, e.Scope)
		}
		key, err := concurrency.ScopedGroupKey(concurrency.Scope(e.Scope), scopeID, e.Group)
		if err != nil {
			return nil, fmt.Errorf("concurrency.groups[%d]: %w", i, err)
		}
		if key == concurrency.VerifyGroupKey(host) {
			return nil, fmt.Errorf("concurrency.groups[%d]: %s is reserved for merge-candidate verify passes and specialist jobs", i, key)
		}
		limit := e.EffectiveLimit()
		if e.Scope == spec.ConcurrencyScopeHost {
			switch key {
			case concurrency.DefaultGroupKey(host):
				limit = concurrency.DefaultLimit
			default:
				limit = hostScopedGroupLimit
			}
		}
		out = append(out, concurrency.GroupRequest{Key: key, Limit: limit})
	}
	return out, nil
}

// isHostCapacityEntry reports whether e's canonical identity — its scope and
// group name trimmed and lowercased — is the host capacity group of host.
func isHostCapacityEntry(e spec.StageConcurrencyGroup, host string) bool {
	scope := strings.ToLower(strings.TrimSpace(e.Scope))
	name := strings.ToLower(strings.TrimSpace(e.Group))
	key, err := concurrency.ScopedGroupKey(concurrency.Scope(scope), host, name)
	return err == nil && key == concurrency.CapacityGroupKey(host)
}

// isMergeCandidateVerifyPass reports whether the runner fetching this stage's
// prompt will be served a merge-candidate verify-only pass: the prompt
// endpoint serves one exactly when an IMPLEMENT stage has a live (unconsumed)
// stage_merge_candidate_verify_triggered row. A fix-up or conflict-resolution
// re-open, and a trigger consumed by a later merge_candidate_verified row,
// carry no live trigger and stay in local-implement. With no audit repository,
// or when the trigger cannot be read (a read error, a malformed payload), the
// prompt endpoint serves NO pass and the runner runs an ordinary implement, so
// this answers false (WARN-logged) and the stage keeps an implement slot.
func (s *Server) isMergeCandidateVerifyPass(ctx context.Context, stage *run.Stage) bool {
	if stage.Type != run.StageTypeImplement || s.cfg.AuditRepo == nil {
		return false
	}
	live, err := s.liveMergeCandidateTrigger(ctx, stage.RunID, stage.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"host-dispatch: merge-candidate verify trigger unreadable; routing the stage as an ordinary implement",
			slog.String("run_id", stage.RunID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
		return false
	}
	return live != nil
}

// declaredStageConcurrency returns the spec stage's declared concurrency
// block, ok=false when there is none (or the spec is absent/unparseable).
func (s *Server) declaredStageConcurrency(ctx context.Context, runRow *run.Run, stageType run.StageType) (*spec.StageConcurrency, bool) {
	if runRow.WorkflowSpec == nil {
		return nil, false
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"host-dispatch: parse workflow spec for concurrency failed; using the default group",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()))
		return nil, false
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil, false
	}
	for _, match := range []func(spec.Stage) bool{
		func(st spec.Stage) bool { return st.ID == string(stageType) },
		func(st spec.Stage) bool { return string(st.Type) == string(stageType) },
	} {
		for _, st := range wf.Stages {
			if match(st) {
				return st.Concurrency, st.Concurrency != nil
			}
		}
	}
	return nil, false
}

// concurrencyHolder is one live holder on the wire.
type concurrencyHolder struct {
	RunID   uuid.UUID `json:"run_id"`
	StageID uuid.UUID `json:"stage_id"`
	Since   time.Time `json:"since"`
}

// toConcurrencyHolders projects holders, never nil: an empty list renders [].
func toConcurrencyHolders(hs []concurrency.Holder) []concurrencyHolder {
	out := make([]concurrencyHolder, 0, len(hs))
	for _, h := range hs {
		out = append(out, concurrencyHolder{RunID: h.RunID, StageID: h.StageID, Since: h.Since})
	}
	return out
}

// concurrencyGroupRef names one group of a set: the 200 marker block's
// `groups` entries (docs/api/v0.openapi.yaml ConcurrencyGroupRef). The two
// slot audit rows use concurrencyAuditGroupRef instead. Scope is omitted when
// the key does not parse (concurrency.ParseGroupKey).
type concurrencyGroupRef struct {
	Group string `json:"group"`
	Scope string `json:"scope,omitempty"`
	Limit int    `json:"limit"`
}

// concurrencyGroupState is one group of a set with its live state: the 409
// details' and the Stage block's `groups` entries (docs/api/v0.openapi.yaml
// ConcurrencyGroupState). Position is the 1-based queue position in this
// group while queued (omitted holding). Source and IgnoredDeclaration are the
// slot row's RECORDED limit provenance (ADR-154 D3, #5745), set on the Stage
// block's entries only (toStageConcurrencyGroupStates); the 409 details'
// entries (toConcurrencyGroupStates) never carry them.
type concurrencyGroupState struct {
	Group              string                         `json:"group"`
	Scope              string                         `json:"scope,omitempty"`
	Limit              int                            `json:"limit"`
	Position           int                            `json:"position,omitempty"`
	Holders            []concurrencyHolder            `json:"holders"`
	Source             string                         `json:"source,omitempty"`
	IgnoredDeclaration *concurrencyIgnoredDeclaration `json:"ignored_declaration,omitempty"`
}

// concurrencyIgnoredDeclaration is a host declaration that did not govern a
// group's limit (ADR-154 D3; docs/api/v0.openapi.yaml
// ConcurrencyIgnoredDeclaration): reason stale carries the stale row's limit,
// reason dropped none.
type concurrencyIgnoredDeclaration struct {
	Reason string `json:"reason"`
	Limit  int    `json:"limit,omitempty"`
}

// toConcurrencyIgnoredDeclaration is the wire form of an ignored-declaration
// reason and limit, nil for no reason.
func toConcurrencyIgnoredDeclaration(reason string, limit int) *concurrencyIgnoredDeclaration {
	if reason == "" {
		return nil
	}
	return &concurrencyIgnoredDeclaration{Reason: reason, Limit: limit}
}

// groupScopeOf is the wire scope of key: "" when it does not parse.
func groupScopeOf(key string) string {
	g, ok := concurrency.ParseGroupKey(key)
	if !ok {
		return ""
	}
	return string(g.Scope)
}

// wireScope prefers the store's scope and falls back to parsing the key.
func wireScope(gs concurrency.GroupState) string {
	if gs.Scope != "" {
		return string(gs.Scope)
	}
	return groupScopeOf(gs.Key)
}

// admissionGroups is adm's per-group view, never empty: a store that left
// Groups empty (a fake, or a pre-#4240 store) is read as ONE group, the
// requested set's binding group (the first non-capacity group in canonical
// order, concurrency.BindingIndex) carrying the top-level Position and
// Holders (R7).
func admissionGroups(adm concurrency.Admission, req []concurrency.GroupRequest) []concurrency.GroupState {
	if len(adm.Groups) > 0 {
		return adm.Groups
	}
	g := concurrency.GroupState{Position: adm.Position, Holders: adm.Holders}
	if len(req) > 0 {
		states := make([]concurrency.GroupState, len(req))
		for i, r := range req {
			states[i] = concurrency.GroupState{Key: r.Key, Limit: r.Limit}
		}
		first := states[concurrency.BindingIndex(states, false)]
		g.Key, g.Limit = first.Key, first.Limit
	}
	return []concurrency.GroupState{g}
}

// bindingGroup picks the group the top-level wire fields describe, by the
// store's own rule (concurrency.BindingIndex): once admitted, the first
// non-capacity group in canonical order; while queued, the highest position,
// ties preferring a non-capacity group, then canonical order. So the host
// capacity group binds only when it alone is strictly highest while queued,
// or is the set's only group, and a pre-#4240 client keeps reading the
// stage-type group. groups is non-empty (admissionGroups).
func bindingGroup(groups []concurrency.GroupState, admitted bool) concurrency.GroupState {
	return groups[concurrency.BindingIndex(groups, !admitted)]
}

func toConcurrencyGroupRefs(groups []concurrency.GroupState) []concurrencyGroupRef {
	out := make([]concurrencyGroupRef, 0, len(groups))
	for _, g := range groups {
		out = append(out, concurrencyGroupRef{Group: g.Key, Scope: wireScope(g), Limit: g.Limit})
	}
	return out
}

// concurrencyAuditGroupRef is one `groups` entry of the
// stage_concurrency_queued and stage_concurrency_admitted audit rows:
// concurrencyGroupRef plus the governing limit's provenance (#5672, ADR-154
// D3). The marker's set carries a Source on EVERY group
// (stageGroupProvenance); Source is omitted only for a group prov does not
// name (another host's, an unparseable key). DeclaringTokenID is omitted off
// the declaration rung, and IgnoredDeclaration when no host declaration was
// ignored. The field names mirror GET /v0/host-dispatchers/{host}/capacity's
// (#5615). The marker's 200/409 bodies never carry this type.
type concurrencyAuditGroupRef struct {
	Group              string                         `json:"group"`
	Scope              string                         `json:"scope,omitempty"`
	Limit              int                            `json:"limit"`
	Source             string                         `json:"source,omitempty"`
	DeclaringTokenID   string                         `json:"declaring_token_id,omitempty"`
	IgnoredDeclaration *concurrencyIgnoredDeclaration `json:"ignored_declaration,omitempty"`
}

// toConcurrencyAuditGroupRefs projects groups with their provenance, looked
// up by GroupState.Key (the store copies it from the request set), never
// nil. A nil prov yields entries with no source.
func toConcurrencyAuditGroupRefs(groups []concurrency.GroupState, prov map[string]hostLimitProvenance) []concurrencyAuditGroupRef {
	out := make([]concurrencyAuditGroupRef, 0, len(groups))
	for _, g := range groups {
		p := prov[g.Key]
		out = append(out, concurrencyAuditGroupRef{
			Group: g.Key, Scope: wireScope(g), Limit: g.Limit,
			Source: p.Source, DeclaringTokenID: p.DeclaringTokenID,
			IgnoredDeclaration: toConcurrencyIgnoredDeclaration(p.IgnoredDeclaration, p.IgnoredDeclarationLimit),
		})
	}
	return out
}

func toConcurrencyGroupStates(groups []concurrency.GroupState, queued bool) []concurrencyGroupState {
	out := make([]concurrencyGroupState, 0, len(groups))
	for _, g := range groups {
		e := concurrencyGroupState{Group: g.Key, Scope: wireScope(g), Limit: g.Limit, Holders: toConcurrencyHolders(g.Holders)}
		if queued {
			e.Position = g.Position
		}
		out = append(out, e)
	}
	return out
}

// toStageConcurrencyGroupStates is the Stage block's projection:
// toConcurrencyGroupStates plus each group's RECORDED provenance
// (GroupState.Provenance from StatusForStages, ADR-154 D3), so a held stage
// shows its admission pair, a queued stage its latest marker evaluation, and a
// row recorded before the upgrade `unavailable`. It never consults the
// current heartbeat.
func toStageConcurrencyGroupStates(groups []concurrency.GroupState, queued bool) []concurrencyGroupState {
	out := toConcurrencyGroupStates(groups, queued)
	for i, g := range groups {
		out[i].Source = g.Provenance.Source
		out[i].IgnoredDeclaration = toConcurrencyIgnoredDeclaration(g.Provenance.IgnoredDeclaration, g.Provenance.IgnoredDeclarationLimit)
	}
	return out
}

// hostDispatchConcurrency is the 200 marker body's `concurrency` block for a
// grouped admission. Group and Limit describe the BINDING group (bindingGroup:
// the first non-capacity group in canonical order), retained for pre-#4240
// clients; Groups lists the whole
// set. AdmissionNonce echoes the request's nonce (omitted when it carried
// none).
type hostDispatchConcurrency struct {
	Group          string                `json:"group"`
	Limit          int                   `json:"limit"`
	QueuedBefore   bool                  `json:"queued_before"`
	WaitedSeconds  int                   `json:"waited_seconds"`
	AdmissionNonce string                `json:"admission_nonce,omitempty"`
	Groups         []concurrencyGroupRef `json:"groups"`
}

// toHostDispatchConcurrency builds the 200 block for an admission of req.
func toHostDispatchConcurrency(adm concurrency.Admission, req []concurrency.GroupRequest, nonce string) *hostDispatchConcurrency {
	groups := admissionGroups(adm, req)
	b := bindingGroup(groups, true)
	return &hostDispatchConcurrency{
		Group:          b.Key,
		Limit:          b.Limit,
		QueuedBefore:   adm.QueuedBefore,
		WaitedSeconds:  adm.WaitedSeconds,
		AdmissionNonce: nonce,
		Groups:         toConcurrencyGroupRefs(groups),
	}
}

// stageConcurrency is the Stage `concurrency` block (docs/api/v0.openapi.yaml
// StageConcurrency): the stage's ACTIVE slot state. Absent for a stage with no
// active slot row (never marked, settled, parked, bypassed).
type stageConcurrency struct {
	// Status is awaiting_concurrency_slot (queued) or holding.
	Status string `json:"status"`
	Group  string `json:"group"`
	Limit  int    `json:"limit"`
	// Position is the 1-based queue position while queued (omitted holding).
	Position   int                 `json:"position,omitempty"`
	Holders    []concurrencyHolder `json:"holders"`
	EnqueuedAt time.Time           `json:"enqueued_at"`
	AcquiredAt *time.Time          `json:"acquired_at,omitempty"`
	// WaiterLive reports a queued row was refreshed within the queue TTL
	// (false while holding).
	WaiterLive bool `json:"waiter_live"`
	// Promoted reports an operator promoted this queued waiter in its current
	// queue episode (#4191); omitted when false and always while holding.
	Promoted bool `json:"promoted,omitempty"`
	// Host and HeldDispatchedAt describe the admission a holding row records
	// (the host label it was admitted for, and the dispatched_at of the
	// attempt it admitted). Informational: two sessions on one host share a
	// label. AdmissionNonce is the slot-waiter nonce the admitting request
	// carried (omitted when none), which is how a waiter that lost its
	// admission response tells its own admission from another session's
	// (approval condition 3).
	Host             string     `json:"host,omitempty"`
	HeldDispatchedAt *time.Time `json:"held_dispatched_at,omitempty"`
	AdmissionNonce   string     `json:"admission_nonce,omitempty"`
	// Groups lists every group of the stage's set (ADR-094 D2); the
	// top-level Group, Limit, Position and Holders describe the binding
	// group, retained for pre-#4240 clients. Each entry carries its recorded
	// source and ignored_declaration (ADR-154 D3, #5745).
	Groups []concurrencyGroupState `json:"groups"`
}

func toStageConcurrency(st concurrency.Status) *stageConcurrency {
	out := &stageConcurrency{
		Group:      st.GroupKey,
		Limit:      st.Limit,
		Holders:    toConcurrencyHolders(st.Holders),
		EnqueuedAt: st.EnqueuedAt,
	}
	groups := st.Groups
	if len(groups) == 0 {
		// R7: a store that left Groups empty reads as one group, the
		// top-level fields.
		groups = []concurrency.GroupState{{Key: st.GroupKey, Limit: st.Limit, Position: st.Position, Holders: st.Holders}}
	}
	out.Groups = toStageConcurrencyGroupStates(groups, st.State != concurrency.SlotHeld)
	if st.State == concurrency.SlotHeld {
		out.Status = stageConcurrencyStatusHolding
		out.AcquiredAt = st.AcquiredAt
		out.Host = st.Host
		out.HeldDispatchedAt = st.HeldDispatchedAt
		out.AdmissionNonce = st.AdmissionNonce
		return out
	}
	out.Status = stageConcurrencyStatusQueued
	out.Position = st.Position
	out.WaiterLive = st.WaiterLive
	out.Promoted = st.Promoted
	return out
}

// stageConcurrencyBlocks reads the active slot state of the listed stages in
// ONE batch. Best-effort: a nil store or a read error yields nil (every block
// absent), matching the progress / resolved_model read posture.
func (s *Server) stageConcurrencyBlocks(ctx context.Context, stageIDs []uuid.UUID) map[uuid.UUID]*stageConcurrency {
	if s.cfg.Concurrency == nil || len(stageIDs) == 0 {
		return nil
	}
	statuses, err := s.cfg.Concurrency.StatusForStages(ctx, stageIDs)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "stage concurrency status read failed; block omitted",
			slog.String("error", err.Error()))
		return nil
	}
	out := make(map[uuid.UUID]*stageConcurrency, len(statuses))
	for id, st := range statuses {
		out[id] = toStageConcurrency(st)
	}
	return out
}

// writeConcurrencySlotQueued answers 409 concurrency_slot_queued with a
// Retry-After of the waiter poll interval. Queued is a 409, not a 2xx, so a
// pre-change client (which treats any 2xx as "proceed and spawn") fails
// closed. A non-nil warning (the request's capacity differs from the
// governing one, ADR-094 A5) is added as details.capacity_warning.
func (s *Server) writeConcurrencySlotQueued(w http.ResponseWriter, r *http.Request, stageID uuid.UUID, req []concurrency.GroupRequest, adm concurrency.Admission, warning *hostCapacityWarning) {
	w.Header().Set("Retry-After", strconv.Itoa(int(concurrency.WaiterPollInterval/time.Second)))
	b, details := concurrencyQueuedDetails(stageID, req, adm)
	if warning != nil {
		details["capacity_warning"] = warning
	}
	adm.Position, adm.Holders = b.Position, b.Holders
	s.writeError(w, r, http.StatusConflict, "concurrency_slot_queued",
		concurrencyQueuedMessage(b.Key, b.Limit, adm), details)
}

// concurrencyQueuedDetails builds the 409 details: every pre-#4240 field,
// describing the binding group (bindingGroup: highest position, ties
// preferring a non-capacity group, then canonical order),
// plus `groups` listing the whole set. It returns the binding group too; the
// top-level position and holders are the binding group's, so they stay
// consistent with `group` after an auto-promote rewrote the set's positions.
func concurrencyQueuedDetails(stageID uuid.UUID, req []concurrency.GroupRequest, adm concurrency.Admission) (concurrency.GroupState, map[string]any) {
	groups := admissionGroups(adm, req)
	b := bindingGroup(groups, false)
	return b, map[string]any{
		"stage_id":              stageID.String(),
		"group":                 b.Key,
		"limit":                 b.Limit,
		"position":              b.Position,
		"holders":               toConcurrencyHolders(b.Holders),
		"enqueued_at":           adm.EnqueuedAt,
		"contended":             adm.Contended,
		"queue_ttl_seconds":     int(concurrency.QueueTTL / time.Second),
		"poll_interval_seconds": int(concurrency.WaiterPollInterval / time.Second),
		"groups":                toConcurrencyGroupStates(groups, true),
	}
}

// concurrencyQueuedMessage renders the 409 message. An empty holders list
// (queued behind earlier waiters, or a contended lock) is named as such
// rather than rendered as an empty "held by". A set of more than one group
// appends a "; group set: [...]" suffix naming each group's limit and
// position, so a single-group message is unchanged byte for byte.
func concurrencyQueuedMessage(group string, limit int, adm concurrency.Admission) string {
	var why string
	switch {
	case len(adm.Holders) > 0:
		parts := make([]string, 0, len(adm.Holders))
		for _, h := range adm.Holders {
			parts = append(parts, fmt.Sprintf("run %s stage %s", h.RunID, h.StageID))
		}
		why = "held by " + strings.Join(parts, ", ")
	case adm.Contended:
		why = "no live holders; another admission held the group lock"
	default:
		why = "no live holders; queued behind earlier waiters"
	}
	msg := fmt.Sprintf("stage queued for a concurrency slot in group %q (limit %d) at position %d: %s; re-POST the marker to keep the queue row live and to be admitted",
		group, limit, adm.Position, why)
	if len(adm.Groups) > 1 {
		parts := make([]string, 0, len(adm.Groups))
		for _, g := range adm.Groups {
			parts = append(parts, fmt.Sprintf("%q (limit %d) at position %d", g.Key, g.Limit, g.Position))
		}
		msg += "; group set: [" + strings.Join(parts, ", ") + "]"
	}
	return msg
}

// emitStageConcurrencyQueued / emitStageConcurrencyAdmitted append the two
// slot audit rows AFTER the admission transaction committed. Best-effort, the
// emitHostDispatchAcceptanceAnchor posture: a nil AuditRepo or a failed append
// logs a WARN and never changes the response.
//
// The queued row gains restart_reason ("stale_restart"), refresh_gap_seconds
// and previous_enqueued_at ONLY when the store reports a stale restart
// (Admission.RestartReason, #5725): the waiter's queued row lapsed past
// QueueTTL and it forfeited its FIFO place. Every other queued row carries
// none of the three keys (absent, never null or empty).
//
// Each row's `groups` entry also carries source on every group of the set,
// declaring_token_id on the declaration rung, and ignored_declaration when a
// stale or dropped host declaration did not govern (prov, from
// stageGroupProvenance; #5672, ADR-154 D3): the queued row records the
// queue-time provenance and the admitted row the admission-time one.
func (s *Server) emitStageConcurrencyQueued(ctx context.Context, stage *run.Stage, req []concurrency.GroupRequest, host string, adm concurrency.Admission, prov map[string]hostLimitProvenance) {
	groups := admissionGroups(adm, req)
	b := bindingGroup(groups, false)
	queuedRefs := toConcurrencyAuditGroupRefs(groups, prov)
	payload := map[string]any{
		"stage_id":  stage.ID.String(),
		"group":     b.Key,
		"limit":     b.Limit,
		"position":  adm.Position,
		"holders":   toConcurrencyHolders(adm.Holders),
		"host":      host,
		"contended": adm.Contended,
		"groups":    queuedRefs,
	}
	if adm.RestartReason != "" {
		payload["restart_reason"] = adm.RestartReason
		payload["refresh_gap_seconds"] = int(adm.RefreshGap / time.Second)
		payload["previous_enqueued_at"] = adm.PreviousEnqueuedAt
	}
	s.emitStageConcurrency(ctx, stage, CategoryStageConcurrencyQueued, payload)
}

func (s *Server) emitStageConcurrencyAdmitted(ctx context.Context, stage *run.Stage, req []concurrency.GroupRequest, adm concurrency.Admission, prov map[string]hostLimitProvenance) {
	groups := admissionGroups(adm, req)
	b := bindingGroup(groups, true)
	admittedRefs := toConcurrencyAuditGroupRefs(groups, prov)
	s.emitStageConcurrency(ctx, stage, CategoryStageConcurrencyAdmitted, map[string]any{
		"stage_id":       stage.ID.String(),
		"group":          b.Key,
		"limit":          b.Limit,
		"queued_before":  adm.QueuedBefore,
		"waited_seconds": adm.WaitedSeconds,
		"groups":         admittedRefs,
	})
}

func (s *Server) emitStageConcurrency(ctx context.Context, stage *run.Stage, category string, payload map[string]any) {
	attrs := []slog.Attr{
		slog.String("run_id", stage.RunID.String()),
		slog.String("stage_id", stage.ID.String()),
		slog.String("category", category),
	}
	if s.cfg.AuditRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "host-dispatch: AuditRepo not configured; concurrency audit row skipped", attrs...)
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "host-dispatch: marshal concurrency audit payload failed",
			append(attrs, slog.String("error", err.Error()))...)
		return
	}
	systemKind := audit.ActorSystem
	stageID := stage.ID
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     stage.RunID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   raw,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "host-dispatch: append concurrency audit row failed",
			append(attrs, slog.String("error", err.Error()))...)
	}
}

// admitGroupedStage runs the grouped admission for the marker's
// pending|awaiting_host_dispatch arm. done=true means the response was
// written (queued 409); otherwise updated/block carry an admission, or err
// carries the store error for the caller's existing drift reclassification.
//
// expedited is the campaign item guardCampaignDispatchHold resolved the stage
// to when that item is expedited (#4234), else nil. A QUEUED stage of an
// expedited item is auto-promoted to the head of its group
// (autoPromoteExpeditedWaiter, fail-open), and the 409 reports the
// post-promote position. warning is the request's capacity_warning (nil for
// none), carried on the queued 409's details. prov is the set's limit
// provenance (stageGroupProvenance), recorded on the queued and admitted
// audit rows (#5672); groups already carry the same provenance stamped
// (withGroupProvenance), which Admit records on each slot row (ADR-154 D3).
func (s *Server) admitGroupedStage(w http.ResponseWriter, r *http.Request, stage *run.Stage, groups []concurrency.GroupRequest, host, nonce string, expedited *campaign.Item, warning *hostCapacityWarning, prov map[string]hostLimitProvenance) (updated *run.Stage, block *hostDispatchConcurrency, done bool, err error) {
	adm, err := s.cfg.Concurrency.Admit(r.Context(), concurrency.Request{
		StageID:        stage.ID,
		RunID:          stage.RunID,
		From:           stage.State,
		Groups:         groups,
		Host:           host,
		AdmissionNonce: nonce,
	})
	if err != nil {
		return nil, nil, false, err
	}
	if !adm.Admitted {
		if adm.NewlyQueued {
			s.emitStageConcurrencyQueued(r.Context(), stage, groups, host, adm, prov)
		}
		if expedited != nil {
			adm = s.autoPromoteExpeditedWaiter(r.Context(), stage, expedited, adm)
		}
		adm = s.headOfLineAdmitPromote(r.Context(), stage, groups, host, adm) // ADR-094 A7, after the hotfix promote
		s.writeConcurrencySlotQueued(w, r, stage.ID, groups, adm, warning)
		return nil, nil, true, nil
	}
	s.emitStageConcurrencyAdmitted(r.Context(), stage, groups, adm, prov)
	return adm.Stage, toHostDispatchConcurrency(adm, groups, nonce), false, nil
}
