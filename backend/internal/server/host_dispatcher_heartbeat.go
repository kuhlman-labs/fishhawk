package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"strconv"

	"github.com/kuhlman-labs/fishhawk/backend/internal/dberr"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// hostDispatcherHeartbeatMaxBodyBytes caps the heartbeat body. A full
// heartbeat (hostdispatcher.MaxRunRefusals entries with bounded details) fits
// well under it.
const hostDispatcherHeartbeatMaxBodyBytes = 256 << 10

// handleHostDispatcherHeartbeat serves POST /v0/host-dispatchers/heartbeat
// (#5489, ADR-104 Amendment A2): a host dispatcher's per-tick state snapshot,
// upserted per (account, host). Since ADR-094 Amendment A5 (#5614) the
// snapshot may also DECLARE the host's admission limits (host_capacity,
// host_implement_limit) for that same (account, host), and since Amendment A6
// (#5661) the limits of its other host-scoped groups (host_group_limits, a
// map of group name to limit). The three parts form ONE declaration. The
// route is not
// run-scoped, so the run account sweep does not apply: the host label comes
// from the token's host-dispatcher/<host> subject and the account from the
// token row, never from the body. The ladder, in order:
//
//  1. no heartbeat repository wired: 503 not_configured;
//  2. requireWriteScope(write:runs): anonymous 401 authentication_required, a
//     token without write:runs 403 insufficient_scope;
//  3. a subject that is not a valid host-dispatcher/<host>: 403
//     host_dispatcher_subject_required;
//  4. a body over 256 KiB, malformed JSON or an unknown key (a `host` or
//     `account_id` key included): 400 validation_failed;
//  5. a value of the wrong JSON type in the declaration (ADR-104 A2 item 5,
//     ADR-094 A6 item 1: a type error is structural), checked host_capacity,
//     then host_implement_limit, then host_group_limits: a host_capacity or
//     host_implement_limit that is not an integer literal (a string, a
//     fraction or exponent, a boolean, an object or an array), or a
//     host_group_limits that is not an object (a string, number, boolean or
//     array), answers 400 validation_failed naming that field; a
//     host_group_limits entry that is not an integer literal (JSON null
//     included) answers 400 naming host_group_limits.<key> (bare
//     host_group_limits when the key is not echo-safe). JSON null for a whole
//     field reads absent. An integer literal that overflows int is NOT a type
//     error: it is out of range (condition C3);
//  6. a structural Validate failure: 400 validation_failed naming the field;
//  7. otherwise drop off-grammar run_refusals entries, bound each detail, fold
//     an off-grammar tick_failure_code to hostdispatcher.TickFailureCodeInvalid,
//     and drop the WHOLE three-part declaration when any part is invalid: a
//     value outside 1..64, a reserved, invalid or DUPLICATE host_group_limits
//     key, or more than 16 raw host_group_limits keys
//     (hostdispatcher.Heartbeat.InvalidDeclarationField over the raw decoded
//     keys, then the single clearing point DropDeclaration; A5 item 1, A6
//     item 1). Then upsert under the server clock: 200
//     hostdispatcher.HeartbeatResponse {dropped_refusals, dropped_declaration
//     (omitted when none), host_label (the subject's)}. The upsert replaces
//     the whole payload, so a heartbeat that omits a declaration field removes
//     that field's earlier declaration, and a dropped declaration carries no
//     earlier declaration forward. A store failure answers 503 when the
//     database is unavailable, else 500.
//
// A heartbeat writes no audit row: it is operational state, not an event, and
// a write every tick would flood the chain.
func (s *Server) handleHostDispatcherHeartbeat(w http.ResponseWriter, r *http.Request) {
	repo := s.cfg.HostDispatcherHeartbeatRepo
	if repo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "not_configured",
			"host-dispatcher heartbeat store is not configured", nil)
		return
	}
	if !s.requireWriteScope(w, r, hostdispatcher.ScopeWriteRuns) {
		return
	}
	id := IdentityFrom(r.Context())
	label, err := hostdispatcher.ParseSubject(id.Subject)
	if err != nil {
		s.writeError(w, r, http.StatusForbidden, "host_dispatcher_subject_required",
			"only a host-dispatcher/<host> token may write a heartbeat", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, hostDispatcherHeartbeatMaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var in heartbeatIngestBody
	if err := dec.Decode(&in); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"heartbeat body exceeds 256 KiB", map[string]any{"field": "body"})
			return
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"heartbeat body is not valid JSON or contains unknown fields",
			map[string]any{"field": "body", "error": err.Error()})
		return
	}
	if field, want, got := in.wrongTypeDeclaration(); field != "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("hostdispatcher: heartbeat %s must be %s; got %s", field, want, got),
			map[string]any{"field": field})
		return
	}
	hb := in.heartbeat()
	if err := hb.Validate(); err != nil {
		field := "body"
		var ve *hostdispatcher.ValidationError
		if errors.As(err, &ve) {
			field = ve.Field
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(),
			map[string]any{"field": field})
		return
	}
	dropped := hb.DropInvalidRefusals()
	hb.BoundFields()
	// The raw keys carry what the decoded map cannot: a duplicate key, and
	// the raw entry count the 16-entry cap counts (approval condition F2).
	droppedDeclaration, dropCause := hb.InvalidDeclarationField(in.rawGroupKeys())
	if droppedDeclaration != "" {
		hb.DropDeclaration(droppedDeclaration)
	}
	rec := dispatcherheartbeat.Record{
		AccountID:               id.AccountID,
		HostLabel:               label,
		TokenID:                 id.TokenID,
		Heartbeat:               hb,
		DroppedDeclaration:      droppedDeclaration,
		DroppedDeclarationCause: dropCause,
		ReceivedAt:              s.nowFunc().UTC(),
	}
	if err := repo.Upsert(r.Context(), rec); err != nil {
		if dberr.IsUnavailable(err) {
			s.writeDBUnavailable(w, r)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"failed to store the heartbeat", map[string]any{internalCauseKey: err.Error()})
		return
	}
	s.writeJSON(w, r, http.StatusOK, hostdispatcher.HeartbeatResponse{
		DroppedRefusals:    dropped,
		DroppedDeclaration: droppedDeclaration,
		HostLabel:          label,
	})
}

// heartbeatIngestBody is the strict ingest decode target: the wire heartbeat
// with its three declaration fields shadowed (a depth-0 field beats the
// embedded one for the same JSON key, and DisallowUnknownFields still knows
// every key). declaredLimitLiteral tells an overflowing integer literal (out
// of range, condition C3) apart from a non-integer (structural); decoding into
// *int would report both as the same *json.UnmarshalTypeError.
// declaredGroupLimitsLiteral does the same per host_group_limits entry and
// also keeps the RAW keys, because a map decode silently collapses a
// duplicate key.
type heartbeatIngestBody struct {
	hostdispatcher.Heartbeat
	HostCapacity       *declaredLimitLiteral       `json:"host_capacity"`
	HostImplementLimit *declaredLimitLiteral       `json:"host_implement_limit"`
	HostGroupLimits    *declaredGroupLimitsLiteral `json:"host_group_limits"`
}

// wrongTypeDeclaration returns the first declaration field whose value has
// the wrong JSON type (host_capacity, then host_implement_limit, then
// host_group_limits as a whole, then its first non-integer entry in decoded
// order), what it must be, and what it was.
func (b heartbeatIngestBody) wrongTypeDeclaration() (field, want, got string) {
	integer := fmt.Sprintf("an integer from %d to %d", hostdispatcher.MinDeclaredLimit, hostdispatcher.MaxDeclaredLimit)
	if b.HostCapacity != nil && b.HostCapacity.notInteger != "" {
		return hostdispatcher.DeclarationFieldHostCapacity, integer, b.HostCapacity.notInteger
	}
	if b.HostImplementLimit != nil && b.HostImplementLimit.notInteger != "" {
		return hostdispatcher.DeclarationFieldHostImplementLimit, integer, b.HostImplementLimit.notInteger
	}
	if g := b.HostGroupLimits; g != nil {
		if g.notObject != "" {
			return hostdispatcher.DeclarationFieldHostGroupLimits, "an object mapping a host group name to " + integer, g.notObject
		}
		if g.notInteger != "" {
			return hostdispatcher.HostGroupLimitField(g.notIntegerKey), integer, g.notInteger
		}
	}
	return "", "", ""
}

// rawGroupKeys returns host_group_limits' keys as decoded, duplicates
// included; nil when the field is absent.
func (b heartbeatIngestBody) rawGroupKeys() []string {
	if b.HostGroupLimits == nil {
		return nil
	}
	return b.HostGroupLimits.keys
}

// heartbeat returns the wire heartbeat carrying the decoded declaration. An
// empty host_group_limits object reads absent (nil), as JSON null does.
func (b heartbeatIngestBody) heartbeat() hostdispatcher.Heartbeat {
	hb := b.Heartbeat
	hb.HostCapacity = b.HostCapacity.intPtr()
	hb.HostImplementLimit = b.HostImplementLimit.intPtr()
	hb.HostGroupLimits = nil
	if b.HostGroupLimits != nil && len(b.HostGroupLimits.values) > 0 {
		hb.HostGroupLimits = maps.Clone(b.HostGroupLimits.values)
	}
	return hb
}

// declaredGroupLimitsLiteral is the decoded host_group_limits object. JSON
// null for the whole field never reaches UnmarshalJSON (absent).
type declaredGroupLimitsLiteral struct {
	// keys is every key in decoded order, duplicates included.
	keys []string
	// values holds each key's integer (the last one for a duplicate key,
	// which drops the declaration anyway).
	values map[string]int
	// notObject describes a whole value that is not an object; empty for an
	// object.
	notObject string
	// notIntegerKey and notInteger name the first entry, in decoded order,
	// whose value is not an integer literal, and what it was.
	notIntegerKey string
	notInteger    string
}

// UnmarshalJSON walks the object with json.Decoder tokens, so key order is
// kept and a duplicate key is SEEN (a map decode would collapse it). It
// records and never fails, so decoding continues and an unknown key
// elsewhere in the body still answers its own 400.
func (d *declaredGroupLimitsLiteral) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '{' {
		_, d.notObject = parseDeclaredLimitLiteral(b)
		if d.notObject == "" {
			d.notObject = "an integer"
		}
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if _, err := dec.Token(); err != nil {
		d.notObject = "an unreadable object"
		return nil
	}
	d.values = map[string]int{}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			d.notObject = "an unreadable object"
			return nil
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			d.notObject = "an unreadable object"
			return nil
		}
		v, notInteger := parseDeclaredLimitLiteral(raw)
		if notInteger != "" && d.notInteger == "" {
			d.notIntegerKey, d.notInteger = key, notInteger
		}
		d.keys = append(d.keys, key)
		d.values[key] = v
	}
	return nil
}

// declaredLimitLiteral is one decoded declaration value. JSON null never
// reaches UnmarshalJSON (encoding/json sets the pointer field nil: absent).
type declaredLimitLiteral struct {
	// value is the integer; an integer literal that overflows int saturates
	// to math.MaxInt or math.MinInt, so DropInvalidDeclaration drops it.
	value int
	// notInteger describes a non-integer value ("a string", ...); empty for
	// an integer literal.
	notInteger string
}

// UnmarshalJSON records the value and never fails, so decoding continues and
// an unknown key elsewhere in the body still answers its own 400.
func (d *declaredLimitLiteral) UnmarshalJSON(b []byte) error {
	d.value, d.notInteger = parseDeclaredLimitLiteral(b)
	return nil
}

func (d *declaredLimitLiteral) intPtr() *int {
	if d == nil {
		return nil
	}
	v := d.value
	return &v
}

// parseDeclaredLimitLiteral reads one JSON value the decoder has already
// syntax-checked. Only -?[0-9]+ is an integer literal: 4.0 and 4e0 are not.
func parseDeclaredLimitLiteral(b []byte) (int, string) {
	if len(b) == 0 {
		return 0, "an empty value"
	}
	digits := b
	if digits[0] == '-' {
		digits = digits[1:]
	}
	integer := len(digits) > 0
	for _, c := range digits {
		if c < '0' || c > '9' {
			integer = false
			break
		}
	}
	if integer {
		n, err := strconv.ParseInt(string(b), 10, strconv.IntSize)
		var ne *strconv.NumError
		if errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) {
			if b[0] == '-' {
				return math.MinInt, ""
			}
			return math.MaxInt, ""
		}
		if err == nil {
			return int(n), ""
		}
	}
	switch b[0] {
	case '"':
		return 0, "a string"
	case 't', 'f':
		return 0, "a boolean"
	case '{':
		return 0, "an object"
	case '[':
		return 0, "an array"
	case 'n':
		return 0, "null"
	}
	return 0, "a non-integer number"
}
