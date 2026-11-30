package hostdispatcher

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The server heartbeat (#5489, ADR-104 Amendment A2): each tick,
// `fishhawk-mcp host-dispatch` POSTs a Heartbeat to HeartbeatRoute and the
// server upserts it, keyed by the token's account and the subject's host
// label, so the campaign awaiting block and the Web UI can see dispatcher
// state. The wire type lives here so the dispatcher and the server share one
// definition. The body carries no host and no account: the server takes both
// from the bearer token. Since ADR-094 Amendment A5 (#5614) the heartbeat also
// DECLARES the host's admission limits (host_capacity, host_implement_limit)
// for the token's own label and account, and since Amendment A6 (#5661) the
// limits of the other host-scoped groups (host_group_limits). Long-form
// contract: README.md § Server heartbeat.

// HeartbeatRoute is the heartbeat write path (POST).
const HeartbeatRoute = "/v0/host-dispatchers/heartbeat"

// HeartbeatResponse is the 200 body: how many run_refusals entries the server
// dropped at ingest for an off-grammar code, disposition or budget_source
// (#5489 condition H3). The rest of the heartbeat was stored. The dispatcher
// logs a non-zero count, because a dropped entry's run reads live on the
// server while the dispatcher refuses it.
//
// DroppedDeclaration names the declaration field whose invalid value dropped
// the whole three-part declaration (DropDeclaration): host_capacity,
// host_implement_limit, host_group_limits (more than MaxHostGroupLimits
// entries, or an offending key that is not echo-safe) or
// host_group_limits.<key> (HostGroupLimitField). It is omitted when none
// dropped.
// HostLabel is the label the server stored the row under: the token subject's
// host-dispatcher/<host>, never a body value. A declaration governs only
// markers whose host label equals it exactly (ADR-094 A5), so the dispatcher
// warns when it differs from its own resolved label. An older server omits it.
type HeartbeatResponse struct {
	DroppedRefusals    int    `json:"dropped_refusals"`
	DroppedDeclaration string `json:"dropped_declaration,omitempty"`
	HostLabel          string `json:"host_label,omitempty"`
}

// Declared admission-limit bounds (ADR-094 A5 item 1): a declared
// host_capacity or host_implement_limit is an integer in
// [MinDeclaredLimit, MaxDeclaredLimit], the slot store's own limit range
// (1..concurrency.MaxLimit). MaxDeclaredLimit copies concurrency.MaxLimit so
// this wire package, which the MCP binary imports, gains no import edge onto
// the server's slot store; TestDeclaredLimitParity pins the copy.
const (
	MinDeclaredLimit = 1
	MaxDeclaredLimit = 64
)

// The declaration field names, as they appear on the wire and in
// HeartbeatResponse.DroppedDeclaration. A host_group_limits entry is named
// DeclarationFieldHostGroupLimits + "." + key (HostGroupLimitField).
const (
	DeclarationFieldHostCapacity       = "host_capacity"
	DeclarationFieldHostImplementLimit = "host_implement_limit"
	DeclarationFieldHostGroupLimits    = "host_group_limits"
)

// host_group_limits rules (ADR-094 Amendment A6 item 1). MaxHostGroupLimits
// caps the entries (raw keys, duplicates included). The reserved keys name the
// two groups A5's host_capacity and host_implement_limit already declare, so
// they are refused as host_group_limits keys. MaxHostGroupLimitKeyLen is the
// workflow-v2 group-name pattern's length bound (^[a-z0-9][a-z0-9._-]{0,62}$).
const (
	MaxHostGroupLimits         = 16
	HostGroupLimitKeyCapacity  = "capacity"
	HostGroupLimitKeyImplement = "implement"
	MaxHostGroupLimitKeyLen    = 63
	// maxEchoSafeKeyLen bounds the key echoed in host_group_limits.<key>.
	maxEchoSafeKeyLen = 64
)

// DeclarationDropCause says WHY a declaration dropped, for a reader that must
// state the cause (a valid key like verify drops for an out-of-range value OR
// a duplicate, and a bare host_group_limits drops for too many entries OR a
// key that is not echo-safe). The row stores it beside dropped_declaration;
// the wire response does not carry it.
type DeclarationDropCause string

// The closed drop-cause set.
const (
	DropCauseOutOfRange     DeclarationDropCause = "out_of_range"
	DropCauseReservedKey    DeclarationDropCause = "reserved_key"
	DropCauseInvalidKey     DeclarationDropCause = "invalid_key"
	DropCauseDuplicateKey   DeclarationDropCause = "duplicate_key"
	DropCauseTooManyEntries DeclarationDropCause = "too_many_entries"
)

// Valid reports whether c is in the closed set.
func (c DeclarationDropCause) Valid() bool {
	switch c {
	case DropCauseOutOfRange, DropCauseReservedKey, DropCauseInvalidKey, DropCauseDuplicateKey, DropCauseTooManyEntries:
		return true
	}
	return false
}

// TickFailureCodeInvalid replaces an off-grammar tick_failure_code at ingest
// (BoundFields): the tick still reads as failing, but no dispatcher-authored
// free text reaches a reader through this field.
const TickFailureCodeInvalid = "invalid_tick_failure_code"

// Heartbeat bounds. MaxRunRefusals caps run_refusals (a longer list is a 400);
// MaxCodeLen bounds a refusal code; MaxTextLen is the BoundText cut, the same
// 300 bytes as the dispatcher's own status.json bound.
const (
	MaxRunRefusals = 256
	MaxCodeLen     = 64
	MaxTextLen     = 300
)

// Staleness rules, mirroring the status.json reader in
// backend/internal/mcpserver/host_dispatcher_loop.go
// (hostDispatchStatusStaleTicks, hostDispatchStatusMinIntervalSeconds,
// hostDispatchStatusMaxIntervalSeconds, hostDispatchDefaultInterval and
// hostDispatchStatusFutureSkew).
const (
	StaleTicks         = 3
	MinIntervalSeconds = 1
	MaxIntervalSeconds = 300
	DefaultInterval    = 30 * time.Second
	// FutureSkew: a heartbeat received more than this far ahead of the
	// reader's clock reads stale.
	FutureSkew = 60 * time.Second
)

// Disposition is the dispatcher-assigned reading of one run refusal: what
// the dispatcher will do about the run. It is a closed set.
type Disposition string

// The closed disposition set.
const (
	DispositionWaiting       Disposition = "waiting"
	DispositionInFlight      Disposition = "in_flight"
	DispositionHeld          Disposition = "held"
	DispositionBudgetBlocked Disposition = "budget_blocked"
	DispositionPaused        Disposition = "paused"
	DispositionCapped        Disposition = "capped"
	DispositionRefusing      Disposition = "refusing"
)

// Valid reports whether d is in the closed set.
func (d Disposition) Valid() bool {
	switch d {
	case DispositionWaiting, DispositionInFlight, DispositionHeld, DispositionBudgetBlocked,
		DispositionPaused, DispositionCapped, DispositionRefusing:
		return true
	}
	return false
}

// The closed budget_source set (the server's dispatchBudgetSource* tokens,
// #5473). Legal only on a budget_blocked entry.
const (
	BudgetSourceLiveSpec              = "live_spec"
	BudgetSourceAdmissionSpec         = "admission_spec"
	BudgetSourceAdmissionSpecFallback = "admission_spec_fallback"
)

// ValidBudgetSource reports whether s is in the closed budget_source set.
func ValidBudgetSource(s string) bool {
	switch s {
	case BudgetSourceLiveSpec, BudgetSourceAdmissionSpec, BudgetSourceAdmissionSpecFallback:
		return true
	}
	return false
}

// Heartbeat is one dispatcher tick's snapshot.
type Heartbeat struct {
	IntervalSeconds    float64   `json:"interval_seconds"`
	StartedAt          time.Time `json:"started_at"`
	LastTickAt         time.Time `json:"last_tick_at"`
	LastCompleteTickAt time.Time `json:"last_complete_tick_at,omitzero"`
	Paused             bool      `json:"paused"`
	// TickFailureCode is the current tick's failing early return, absent when
	// the tick did not fail. Ingest holds it to the refusal-code grammar
	// (BoundFields).
	TickFailureCode string `json:"tick_failure_code,omitempty"`
	// DailyCap is the opt-in daily spawn limit; absent (0) when none is set.
	DailyCap    int `json:"daily_cap,omitempty"`
	SpawnsToday int `json:"spawns_today"`
	// SpawnsDay is the UTC date (YYYY-MM-DD) SpawnsToday counts.
	SpawnsDay   string       `json:"spawns_day,omitempty"`
	InFlight    int          `json:"in_flight"`
	RunRefusals []RunRefusal `json:"run_refusals"`
	// HostCapacity and HostImplementLimit are the host's declared admission
	// limits (ADR-094 A5): host_capacity sizes host:<label>:capacity and
	// host_implement_limit caps local-implement:<label>. Each is optional
	// (absent = no declaration of that field; JSON null reads absent) and
	// independent of the other. A value outside
	// [MinDeclaredLimit, MaxDeclaredLimit] is not a structural error:
	// DropInvalidDeclaration drops the whole declaration and keeps the
	// heartbeat. A non-integer value is a structural 400 at ingest.
	HostCapacity       *int `json:"host_capacity,omitempty"`
	HostImplementLimit *int `json:"host_implement_limit,omitempty"`
	// HostGroupLimits declares the limit of every other host-scoped group
	// (ADR-094 A6 item 1), keyed by group NAME: verify sizes
	// local-verify:<label>, preview-target and any other name <n> size
	// host:<label>:<n>. Optional; absent, JSON null and {} all mean no
	// declaration. A reserved or invalid key, a value outside
	// [MinDeclaredLimit, MaxDeclaredLimit] or more than MaxHostGroupLimits
	// entries drops the WHOLE three-part declaration (DropInvalidDeclaration);
	// a value of the wrong JSON type is a structural 400 at ingest.
	HostGroupLimits map[string]int `json:"host_group_limits,omitempty"`
}

// RunRefusal is one candidate run's latest refusal.
type RunRefusal struct {
	RunID       string      `json:"run_id"`
	StageID     string      `json:"stage_id,omitempty"`
	Code        string      `json:"code"`
	Detail      string      `json:"detail,omitempty"`
	Disposition Disposition `json:"disposition"`
	// BudgetSource names which budget verdict blocked the run; legal only on
	// a budget_blocked entry.
	BudgetSource string    `json:"budget_source,omitempty"`
	FirstAt      time.Time `json:"first_at"`
	LastAt       time.Time `json:"last_at"`
}

// ValidationError names the field a structural check refused.
type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string {
	return "hostdispatcher: heartbeat " + e.Field + " " + e.Reason
}

func invalid(field, format string, args ...any) error {
	return &ValidationError{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// Validate applies the STRUCTURAL checks a heartbeat must pass as a whole: a
// positive interval_seconds, non-zero started_at and last_tick_at, no negative
// count, a parseable spawns_day, at most MaxRunRefusals entries, and per entry
// a canonical run_id (unique across the list) and an empty or canonical
// stage_id. A failure is a 400. An entry whose code, disposition or
// budget_source is off-grammar is NOT a structural error: DropInvalidRefusals
// removes it so one bad entry cannot blank a dispatcher (#5489 condition H3).
func (h Heartbeat) Validate() error {
	if !(h.IntervalSeconds > 0) || math.IsInf(h.IntervalSeconds, 0) {
		return invalid("interval_seconds", "must be a positive number of seconds")
	}
	if h.StartedAt.IsZero() {
		return invalid("started_at", "is required")
	}
	if h.LastTickAt.IsZero() {
		return invalid("last_tick_at", "is required")
	}
	if h.DailyCap < 0 {
		return invalid("daily_cap", "must not be negative")
	}
	if h.SpawnsToday < 0 {
		return invalid("spawns_today", "must not be negative")
	}
	if h.InFlight < 0 {
		return invalid("in_flight", "must not be negative")
	}
	if h.SpawnsDay != "" {
		if _, err := time.Parse(time.DateOnly, h.SpawnsDay); err != nil {
			return invalid("spawns_day", "must be a YYYY-MM-DD date")
		}
	}
	if len(h.RunRefusals) > MaxRunRefusals {
		return invalid("run_refusals", "holds %d entries; at most %d are allowed", len(h.RunRefusals), MaxRunRefusals)
	}
	seen := make(map[string]bool, len(h.RunRefusals))
	for i, ref := range h.RunRefusals {
		if !isCanonicalUUID(ref.RunID) {
			return invalid(fmt.Sprintf("run_refusals[%d].run_id", i), "must be a lowercase 8-4-4-4-12 hex UUID")
		}
		if seen[ref.RunID] {
			return invalid(fmt.Sprintf("run_refusals[%d].run_id", i), "duplicates an earlier entry")
		}
		seen[ref.RunID] = true
		if ref.StageID != "" && !isCanonicalUUID(ref.StageID) {
			return invalid(fmt.Sprintf("run_refusals[%d].stage_id", i), "must be a lowercase 8-4-4-4-12 hex UUID")
		}
	}
	return nil
}

// DropInvalidDeclaration applies ADR-094 A5 item 1 and A6 item 1 to a decoded
// heartbeat: when InvalidDeclarationField(nil) names an offender, it clears
// all three declaration parts through DropDeclaration and returns the field
// name; otherwise it normalises an empty host_group_limits to nil (the same as
// absent) and returns "". Validate does not check the declaration: an invalid
// declaration is dropped, never a 400. The server's ingest, which can see
// duplicate keys the decoded map cannot hold, calls InvalidDeclarationField
// with the raw keys and then DropDeclaration itself.
func (h *Heartbeat) DropInvalidDeclaration() string {
	if field, _ := h.InvalidDeclarationField(nil); field != "" {
		return h.DropDeclaration(field)
	}
	if len(h.HostGroupLimits) == 0 {
		h.HostGroupLimits = nil
	}
	return ""
}

// DropDeclaration is the SINGLE clearing point of the declaration (ADR-094 A6
// item 1: "the whole declaration" means all three parts): it clears
// host_capacity, host_implement_limit and host_group_limits together, so a
// half-applied declaration never governs, and returns field, the offending
// field name the caller reports as dropped_declaration.
func (h *Heartbeat) DropDeclaration(field string) string {
	h.HostCapacity = nil
	h.HostImplementLimit = nil
	h.HostGroupLimits = nil
	return field
}

// InvalidDeclarationField returns the first invalid declaration part and why,
// or ("", "") when the declaration is valid or absent. Precedence (A6 item 1,
// approval condition F2): host_capacity, then host_implement_limit (each
// outside [MinDeclaredLimit, MaxDeclaredLimit]), then host_group_limits: more
// than MaxHostGroupLimits RAW entries names bare host_group_limits; otherwise
// the first offending key in sorted byte order (a duplicate, a reserved key,
// a key outside ValidHostGroupLimitKey, or a value outside the range) names
// HostGroupLimitField(key).
//
// rawGroupKeys is the host_group_limits keys exactly as decoded, duplicates
// included; nil means the map's own keys (a decoded map holds no duplicate).
// A raw key the map lacks reads as value 0, out of range, so an inconsistent
// caller fails closed.
func (h Heartbeat) InvalidDeclarationField(rawGroupKeys []string) (string, DeclarationDropCause) {
	if !declaredLimitInRange(h.HostCapacity) {
		return DeclarationFieldHostCapacity, DropCauseOutOfRange
	}
	if !declaredLimitInRange(h.HostImplementLimit) {
		return DeclarationFieldHostImplementLimit, DropCauseOutOfRange
	}
	keys := rawGroupKeys
	if keys == nil {
		keys = make([]string, 0, len(h.HostGroupLimits))
		for k := range h.HostGroupLimits {
			keys = append(keys, k)
		}
	}
	if len(keys) > MaxHostGroupLimits {
		return DeclarationFieldHostGroupLimits, DropCauseTooManyEntries
	}
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	for i, k := range sorted {
		var cause DeclarationDropCause
		switch {
		case i+1 < len(sorted) && sorted[i+1] == k:
			cause = DropCauseDuplicateKey
		case k == HostGroupLimitKeyCapacity || k == HostGroupLimitKeyImplement:
			cause = DropCauseReservedKey
		case !validGroupName(k):
			cause = DropCauseInvalidKey
		default:
			if v, ok := h.HostGroupLimits[k]; !ok || v < MinDeclaredLimit || v > MaxDeclaredLimit {
				cause = DropCauseOutOfRange
			}
		}
		if cause != "" {
			return HostGroupLimitField(k), cause
		}
	}
	return "", ""
}

// ValidHostGroupLimitKey reports whether key may name a host_group_limits
// entry (ADR-094 A6 item 1): it matches the workflow-v2 group-name pattern
// ^[a-z0-9][a-z0-9._-]{0,62}$ exactly, with no case or whitespace folding,
// and is not a reserved key (capacity, implement).
func ValidHostGroupLimitKey(key string) bool {
	return key != HostGroupLimitKeyCapacity && key != HostGroupLimitKeyImplement && validGroupName(key)
}

// validGroupName is the workflow-v2 group-name pattern, as a byte loop.
func validGroupName(key string) bool {
	if key == "" || len(key) > MaxHostGroupLimitKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// EchoSafeHostGroupLimitKey reports whether key may be echoed inside
// host_group_limits.<key>: 1..64 bytes of [A-Za-z0-9._-]. It is deliberately
// WIDER than ValidHostGroupLimitKey, so an offending key such as capacity,
// Verify or a 64-byte key is named in full, and narrow enough that no
// arbitrary dispatcher text reaches the row or a reader. A reader that
// re-validates a stored dropped_declaration uses this grammar
// (ValidDroppedDeclaration), never ValidHostGroupLimitKey.
func EchoSafeHostGroupLimitKey(key string) bool {
	if key == "" || len(key) > maxEchoSafeKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// HostGroupLimitField names a host_group_limits entry in dropped_declaration
// and in a 400's details.field: host_group_limits.<key> when the key is
// echo-safe, else bare host_group_limits.
func HostGroupLimitField(key string) string {
	if EchoSafeHostGroupLimitKey(key) {
		return DeclarationFieldHostGroupLimits + "." + key
	}
	return DeclarationFieldHostGroupLimits
}

// ValidDroppedDeclaration reports whether field is a dropped_declaration value
// this package can produce: host_capacity, host_implement_limit,
// host_group_limits, or host_group_limits.<key> with an echo-safe key. A
// reader re-validates a stored value with it before rendering.
func ValidDroppedDeclaration(field string) bool {
	switch field {
	case DeclarationFieldHostCapacity, DeclarationFieldHostImplementLimit, DeclarationFieldHostGroupLimits:
		return true
	}
	key, ok := strings.CutPrefix(field, DeclarationFieldHostGroupLimits+".")
	return ok && EchoSafeHostGroupLimitKey(key)
}

// ParseHostGroupLimitList parses a `<name>=<n>` host group-limit list
// (fishhawkd's --default-host-group-limit / FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS,
// ADR-094 A6 item 2(b), under ADR-104 A4 item 1's entry rules). Each entry is
// trimmed and must be <name>=<n>, with a ValidHostGroupLimitKey name and a
// value strconv.Atoi parses into [MinDeclaredLimit, MaxDeclaredLimit]. An
// empty entry, a missing `=`, a duplicate, reserved or invalid name, an
// invalid value, or more than MaxHostGroupLimits entries is an error naming
// the entry. No entries returns (nil, nil).
func ParseHostGroupLimitList(entries []string) (map[string]int, error) {
	if len(entries) > MaxHostGroupLimits {
		return nil, fmt.Errorf("holds %d entries; at most %d are allowed", len(entries), MaxHostGroupLimits)
	}
	var out map[string]int
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		name, value, ok := strings.Cut(entry, "=")
		if entry == "" {
			return nil, fmt.Errorf("entry %q is empty; each entry is <name>=<n>", raw)
		}
		if !ok {
			return nil, fmt.Errorf("entry %q is not <name>=<n>", raw)
		}
		if name == HostGroupLimitKeyCapacity || name == HostGroupLimitKeyImplement {
			return nil, fmt.Errorf("entry %q names the reserved group %q; host_capacity and host_implement_limit size it", raw, name)
		}
		if !ValidHostGroupLimitKey(name) {
			return nil, fmt.Errorf("entry %q has an invalid name; a name matches ^[a-z0-9][a-z0-9._-]{0,62}$", raw)
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < MinDeclaredLimit || n > MaxDeclaredLimit {
			return nil, fmt.Errorf("entry %q has an invalid value; it must be an integer in %d..%d", raw, MinDeclaredLimit, MaxDeclaredLimit)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("entry %q duplicates an earlier %q entry", raw, name)
		}
		if out == nil {
			out = make(map[string]int, len(entries))
		}
		out[name] = n
	}
	return out, nil
}

// declaredLimitInRange reports whether v is absent or within
// [MinDeclaredLimit, MaxDeclaredLimit].
func declaredLimitInRange(v *int) bool {
	return v == nil || (*v >= MinDeclaredLimit && *v <= MaxDeclaredLimit)
}

// RefusalValid reports whether ref's code, disposition and budget_source are
// on-grammar: a 1..MaxCodeLen byte code from [a-z0-9_:.-], a disposition in
// the closed set, and a budget_source that is empty or, on a budget_blocked
// entry only, in the closed set.
func RefusalValid(ref RunRefusal) bool {
	if !validCode(ref.Code) || !ref.Disposition.Valid() {
		return false
	}
	if ref.BudgetSource != "" {
		if ref.Disposition != DispositionBudgetBlocked || !ValidBudgetSource(ref.BudgetSource) {
			return false
		}
	}
	return true
}

// DropInvalidRefusals removes every entry RefusalValid refuses, keeping the
// rest in order, and returns how many it dropped (#5489 condition H3).
func (h *Heartbeat) DropInvalidRefusals() int {
	kept := h.RunRefusals[:0]
	dropped := 0
	for _, ref := range h.RunRefusals {
		if !RefusalValid(ref) {
			dropped++
			continue
		}
		kept = append(kept, ref)
	}
	h.RunRefusals = kept
	return dropped
}

// BoundFields bounds the dispatcher-authored fields instead of refusing them,
// so one bad value cannot blank a dispatcher. Each refusal's detail and the
// tick_failure_code get BoundText. A non-empty tick_failure_code that is then
// still outside the refusal-code grammar (1..MaxCodeLen bytes of
// [a-z0-9_:.-]) becomes TickFailureCodeInvalid: the field is copied to every
// item the record decides, so it carries a code, never free text.
func (h *Heartbeat) BoundFields() {
	if h.TickFailureCode = BoundText(h.TickFailureCode); h.TickFailureCode != "" && !validCode(h.TickFailureCode) {
		h.TickFailureCode = TickFailureCodeInvalid
	}
	for i := range h.RunRefusals {
		h.RunRefusals[i].Detail = BoundText(h.RunRefusals[i].Detail)
	}
}

// BoundText drops invalid UTF-8 and control runes and cuts the result at
// MaxTextLen bytes on a rune boundary: the dispatcher's boundHostDispatchText
// rule (backend/internal/mcpserver/host_dispatcher_loop.go).
func BoundText(s string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(s, "") {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) <= MaxTextLen {
		return out
	}
	cut := MaxTextLen
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

// StaleAfter is the freshness window for a heartbeat whose interval_seconds is
// intervalSeconds: StaleTicks intervals, with the interval clamped to
// [MinIntervalSeconds, MaxIntervalSeconds] (on the float, before the Duration
// conversion) or DefaultInterval when it is absent or not positive. A huge
// interval therefore cannot keep a dead dispatcher fresh.
func StaleAfter(intervalSeconds float64) time.Duration {
	interval := DefaultInterval
	if intervalSeconds > 0 {
		secs := min(max(intervalSeconds, MinIntervalSeconds), MaxIntervalSeconds)
		interval = time.Duration(secs * float64(time.Second))
	}
	return StaleTicks * interval
}

func validCode(code string) bool {
	if code == "" || len(code) > MaxCodeLen {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == ':', c == '.', c == '-':
		default:
			return false
		}
	}
	return true
}

// isCanonicalUUID reports whether s is a lowercase 8-4-4-4-12 hex UUID, the
// form the server mints and compares run and stage ids in.
func isCanonicalUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}
