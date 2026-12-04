package server

// audit_export.go implements GET /v0/audit/export — the producer half
// of the compliance-export contract (ADR-008 / ADR-054, #1604). It
// assembles the EXACT Export v1 wire shape the external verifier
// consumes.
//
// LOCKSTEP CONTRACT: the wire structs below mirror
// verifier/internal/audit/export.go field-for-field and tag-for-tag.
// That verifier file is the BINDING definition (ADR-054): its
// ParseExport calls json.Decoder.DisallowUnknownFields, so ANY extra
// field anywhere in the body — including nested objects — makes the
// verifier reject the export. Continuation/partiality markers
// therefore ride RESPONSE HEADERS (X-Fishhawk-Export-Complete /
// X-Fishhawk-Export-Next-Cursor), never the body; the body stays the
// pure three-field Export v1 so every page byte-parses through
// ParseExport and, being whole-run bounded, independently passes
// VerifyExport. The exact-mirror-struct + strict-decode + hash
// recompute test in audit_export_test.go fails if the producer ever
// drifts from this contract. The verifier package is `internal`, so
// it cannot be imported here (Go internal-package rule); the byte
// compatibility is pinned instead by backend/internal/audit's
// canonical fixture, shared with verifier/internal/audit.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

// scopeAuditExport gates every bulk-export surface: this endpoint, the
// CSV projection, and the canned agent-changes report (E9.5 / #1608,
// ADR-054). Bulk evidence export is the exfiltration-shaped operation —
// a different risk class than the per-run reads the UI performs — so a
// dedicated scope keeps export-capable tokens enumerable and revocable
// independently. Cookie-session operators (GitHub OAuth, no scope list)
// bypass per requireWriteScope's established contract; anonymous
// callers are 401, tokens without the scope 403. The scope is in
// operatorDefaultScopes (backend/cmd/fishhawkd/token.go), so new
// operator tokens carry it and `token migrate --apply` promotes
// existing subset tokens. Holding the scope is not sufficient on the two
// EXPORT surfaces: an agent identity holding it is still refused there by
// refuseAgentAuditExport (#6009); the agent-changes report is unaffected.
const scopeAuditExport = "read:audit-export"

// errCodeAuditExportRequiresHuman is the 403 code both compliance-export
// projections (GET /v0/audit/export and /v0/audit/export.csv) answer an
// agent identity with (#6009, Captain ruling D25 A).
const errCodeAuditExportRequiresHuman = "audit_export_requires_human"

// refuseAgentAuditExport refuses every AGENT identity on the compliance
// export (#6009, Captain ruling D25 A). The export returns audit payloads
// raw, including captain_request_* question and answer text, outside the
// CAPTAIN REQUEST untrusted-text envelope GET /v0/audit applies (ADR-159
// D6), so an agent must not read it. The agent families are the ones
// isAgentSubject classifies: operator-agent/ tokens, run-bound mcp:run:<uuid>
// tokens, first-officer seats, watch seats and the host dispatcher. A human
// token or a Web UI cookie session is admitted and keeps the complete,
// verifiable chain: no row is withheld, so prev_hash verification is
// unaffected. Scopes are unchanged (operatorDefaultScopes and its oauthas
// mirror still grant read:audit-export); this is a handler-side refusal.
//
// It runs FIRST in both handlers, before the read:audit-export scope check,
// the 503 config probe and any repository read, so an agent learns nothing
// and a run-bound token without the scope still gets the named code. An
// anonymous caller is not an agent subject, so it still reaches the 401. The
// refusal writes no audit row (ADR-143 D1: a refusal has no side effect). It
// is classified under ADR-143 D2 exclusion (v) in human_only_actions.go.
//
// The residual is the ADR-040 trust model's: an agent session presenting a
// human operator's token is indistinguishable from that human and is
// treated as one. It reports whether it wrote the refusal.
func (s *Server) refuseAgentAuditExport(w http.ResponseWriter, r *http.Request) bool {
	id := IdentityFrom(r.Context())
	if !isAgentSubject(id.Subject) {
		return false
	}
	s.writeError(w, r, http.StatusForbidden, errCodeAuditExportRequiresHuman,
		"the audit export returns audit payloads raw, outside the CAPTAIN REQUEST envelope (ADR-159 D6), "+
			"so an agent identity cannot read it (#6009); use a human token or Web UI session, "+
			"or read GET /v0/audit, which returns captain_request_* payloads inside the envelope",
		map[string]any{"subject": id.Subject, "remedy": "a human token or Web UI session, or GET /v0/audit"})
	return true
}

// exportSchemaV1 is the schema string the verifier's ExportSchemaV1
// recognizes. Duplicated as a literal (not imported) because the
// verifier package is internal to the verifier module; drift is caught
// by the strict-decode mirror test asserting schema == "v1".
const exportSchemaV1 = "v1"

// exportGlobalChainKey is the reserved runs-map key under which the
// UNTENANTED run-less chain partition (account_id IS NULL) is
// exported. Since ADR-057 / #1828 the run-less rows chain per
// account_id, so each tenant account's partition is emitted under its
// own account-UUID key alongside this one — every key an
// independently-verifiable chain. All these keys parse as valid UUIDs
// in the verifier's VerifyExport run walk; the entries carry
// run_id:null — exactly the value their hashes were computed over via
// HashInputs — so each partition verifies with no verifier change.
// Real run IDs and account IDs are random v4/v7 UUIDs, so the
// reserved nil-UUID key cannot collide and a run/account key
// collision is negligible (122 random bits). The untenanted partition
// under this key is OPERATOR-ONLY since #2097: a tenant caller sees
// only its own account partition (callerRunlessScope /
// assembleRunlessPartitions), never this key nor another tenant's.
const exportGlobalChainKey = "00000000-0000-0000-0000-000000000000"

// Export-page bounding is at WHOLE-RUN granularity: a run's entire
// chain is emitted on one page (never split), so every page
// independently passes VerifyExport from each run's nil-prev_hash
// genesis entry. The limit bounds the number of RUNS per page.
const (
	exportDefaultRunLimit = 50
	exportMaxRunLimit     = 200
	// exportRunPageSize bounds the repository ListRuns page while
	// materializing the filtered run set in memory. v0 volumes; the
	// same in-memory posture calibration.go / reads.go document. SQL
	// push-down of the created_at range + keyset is a follow-up when
	// volume demands (it would require an sqlc regeneration this
	// change deliberately avoids).
	exportRunPageSize = 500
)

// exportResponse mirrors verifier/internal/audit/audit.Export.
type exportResponse struct {
	Schema     string                   `json:"schema"`
	ExportedAt time.Time                `json:"exported_at"`
	Runs       map[string]exportRunData `json:"runs"`
}

// exportRunData mirrors verifier/internal/audit/audit.RunData.
// SigningKey carries omitempty so a run that never issued a key
// serializes without the field, matching the verifier's optional
// signing_key (its chain walk does not require it).
type exportRunData struct {
	SigningKey   *exportSigningKey `json:"signing_key,omitempty"`
	AuditEntries []exportEntry     `json:"audit_entries"`
}

// exportSigningKey mirrors verifier/internal/audit/audit.SigningKey.
// PublicKey is base64 so the export stays text-safe.
type exportSigningKey struct {
	PublicKey string    `json:"public_key"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// exportEntry mirrors verifier/internal/audit/audit.Entry. The
// nullable pointer fields carry NO omitempty so they serialize as
// explicit JSON nulls — exactly the value their hashes were computed
// over, and exactly what the verifier's Entry expects to decode.
type exportEntry struct {
	ID           uuid.UUID       `json:"id"`
	Sequence     int64           `json:"sequence"`
	RunID        *uuid.UUID      `json:"run_id"`
	StageID      *uuid.UUID      `json:"stage_id"`
	Timestamp    time.Time       `json:"ts"`
	Category     string          `json:"category"`
	ActorKind    *string         `json:"actor_kind"`
	ActorSubject *string         `json:"actor_subject"`
	Payload      json.RawMessage `json:"payload"`
	PrevHash     *string         `json:"prev_hash"`
	EntryHash    string          `json:"entry_hash"`
}

// exportCursor is the keyset continuation token. base64(JSON) of the
// last run on the prior page; resume scans the materialized order for
// the first run strictly after this (created_at, id) pair. Value-based
// (not offset-based) so a run created between pages — which sorts
// before the cursor position in created_at DESC order — is skipped by
// value rather than shifting an index.
type exportCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        uuid.UUID `json:"id"`
}

// exportPage is the resolved run-selection page shared by the JSON and
// CSV export handlers. It is the single run-selection code path: query
// parsing, run_id XOR repo/date mutual exclusion, limit/cursor
// validation, created_at DESC keyset paging. Both handlers project the
// SAME page — the CSV endpoint is a projection over this shared layer,
// never a parallel query path.
type exportPage struct {
	page          []*run.Run
	includeGlobal bool
	firstPage     bool // this is the first page (empty cursor)
	complete      bool
	nextCursor    string
}

// resolveExportPage performs the shared run-selection and keyset paging
// for both export handlers. It parses the query, enforces the ADR-054
// run_id/repo-date mutual exclusion, validates limit and cursor,
// materializes the selected run set, sorts it created_at DESC / id DESC,
// and returns the bounded page. On any validation or selection error it
// writes the error response itself and returns ok=false, so the caller
// must return immediately without writing anything more. The nil-repo
// fail-closed 503 check stays in each handler (before this call).
func (s *Server) resolveExportPage(w http.ResponseWriter, r *http.Request) (*exportPage, bool) {
	q := r.URL.Query()
	rawRunIDs := q["run_id"]
	explicitMode := len(rawRunIDs) > 0
	repo := q.Get("repo")
	rawFrom := q.Get("from")
	rawTo := q.Get("to")

	// The explicit run-id set and the filter shape (repo/date) are the
	// two mutually exclusive filtering modes per ADR-054.
	if explicitMode && (repo != "" || rawFrom != "" || rawTo != "") {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id cannot be combined with repo, from, or to",
			map[string]any{"field": "run_id"})
		return nil, false
	}

	limit, err := parseLimit(q.Get("limit"), exportDefaultRunLimit, exportMaxRunLimit)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			err.Error(), map[string]any{"field": "limit"})
		return nil, false
	}

	includeGlobal := q.Get("include_global") != "false"

	cursor, err := decodeExportCursor(q.Get("cursor"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "cursor_invalid", err.Error(), nil)
		return nil, false
	}

	var selected []*run.Run
	if explicitMode {
		selected, err = s.selectExplicitRuns(r.Context(), w, r, rawRunIDs)
		if err != nil {
			// selectExplicitRuns already wrote the error response.
			return nil, false
		}
	} else {
		selected, err = s.selectFilteredRuns(r.Context(), w, r, repo, rawFrom, rawTo)
		if err != nil {
			return nil, false
		}
	}

	// Deterministic order for keyset paging: created_at DESC, id DESC
	// (the repository's order + tiebreak).
	sort.Slice(selected, func(i, j int) bool {
		if !selected[i].CreatedAt.Equal(selected[j].CreatedAt) {
			return selected[i].CreatedAt.After(selected[j].CreatedAt)
		}
		return selected[i].ID.String() > selected[j].ID.String()
	})

	// Keyset continuation: skip to the first run strictly after the
	// cursor pair, then take up to `limit` runs. More remaining ⇒ this
	// page is partial.
	start := 0
	if cursor != nil {
		for start < len(selected) && !runAfterCursor(selected[start], cursor) {
			start++
		}
	}
	remaining := selected[start:]
	page := remaining
	complete := true
	var nextCursor string
	if len(remaining) > limit {
		page = remaining[:limit]
		complete = false
		last := page[len(page)-1]
		nextCursor = encodeExportCursor(exportCursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}

	return &exportPage{
		page:          page,
		includeGlobal: includeGlobal,
		firstPage:     cursor == nil,
		complete:      complete,
		nextCursor:    nextCursor,
	}, true
}

// handleAuditExport implements GET /v0/audit/export.
func (s *Server) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	// Authorization before anything else: an agent identity is refused
	// first (#6009), then an unauthenticated caller or a token without the
	// scope learns nothing, not even whether export is configured.
	if s.refuseAgentAuditExport(w, r) {
		return
	}
	if !s.requireWriteScope(w, r, scopeAuditExport) {
		return
	}
	// Fail closed: a compliance artifact must not silently omit its
	// inputs. All three repositories are required.
	if s.cfg.AuditRepo == nil || s.cfg.RunRepo == nil || s.cfg.SigningRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "audit_export_unconfigured",
			"audit export requires configured audit, run, and signing repositories", nil)
		return
	}

	ep, ok := s.resolveExportPage(w, r)
	if !ok {
		// resolveExportPage already wrote the error response.
		return
	}
	// Account-scope the page (ADR-057 / E44.5): a tenant can only export its
	// own (and untenanted) run evidence. The run-less chain partitions below
	// have no owning run and stay unfiltered.
	ep.page = accountVisiblePage(r, ep.page)

	resp := exportResponse{
		Schema:     exportSchemaV1,
		ExportedAt: s.nowFunc().UTC(),
		Runs:       make(map[string]exportRunData, len(ep.page)+1),
	}
	for _, rn := range ep.page {
		rd, aerr := s.assembleRunData(r.Context(), rn.ID)
		if aerr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"assemble run export failed", map[string]any{"error": aerr.Error(), "run_id": rn.ID.String()})
			return
		}
		resp.Runs[rn.ID.String()] = rd
	}

	// Run-less chain partitions, one per account (ADR-057 / #1828),
	// scoped to the caller's tenant (#2097): first page only (empty
	// cursor). An operator/no-account caller gets the full view — the
	// untenanted partition under the reserved nil-UUID key even when
	// empty (so consumers can distinguish "no run-less entries" from
	// "not included" — never silently dropped, ADR-054 consequence)
	// plus every tenant partition under its account-UUID key. A tenant
	// caller gets ONLY its own account partition. Absent on
	// continuation pages (whole-chain bounding: a partition can't be
	// split) and when include_global=false.
	if ep.includeGlobal && ep.firstPage {
		if gerr := s.assembleRunlessPartitions(r.Context(), callerRunlessScope(r), resp.Runs); gerr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"list run-less chain partitions failed", map[string]any{"error": gerr.Error()})
			return
		}
	}

	// Continuation rides headers because ParseExport's
	// DisallowUnknownFields forbids any extra body field.
	w.Header().Set("X-Fishhawk-Export-Complete", strconv.FormatBool(ep.complete))
	if !ep.complete {
		w.Header().Set("X-Fishhawk-Export-Next-Cursor", ep.nextCursor)
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// accountVisiblePage filters a resolved export page to the caller's tenant
// account (ADR-057 / E44.5): runs whose account_id equals the caller's
// Identity.AccountID, plus untenanted (empty AccountID) runs, which stay
// visible. An empty caller account (bearer/operator token with no account, or
// anonymous) is no constraint — the whole page is returned, the pre-tenancy
// view. Every bulk-export surface (JSON, CSV, agent-changes report) routes its
// page through this so a tenant can never export another account's run
// evidence. The run-less chain partitions carry their OWN account scoping
// (they have no owning run to filter on): each handler routes them through
// callerRunlessScope / assembleRunlessPartitions (#2097) so a tenant sees
// only its own account partition.
func accountVisiblePage(r *http.Request, page []*run.Run) []*run.Run {
	acct := IdentityFrom(r.Context()).AccountID
	if acct == "" {
		return page
	}
	out := make([]*run.Run, 0, len(page))
	for _, rn := range page {
		if rn.AccountID == "" || rn.AccountID == acct {
			out = append(out, rn)
		}
	}
	return out
}

// runlessScope classifies a caller's visibility into the run-less
// (run_id IS NULL) chain partitions, mirroring accountVisiblePage's
// account read (ADR-057 / E44.5, #2097). It is one of three shapes:
// operator (full pre-tenancy view), a bound tenant account (own
// partition only), or the zero value (fail closed — no run-less
// partitions).
type runlessScope struct {
	// operator is true for a caller with no bound account
	// (bearer/operator token, anonymous): the full view — the
	// untenanted partition plus every tenant partition.
	operator bool
	// account, when non-nil, is the tenant caller's own account: it
	// sees ONLY this partition. Nil with operator=false is the
	// fail-closed shape.
	account *uuid.UUID
}

// callerRunlessScope resolves the caller's run-less visibility from its
// Identity.AccountID, the same read accountVisiblePage does for run
// evidence (#2097). An empty AccountID (bearer/operator token, or
// anonymous) is the operator full view. A parseable AccountID scopes the
// caller to that one account partition. An UNPARSEABLE AccountID fails
// closed to the zero value (no run-less partitions) — a malformed tenant
// binding can never widen back into the operator view.
func callerRunlessScope(r *http.Request) runlessScope {
	acct := IdentityFrom(r.Context()).AccountID
	if acct == "" {
		return runlessScope{operator: true}
	}
	parsed, err := uuid.Parse(acct)
	if err != nil {
		return runlessScope{}
	}
	return runlessScope{account: &parsed}
}

// assembleRunlessPartitions emits the run-less (run_id IS NULL) chain
// partitions into the export runs map, scoped to the caller (ADR-057 /
// #1828, #2097). Each emitted group is read via ListGlobalByAccount so
// what ships is exactly the repository's per-partition chain view — the
// same view per-account verification walks.
//
// Operator scope (no bound account): the full pre-tenancy view.
// ListGlobal enumerates which tenant partitions exist; the untenanted
// partition (reserved nil-UUID key) is ALWAYS emitted, even empty (so
// consumers can distinguish "no run-less entries" from "not included");
// every tenant partition follows under its account-UUID key when it has
// entries.
//
// Tenant scope: ONLY the caller's own account partition, emitted under
// its account-UUID key when non-empty — never the untenanted NULL
// partition nor another tenant's key. A malformed-account (nil account,
// non-operator) scope emits NOTHING (fail closed).
func (s *Server) assembleRunlessPartitions(ctx context.Context, scope runlessScope, runs map[string]exportRunData) error {
	if !scope.operator {
		// Tenant (or fail-closed) caller: only the caller's own account
		// partition, and only when it has entries.
		if scope.account == nil {
			return nil
		}
		entries, err := s.cfg.AuditRepo.ListGlobalByAccount(ctx, scope.account)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			runs[scope.account.String()] = exportRunData{AuditEntries: toExportEntries(entries)}
		}
		return nil
	}

	all, err := s.cfg.AuditRepo.ListGlobal(ctx)
	if err != nil {
		return err
	}
	seen := make(map[uuid.UUID]bool)
	var accounts []uuid.UUID
	for _, e := range all {
		if e.AccountID != nil && !seen[*e.AccountID] {
			seen[*e.AccountID] = true
			accounts = append(accounts, *e.AccountID)
		}
	}

	untenanted, err := s.cfg.AuditRepo.ListGlobalByAccount(ctx, nil)
	if err != nil {
		return err
	}
	runs[exportGlobalChainKey] = exportRunData{AuditEntries: toExportEntries(untenanted)}

	for _, acct := range accounts {
		entries, err := s.cfg.AuditRepo.ListGlobalByAccount(ctx, &acct)
		if err != nil {
			return err
		}
		runs[acct.String()] = exportRunData{AuditEntries: toExportEntries(entries)}
	}
	return nil
}

// callerRunlessEntries returns the flat run-less (run_id IS NULL) audit
// entries visible to the caller for the CSV projection, scoped exactly as
// assembleRunlessPartitions scopes the JSON export (#2097): the full
// ListGlobal set (untenanted + every tenant, interleaved) for an
// operator/no-account caller, only the caller's own account partition for
// a tenant, and nothing for a malformed-account fail-closed caller.
func (s *Server) callerRunlessEntries(ctx context.Context, r *http.Request) ([]*audit.Entry, error) {
	scope := callerRunlessScope(r)
	if scope.operator {
		return s.cfg.AuditRepo.ListGlobal(ctx)
	}
	if scope.account == nil {
		return nil, nil
	}
	return s.cfg.AuditRepo.ListGlobalByAccount(ctx, scope.account)
}

// selectExplicitRuns resolves an explicit run-id set. A compliance
// export must fail closed: a requested run that does not exist is a
// 404, never a silent omission. On any error it writes the response
// and returns a non-nil error so the caller stops.
func (s *Server) selectExplicitRuns(ctx context.Context, w http.ResponseWriter, r *http.Request, rawRunIDs []string) ([]*run.Run, error) {
	selected := make([]*run.Run, 0, len(rawRunIDs))
	for _, raw := range rawRunIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"run_id must be a valid UUID", map[string]any{"field": "run_id", "got": raw})
			return nil, err
		}
		rn, err := s.cfg.RunRepo.GetRun(ctx, id)
		if err != nil {
			if errors.Is(err, run.ErrNotFound) {
				s.writeError(w, r, http.StatusNotFound, "run_not_found",
					"requested run does not exist", map[string]any{"run_id": id.String()})
				return nil, err
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"get run failed", map[string]any{"error": err.Error()})
			return nil, err
		}
		selected = append(selected, rn)
	}
	return selected, nil
}

// selectFilteredRuns materializes the repo-filtered run set and
// applies the created_at date range in memory. On any error it writes
// the response and returns a non-nil error so the caller stops.
func (s *Server) selectFilteredRuns(ctx context.Context, w http.ResponseWriter, r *http.Request, repo, rawFrom, rawTo string) ([]*run.Run, error) {
	var from, to time.Time
	var haveFrom, haveTo bool
	if rawFrom != "" {
		t, perr := time.Parse(time.RFC3339, rawFrom)
		if perr != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"from must be an RFC3339 timestamp", map[string]any{"field": "from", "got": rawFrom})
			return nil, perr
		}
		from, haveFrom = t, true
	}
	if rawTo != "" {
		t, perr := time.Parse(time.RFC3339, rawTo)
		if perr != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"to must be an RFC3339 timestamp", map[string]any{"field": "to", "got": rawTo})
			return nil, perr
		}
		to, haveTo = t, true
	}
	if haveFrom && haveTo && from.After(to) {
		err := errors.New("from is after to")
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"from must not be after to", map[string]any{"from": rawFrom, "to": rawTo})
		return nil, err
	}

	all, err := s.materializeRuns(ctx, repo)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list runs failed", map[string]any{"error": err.Error()})
		return nil, err
	}
	selected := make([]*run.Run, 0, len(all))
	for _, rn := range all {
		if haveFrom && rn.CreatedAt.Before(from) {
			continue
		}
		if haveTo && rn.CreatedAt.After(to) {
			continue
		}
		selected = append(selected, rn)
	}
	return selected, nil
}

// materializeRuns loops ListRuns (Repo pushed down) until a short page,
// gathering every matching run. In-memory posture per calibration.go /
// reads.go; acceptable at v0 volumes.
func (s *Server) materializeRuns(ctx context.Context, repo string) ([]*run.Run, error) {
	var out []*run.Run
	offset := 0
	for {
		page, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
			Repo:   repo,
			Limit:  exportRunPageSize,
			Offset: offset,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < exportRunPageSize {
			break
		}
		offset += exportRunPageSize
	}
	return out, nil
}

// assembleRunData builds one run's export portion: its full audit
// chain plus its signing key (omitted when the run never issued one —
// e.g. local runs — which the verifier's chain walk tolerates).
func (s *Server) assembleRunData(ctx context.Context, runID uuid.UUID) (exportRunData, error) {
	entries, err := s.cfg.AuditRepo.ListForRun(ctx, runID)
	if err != nil {
		return exportRunData{}, err
	}
	rd := exportRunData{AuditEntries: toExportEntries(entries)}

	key, err := s.cfg.SigningRepo.Get(ctx, runID)
	switch {
	case err == nil:
		rd.SigningKey = &exportSigningKey{
			PublicKey: base64.StdEncoding.EncodeToString(key.PublicKey),
			IssuedAt:  key.IssuedAt.UTC(),
			ExpiresAt: key.ExpiresAt.UTC(),
		}
	case errors.Is(err, signing.ErrNotFound):
		// No key issued for this run: export with signing_key absent.
	default:
		return exportRunData{}, err
	}
	return rd, nil
}

// toExportEntries maps stored audit entries to the wire shape. Always
// returns a non-nil slice so an empty chain serializes as `[]` rather
// than `null`.
func toExportEntries(entries []*audit.Entry) []exportEntry {
	out := make([]exportEntry, 0, len(entries))
	for _, e := range entries {
		var actorKind *string
		if e.ActorKind != nil {
			v := string(*e.ActorKind)
			actorKind = &v
		}
		out = append(out, exportEntry{
			ID:           e.ID,
			Sequence:     e.Sequence,
			RunID:        e.RunID,
			StageID:      e.StageID,
			Timestamp:    e.Timestamp,
			Category:     e.Category,
			ActorKind:    actorKind,
			ActorSubject: e.ActorSubject,
			Payload:      e.Payload,
			PrevHash:     e.PrevHash,
			EntryHash:    e.EntryHash,
		})
	}
	return out
}

// runAfterCursor reports whether rn sorts strictly after the cursor
// pair under created_at DESC, id DESC ordering.
func runAfterCursor(rn *run.Run, c *exportCursor) bool {
	if !rn.CreatedAt.Equal(c.CreatedAt) {
		return rn.CreatedAt.Before(c.CreatedAt)
	}
	return rn.ID.String() < c.ID.String()
}

func encodeExportCursor(c exportCursor) string {
	raw, _ := json.Marshal(c) // cannot fail for these fields
	return base64.URLEncoding.EncodeToString(raw)
}

// decodeExportCursor returns nil for an empty cursor (first page) or a
// decoded cursor. A malformed cursor is a 400, never a silent reset to
// the first page.
func decodeExportCursor(raw string) (*exportCursor, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.URLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("cursor is not valid base64: " + cursorAcceptedInput)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c exportCursor
	if err := dec.Decode(&c); err != nil {
		return nil, errors.New("cursor is not in the expected shape: " + cursorAcceptedInput)
	}
	// Both keyset components are required: a decodable-but-incomplete
	// cursor (e.g. base64("{}")) leaves a zero created_at / nil id that
	// runAfterCursor would silently mis-order into an empty complete
	// page. Reject it as malformed rather than reset to the first page.
	if c.CreatedAt.IsZero() || c.ID == uuid.Nil {
		return nil, errors.New("cursor is missing created_at or id: " + cursorAcceptedInput)
	}
	return &c, nil
}
