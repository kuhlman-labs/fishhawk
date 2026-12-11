package server

// watch_events.go is the ADR-151 D3 watch events read (#5716):
// GET /v0/repos/{owner}/{name}/watch-events?cursor=&limit=. It returns the
// repository's audit-backed changes after an opaque cursor, delivered AT
// LEAST ONCE from the gapless repository feed (audit.RepositoryFeedReader,
// audit README "Repository feed"), plus a snapshots block of heartbeat-derived
// state that is NEVER replayed. The contract is in docs/endpoints.md, "Watch
// events read".
//
// Authorization is the watch status read's prologue, shared byte for byte
// (authorizeWatchRead). The read writes nothing: it never appends, reconciles
// or transitions (TestWatchEvents_WritesNothing).
//
// Watch seat (#5845). A watch/<repository> token reads its own repository
// only, with the watch status read's confinement: every run and campaign an
// event is bound to needs an exact account match, a referenced run elsewhere
// is omitted, and the account- and host-wide snapshots (runners, dispatchers
// and host_thresholds) are omitted and named in `unavailable` with reason
// withheld.
//
// Cursor. `w1.` + base64url(JSON {x, s, r, f}): the feed position (x the
// xact_id decimal, s the sequence), r the first 8 hex of sha256(repo), and f
// the snapshot fingerprint at issue time (empty or 16 lowercase hex; any
// other f is malformed). A malformed, unknown-version or
// other-repository cursor is a 400 invalid_watch_cursor; it is NEVER read as
// empty, because restarting at the horizon would drop the events between the
// stored position and now. A cursor beyond the cluster's transaction horizon
// (a logical dump/restore onto a new cluster) is a 400
// watch_events_cursor_ahead whose remedy is to re-initialize without a cursor.
//
// Page cursor (approval condition E1). next_cursor is the LAST EXAMINED
// position, whether that row was delivered or deliberately dropped as not
// visible, so a page of invisible rows never stalls the cursor. The page stops
// BEFORE a row only when that row's visibility READ ERRORED (named
// event_visibility read_failed, events_truncated true), so no event is ever
// skipped past. A page that is not truncated advances to the feed horizon.
// next_cursor never regresses behind the request's position.
//
// Projection. Every event carries only the allow-listed payload keys of its
// category (watchEventPayloadAllowList), each validated by class: an id must
// parse as a UUID, a token must be a bounded snake_case word (a grammar, not a
// closed-set check), a timestamp must parse,
// a SHA must be hex; anything else is dropped. Free text is returned only
// inside a watch text envelope (watchEnvelope). Every run id an event names
// (its own run_id or an allow-listed run-id field) passes runRowVisible; a
// denied or unreadable run is omitted with its paired stage id.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Watch events read limits and wire constants.
const (
	watchEventsDefaultLimit = 100
	watchEventsMaxLimit     = audit.RepositoryFeedMaxLimit

	watchCursorVersion = "w1"

	watchEventDeliveryAtLeastOnce = "at_least_once"
	watchSnapshotDelivery         = "snapshot"

	// watchThresholdCrossingWindow bounds how old an ops_monitor_alert
	// crossing may be and still be reported as the latest crossing.
	watchThresholdCrossingWindow = 24 * time.Hour
	// watchThresholdCrossingScan is how many newest crossings are read to
	// find the newest the caller may see.
	watchThresholdCrossingScan   = 20
	watchCategoryOpsMonitorAlert = "ops_monitor_alert"
)

// The watch events read's own unavailable sources.
const (
	watchSourceEventVisibility      = "event_visibility"
	watchSourceEventRunVisibility   = "event_run_visibility"
	watchSourceHostAdmissionHold    = "host_admission_hold"
	watchSourceThresholdCrossings   = "host_threshold_crossings"
	watchSourceWatchStatusSnapshots = "watch_status_snapshots"
)

// The event kinds (ADR-151 D3).
const (
	watchKindCampaignItemState   = "campaign_item_state"
	watchKindQueueHeadTransition = "queue_head_transition"
	watchKindQueueEjection       = "queue_ejection"
	watchKindAmendmentPending    = "amendment_pending"
	watchKindAmendmentSettled    = "amendment_settled"
	watchKindHoldSet             = "hold_set"
	watchKindHoldCleared         = "hold_cleared"
	watchKindPullRequestMerged   = "pull_request_merged"
)

// watchCategoryCampaignItemAdded is the one category whose kind depends on
// its payload (watchEventKind): the hotfix add is hold_set only when it set a
// dispatch hold.
const watchCategoryCampaignItemAdded = "campaign_item_added"

// watchEventKinds is the closed category-to-kind table. Every category is
// scoped to the repository by the feed: a per-run row by runs.repo, a
// run-less row by its payload campaign_id joined to campaigns.repo.
//
// Reviewed and NOT a head transition (E5(b)), so not delivered:
//   - merge_queue_yield_cleared: the entry rejoins the line FIFO at its
//     enqueued_at; the head moves only when it is later advanced, which is
//     its own merge_queue_advanced row.
//   - merge_queue_intent_withdrawn: settles a YIELDED entry, which is
//     already off the head (its yield was the transition).
//   - merge_queue_entered: an enqueue at the tail; it names no head change.
//   - merge_queue_verified: a head read passed; the head is unchanged until
//     the merge (merge_queue_merged) or ejection follows.
//
// campaign_item_added maps to campaign_item_state here and is reported as
// hold_set when its payload hold_dispatch is true (watchEventKind).
var watchEventKinds = map[string]string{
	"campaign_issue_started":       watchKindCampaignItemState,
	"campaign_issue_settled":       watchKindCampaignItemState,
	"campaign_issue_restarted":     watchKindCampaignItemState,
	"campaign_paused":              watchKindCampaignItemState,
	"campaign_item_run_abandoned":  watchKindCampaignItemState,
	"campaign_items_appended":      watchKindCampaignItemState,
	"campaign_advanced":            watchKindCampaignItemState,
	"campaign_cancelled":           watchKindCampaignItemState,
	watchCategoryCampaignItemAdded: watchKindCampaignItemState,

	"merge_queue_advanced":              watchKindQueueHeadTransition,
	"merge_queue_promoted":              watchKindQueueHeadTransition,
	"merge_queue_yielded":               watchKindQueueHeadTransition,
	"merge_queue_resumed":               watchKindQueueHeadTransition,
	"merge_queue_candidate_invalidated": watchKindQueueHeadTransition,

	"merge_queue_ejected": watchKindQueueEjection,

	"scope_amendment_requested": watchKindAmendmentPending,
	"scope_amendment_decided":   watchKindAmendmentSettled,
	"scope_amendment_lapsed":    watchKindAmendmentSettled,

	"run_dispatch_hold_set": watchKindHoldSet,

	"run_dispatch_hold_cleared": watchKindHoldCleared,
	"campaign_hold_released":    watchKindHoldCleared,

	"pr_merged":                  watchKindPullRequestMerged,
	"merge_queue_merged":         watchKindPullRequestMerged,
	"merge_observation_recorded": watchKindPullRequestMerged,
}

// watchEventKind is the kind of one row: the table's, except that a
// campaign_item_added row whose payload hold_dispatch is true is hold_set.
func watchEventKind(category string, payload map[string]any) (string, bool) {
	kind, ok := watchEventKinds[category]
	if !ok {
		return "", false
	}
	if category == watchCategoryCampaignItemAdded {
		if hold, _ := payload["hold_dispatch"].(bool); hold {
			return watchKindHoldSet, true
		}
	}
	return kind, true
}

// watchEventCategories is the feed's category filter, sorted.
func watchEventCategories() []string {
	out := make([]string, 0, len(watchEventKinds))
	for c := range watchEventKinds {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// watchFieldClass is how one allow-listed payload key is validated and
// projected.
type watchFieldClass int

const (
	// watchFieldUUID is a non-run id; it must parse as a UUID.
	watchFieldUUID watchFieldClass = iota + 1
	// watchFieldRunID names a run; it must parse as a UUID and the run
	// must pass runRowVisible.
	watchFieldRunID
	// watchFieldStageID names a stage; it must parse as a UUID and is
	// omitted with its paired run (watchFieldSpec.Run).
	watchFieldStageID
	// watchFieldToken is a server vocabulary value, validated by GRAMMAR
	// (watchTokenPattern: lowercase snake_case, at most 64 characters), not
	// by membership in its vocabulary, so a grammar-conforming value outside
	// the vocabulary is emitted raw. This bounded grammar is the accepted
	// exemption from the E7 envelope: every token key is written from a
	// server vocabulary today (TestWatchEvents_TokenClassIsBoundedGrammar).
	watchFieldToken
	// watchFieldBool and watchFieldNumber must be a JSON bool / number.
	watchFieldBool
	watchFieldNumber
	// watchFieldTime must parse as RFC 3339.
	watchFieldTime
	// watchFieldSHA must be a lowercase hex commit id.
	watchFieldSHA
	// watchFieldText is untrusted free text, returned enveloped.
	watchFieldText
	// watchFieldTextList is a list of untrusted strings, each enveloped.
	watchFieldTextList
	// watchFieldPaths is a scope-amendment path list: each element keeps
	// path (enveloped text) and operation (token).
	watchFieldPaths
)

// watchFieldSpec is one allow-listed key. Run names the run-id key a stage
// id is paired with (omitted together).
type watchFieldSpec struct {
	Class watchFieldClass
	Run   string
}

var (
	watchTokenPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)
	watchSHAPattern   = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	// watchFingerprintPattern is the only non-empty cursor fingerprint the
	// read issues (watchSnapshotFingerprint). The cursor is unsigned, so a
	// forged f of any other shape is refused rather than copied into every
	// event cursor of the page.
	watchFingerprintPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// Shorthand field specs for the allow-list.
var (
	wevUUID  = watchFieldSpec{Class: watchFieldUUID}
	wevRun   = watchFieldSpec{Class: watchFieldRunID}
	wevTok   = watchFieldSpec{Class: watchFieldToken}
	wevBool  = watchFieldSpec{Class: watchFieldBool}
	wevNum   = watchFieldSpec{Class: watchFieldNumber}
	wevTime  = watchFieldSpec{Class: watchFieldTime}
	wevSHA   = watchFieldSpec{Class: watchFieldSHA}
	wevText  = watchFieldSpec{Class: watchFieldText}
	wevPaths = watchFieldSpec{Class: watchFieldPaths}
)

// watchEventPayloadAllowList is the per-category payload allow-list
// (approval condition E4): the only payload keys an event's fields may carry,
// taken from each category's emit site. An unlisted key is dropped (actor
// subjects, server remedy prose, nested slice-ownership and dependency
// objects, contributor lists). Forge- and operator-written strings (issue
// refs, repository slugs, base refs, PR URLs, reasons, details, verdicts,
// workflow ids) are watchFieldText and returned enveloped. The payload's
// campaign_id is projected to the event's campaign_id, never into fields.
// merge_queue_candidate_invalidated has no production writer yet (#5648);
// its row is the documented intended payload.
var watchEventPayloadAllowList = map[string]map[string]watchFieldSpec{
	"campaign_issue_started": {"issue_ref": wevText, "run_id": wevRun, "runner_kind": wevTok, "runner_kind_source": wevTok},
	"campaign_issue_settled": {"issue_ref": wevText, "run_id": wevRun, "outcome": wevTok, "settled_via": wevTok,
		"state_reason": wevTok, "resolved_by": wevTok, "prior_state": wevTok},
	"campaign_issue_restarted": {"issue_ref": wevText, "prior_run_id": wevRun, "prior_state": wevTok},
	"campaign_paused":          {"issue_ref": wevText, "run_id": wevRun, "page_event": wevTok, "policy": wevTok},
	"campaign_item_run_abandoned": {"issue_ref": wevText, "item_id": wevUUID, "run_id": wevRun, "starter": wevTok,
		"reason": wevTok, "cancelled": wevBool, "winner_run_id": wevRun},
	"campaign_items_appended": {"repo": wevText, "allow_external_blockers": wevBool},
	"campaign_advanced":       {"from": wevTok, "to": wevTok},
	"campaign_cancelled":      {"from": wevTok, "items_cancelled": wevNum},
	watchCategoryCampaignItemAdded: {"repo": wevText, "item_id": wevUUID, "issue_ref": wevText, "expedited": wevBool,
		"kind": wevTok, "workflow": wevText, "reason": wevText, "position": wevNum, "hold_dispatch": wevBool,
		"hold_held_at": wevTime, "hold_expires_at": wevTime},
	"campaign_hold_released": {"hotfix_item_id": wevUUID, "hotfix_issue_ref": wevText, "reason": wevTok,
		"held_at": wevTime, "expires_at": wevTime, "released_at": wevTime, "trigger": wevTok},

	"merge_queue_advanced": {"entry_id": wevUUID, "base_ref": wevText, "prior_head_sha": wevSHA, "new_head_sha": wevSHA,
		"merge_commit_sha": wevSHA, "base_tip_sha": wevSHA, "clean": wevBool, "clean_verified": wevBool, "admission_epoch": wevNum},
	"merge_queue_promoted": {"entry_id": wevUUID, "run_id": wevRun, "repo": wevText, "base_ref": wevText,
		"old_position": wevNum, "new_position": wevNum, "reason": wevText},
	"merge_queue_yielded": {"entry_id": wevUUID, "base_ref": wevText, "head_sha": wevSHA, "yield_reason": wevTok,
		"yield_detail": wevText, "next_step": wevTok, "site": wevTok, "precedence_row": wevNum, "yielded_at": wevTime,
		"yield_revision": wevNum, "transition_from": wevTok},
	"merge_queue_resumed": {"entry_id": wevUUID, "base_ref": wevText, "step": wevTok, "action": wevTok, "head_sha": wevSHA,
		"admission_epoch": wevNum, "reason": wevTok, "next_step": wevTok, "claim_state": wevTok, "claim_path": wevTok,
		"claim_head_sha": wevSHA},
	"merge_queue_candidate_invalidated": {"candidate_id": wevUUID, "entry_id": wevUUID, "run_id": wevRun, "repo": wevText,
		"base_ref": wevText, "position": wevNum, "train_revision": wevNum, "head_sha": wevSHA, "cause": wevTok},
	"merge_queue_ejected": {"entry_id": wevUUID, "repo": wevText, "base_ref": wevText, "reason": wevTok,
		"merge_intent": wevBool, "anchored_head_sha": wevSHA, "next_step": wevTok, "fixup_routed": wevBool,
		"refusal": wevText, "forge_reason": wevTok, "forge_detail": wevText},

	"scope_amendment_requested": {"amendment_id": wevUUID, "paths": wevPaths, "reason": wevText, "remaining_budget": wevNum,
		"amendment_poll_window_seconds": wevNum, "stage_deadline_seconds_remaining": wevNum},
	"scope_amendment_decided": {"amendment_id": wevUUID, "decision": wevTok, "reason": wevText},
	"scope_amendment_lapsed": {"amendment_id": wevUUID, "trigger": wevText, "paths": wevPaths, "requested_at": wevTime,
		"decision_reason": wevText, "source": wevTok},

	"run_dispatch_hold_set":     {"action": wevTok, "reason": wevText},
	"run_dispatch_hold_cleared": {"action": wevTok, "reason": wevText},

	"pr_merged": {"pr_url": wevText, "merger": wevText, "head_sha": wevSHA, "base_sha": wevSHA},
	"merge_queue_merged": {"entry_id": wevUUID, "base_ref": wevText, "head_sha": wevSHA, "verdict_sequence": wevNum,
		"verdict_head_sha": wevSHA, "intent_sequence": wevNum, "approval_basis": wevTok, "observed_merged": wevBool,
		"resumed": wevBool},
	"merge_observation_recorded": {"run_id": wevRun, "pull_request_url": wevText, "pull_request_number": wevNum,
		"merge_commit_sha": wevSHA, "merged_at": wevTime, "observed_at": wevTime, "credential_source": wevTok,
		"pull_request_url_source": wevTok},
}

// watchCursor is the decoded cursor body.
type watchCursor struct {
	X string `json:"x"`
	S int64  `json:"s"`
	R string `json:"r"`
	F string `json:"f"`
}

// watchRepoTag is the cursor's repository binding.
func watchRepoTag(repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return hex.EncodeToString(sum[:])[:8]
}

// encodeWatchCursor renders a cursor at pos for repo with fingerprint fp.
func encodeWatchCursor(repo string, pos audit.FeedPosition, fp string) string {
	body, _ := json.Marshal(watchCursor{X: strconv.FormatUint(pos.Xact, 10), S: pos.Seq, R: watchRepoTag(repo), F: fp})
	return watchCursorVersion + "." + base64.RawURLEncoding.EncodeToString(body)
}

// The invalid_watch_cursor reasons.
const (
	watchCursorMalformed    = "malformed"
	watchCursorVersionWrong = "version"
	watchCursorRepoMismatch = "repo_mismatch"
)

// decodeWatchCursor parses a non-empty cursor for repo. It returns the
// position and fingerprint, or the refusal reason.
func decodeWatchCursor(raw, repo string) (audit.FeedPosition, string, string) {
	version, rest, ok := strings.Cut(raw, ".")
	if !ok {
		return audit.FeedPosition{}, "", watchCursorMalformed
	}
	if version != watchCursorVersion {
		return audit.FeedPosition{}, "", watchCursorVersionWrong
	}
	body, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return audit.FeedPosition{}, "", watchCursorMalformed
	}
	var c watchCursor
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return audit.FeedPosition{}, "", watchCursorMalformed
	}
	xact, err := strconv.ParseUint(c.X, 10, 64)
	// An issued cursor is never at transaction 0 (the zero position is "no
	// cursor"), so such a body is malformed, never an implicit restart.
	if err != nil || xact == 0 || c.S < 0 {
		return audit.FeedPosition{}, "", watchCursorMalformed
	}
	// f is re-encoded into every delivered event's cursor, so an unbounded
	// client-supplied value would multiply into the response body.
	if c.F != "" && !watchFingerprintPattern.MatchString(c.F) {
		return audit.FeedPosition{}, "", watchCursorMalformed
	}
	if c.R != watchRepoTag(repo) {
		return audit.FeedPosition{}, "", watchCursorRepoMismatch
	}
	return audit.FeedPosition{Xact: xact, Seq: c.S}, c.F, ""
}

// watchEventsResponse is the GET watch-events body.
type watchEventsResponse struct {
	Repo                string             `json:"repo"`
	Initialized         bool               `json:"initialized"`
	Events              []watchEvent       `json:"events"`
	EventsTruncated     bool               `json:"events_truncated"`
	NextCursor          string             `json:"next_cursor"`
	SnapshotFingerprint string             `json:"snapshot_fingerprint"`
	SnapshotChanged     bool               `json:"snapshot_changed"`
	Snapshots           *watchSnapshots    `json:"snapshots,omitempty"`
	Unavailable         []watchUnavailable `json:"unavailable"`
}

// watchEvent is one delivered audit-backed change.
type watchEvent struct {
	Cursor     string         `json:"cursor"`
	EntryID    string         `json:"entry_id"`
	Sequence   int64          `json:"sequence"`
	Kind       string         `json:"kind"`
	Category   string         `json:"category"`
	At         time.Time      `json:"at"`
	ActorKind  string         `json:"actor_kind,omitempty"`
	RunID      string         `json:"run_id,omitempty"`
	StageID    string         `json:"stage_id,omitempty"`
	CampaignID string         `json:"campaign_id,omitempty"`
	Delivery   string         `json:"delivery"`
	Fields     map[string]any `json:"fields"`
}

// watchSnapshots is the heartbeat-derived state, never replayed. A pointer
// section is omitted when its source is unavailable. HostThresholds is set on
// every read except a watch seat's, where it is withheld (#5845).
type watchSnapshots struct {
	Delivery                string                         `json:"delivery"`
	Replayed                bool                           `json:"replayed"`
	ObservedAt              time.Time                      `json:"observed_at"`
	Runners                 *[]watchRunnerSnapshot         `json:"runners,omitempty"`
	Dispatchers             *[]watchDispatcherSnapshot     `json:"dispatchers,omitempty"`
	HostThresholds          *watchHostThresholds           `json:"host_thresholds,omitempty"`
	StrandedStages          *[]watchStrandedStage          `json:"stranded_stages,omitempty"`
	DispatcherBlockedStages *[]watchDispatcherBlockedStage `json:"dispatcher_blocked_stages,omitempty"`
	PendingAmendments       *[]watchPendingAmendmentView   `json:"pending_amendments,omitempty"`
	// CrossCampaignOverlap is the contained status's cross_campaign_overlap
	// section, copied (watch_status_overlap.go).
	CrossCampaignOverlap *watchClearanceStatusSection `json:"cross_campaign_overlap,omitempty"`
}

// Runner states and dispatcher health classes.
const (
	watchRunnerBusy    = "busy"
	watchRunnerQuiet   = "quiet"
	watchRunnerUnknown = "unknown"

	watchDispatcherHealthy           = "healthy"
	watchDispatcherPausedState       = "paused"
	watchDispatcherHealthTickFailing = "tick_failing"
	watchDispatcherCappedState       = "capped"
	watchDispatcherStale             = "stale"
)

// watchRunnerSnapshot is one host's runner state. A stale heartbeat reads
// unknown.
type watchRunnerSnapshot struct {
	Host            string    `json:"host"`
	State           string    `json:"state"`
	InFlight        int       `json:"in_flight"`
	LastHeartbeatAt time.Time `json:"last_heartbeat_at"`
	AgeSeconds      int64     `json:"age_seconds"`
	Fresh           bool      `json:"fresh"`
}

// watchDispatcherSnapshot is one host dispatcher's health.
type watchDispatcherSnapshot struct {
	Host              string    `json:"host"`
	Health            string    `json:"health"`
	TickFailureCode   string    `json:"tick_failure_code,omitempty"`
	LastHeartbeatAt   time.Time `json:"last_heartbeat_at"`
	AgeSeconds        int64     `json:"age_seconds"`
	Fresh             bool      `json:"fresh"`
	StaleAfterSeconds int64     `json:"stale_after_seconds"`
}

// watchHostThresholds is the host-threshold state: the interim admission
// hold and the latest ops-monitor crossing.
type watchHostThresholds struct {
	AdmissionHold  watchAdmissionHold      `json:"admission_hold"`
	LatestCrossing *watchThresholdCrossing `json:"latest_crossing,omitempty"`
}

// watchAdmissionHold is Config.HostAdmissionHold at the read. Its freshness
// is gated by the hold itself (a stale ops monitor reads not held).
type watchAdmissionHold struct {
	Configured bool   `json:"configured"`
	Held       bool   `json:"held"`
	Host       string `json:"host,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// watchThresholdCrossing is the newest visible ops_monitor_alert row within
// watchThresholdCrossingWindow.
type watchThresholdCrossing struct {
	Sequence   int64     `json:"sequence"`
	At         time.Time `json:"at"`
	AgeSeconds int64     `json:"age_seconds"`
	Conditions []string  `json:"conditions"`
	Critical   bool      `json:"critical"`
}

// handleGetWatchEvents implements GET /v0/repos/{owner}/{name}/watch-events.
func (s *Server) handleGetWatchEvents(w http.ResponseWriter, r *http.Request) {
	sc, ok := s.authorizeWatchRead(w, r)
	if !ok {
		return
	}
	caller, repo := sc.caller, sc.repo
	if s.cfg.CampaignRepo == nil || s.cfg.RunRepo == nil || s.cfg.AuditFeed == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_events_unconfigured",
			"the watch events read requires configured campaign and run repositories and the repository audit feed", nil)
		return
	}
	q := r.URL.Query()
	limit := watchEventsDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > watchEventsMaxLimit {
			s.writeError(w, r, http.StatusBadRequest, "invalid_limit",
				"limit must be an integer from 1 to "+strconv.Itoa(watchEventsMaxLimit), nil)
			return
		}
		limit = n
	}
	rawCursor := q.Get("cursor")
	var after audit.FeedPosition
	var priorFP string
	if rawCursor != "" {
		pos, fp, reason := decodeWatchCursor(rawCursor, repo)
		if reason != "" {
			s.writeError(w, r, http.StatusBadRequest, "invalid_watch_cursor",
				"the cursor is not a watch events cursor for this repository; re-initialize by reading without a cursor",
				map[string]any{"reason": reason})
			return
		}
		after, priorFP = pos, fp
	}

	params := audit.RepositoryFeedParams{AccountID: caller, Repo: repo, Categories: watchEventCategories(), Limit: limit}
	params.After = after
	page, err := s.cfg.AuditFeed.ReadRepositoryFeed(r.Context(), params)
	if errors.Is(err, audit.ErrFeedPositionAhead) {
		s.writeError(w, r, http.StatusBadRequest, "watch_events_cursor_ahead",
			"the cursor's position is ahead of this database's transaction horizon (a restore onto a new cluster); re-initialize by reading without a cursor", nil)
		return
	}
	if err != nil {
		s.cfg.Logger.Warn("watch events feed read failed", "repo", repo, "error", err.Error())
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "read the watch events failed", nil)
		return
	}

	now := watchStatusNow()
	c := &watchComposer{
		s: s, ctx: r.Context(), caller: caller, repo: repo, filter: sc.filter, seat: sc.seat, now: now,
		runs: map[uuid.UUID]*run.Run{}, stages: map[uuid.UUID][]*run.Stage{}, local: map[uuid.UUID]bool{},
		unavSeen: map[watchUnavailable]bool{},
	}
	snapshots, snapUnavail := s.watchEventSnapshots(r.Context(), sc, now)
	fp := watchSnapshotFingerprint(snapshots, snapUnavail)

	resp := &watchEventsResponse{Repo: repo, Events: []watchEvent{}, SnapshotFingerprint: fp, Snapshots: snapshots}
	if rawCursor == "" {
		resp.Initialized = true
		resp.NextCursor = encodeWatchCursor(repo, page.Horizon, fp)
	} else {
		resp.SnapshotChanged = priorFP != fp
		events, next, stopped := c.projectWatchEvents(repo, after, priorFP, page)
		resp.Events = events
		resp.EventsTruncated = page.Truncated || stopped
		resp.NextCursor = encodeWatchCursor(repo, next, fp)
	}
	resp.Unavailable = append(append([]watchUnavailable{}, snapUnavail...), c.unavail...)
	s.writeJSON(w, r, http.StatusOK, resp)
}

// projectWatchEvents applies per-event visibility and projection to page.
// It returns the delivered events, next_cursor's position and whether the
// page stopped before a row whose visibility read errored (E1).
func (c *watchComposer) projectWatchEvents(repo string, after audit.FeedPosition, priorFP string, page audit.RepositoryFeedPage) ([]watchEvent, audit.FeedPosition, bool) {
	events := []watchEvent{}
	examined := after
	campAccts := map[uuid.UUID]string{}
	for _, fe := range page.Entries {
		ev, visible, err := c.watchEventFor(fe, campAccts)
		if err != nil {
			c.addUnavailable(watchUnavailable{Source: watchSourceEventVisibility, Reason: watchReasonReadFailed,
				Detail: "an event's visibility could not be read; the page stops before it and resumes there"})
			return events, maxFeedPosition(examined, after), true
		}
		examined = fe.Position
		if !visible {
			continue
		}
		ev.Cursor = encodeWatchCursor(repo, fe.Position, priorFP)
		events = append(events, ev)
	}
	next := examined
	if !page.Truncated {
		next = maxFeedPosition(next, page.Horizon)
	}
	return events, maxFeedPosition(next, after), false
}

// maxFeedPosition is the later of a and b.
func maxFeedPosition(a, b audit.FeedPosition) audit.FeedPosition {
	if a.Less(b) {
		return b
	}
	return a
}

// watchEventFor decides one row's visibility and projects it. A not-visible
// row (a missing run or campaign, another account's row, a run the caller
// may not see, an unscoped campaign row) is (false, nil); a visibility READ
// error is returned.
func (c *watchComposer) watchEventFor(fe audit.FeedEntry, campAccts map[uuid.UUID]string) (watchEvent, bool, error) {
	e := fe.Entry
	if e == nil || !watchRowVisible(c.caller, watchEntryAccount(e)) {
		return watchEvent{}, false, nil
	}
	var payload map[string]any
	if len(e.Payload) > 0 {
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			payload = nil
		}
	}
	kind, ok := watchEventKind(e.Category, payload)
	if !ok {
		return watchEvent{}, false, nil
	}
	ev := watchEvent{
		EntryID: e.ID.String(), Sequence: e.Sequence, Kind: kind, Category: e.Category,
		At: e.Timestamp.UTC(), Delivery: watchEventDeliveryAtLeastOnce,
	}
	if e.ActorKind != nil {
		ev.ActorKind = string(*e.ActorKind)
	}
	if e.RunID != nil {
		r, err := c.getRun(*e.RunID)
		if errors.Is(err, run.ErrNotFound) {
			return watchEvent{}, false, nil
		}
		if err != nil {
			return watchEvent{}, false, err
		}
		// The feed scopes a per-run row by runs.repo; the row's own run
		// is re-checked here so a feed that scoped wrongly never leaks
		// another repository's event.
		if r.Repo != c.repo || !c.runRowVisible(r) {
			return watchEvent{}, false, nil
		}
		ev.RunID = e.RunID.String()
		if e.StageID != nil {
			ev.StageID = e.StageID.String()
		}
	} else {
		// A run-less campaign row's REPOSITORY scoping is the feed
		// statement's responsibility alone (its payload campaign_id joined
		// to campaigns.repo, TestRepositoryFeed_FiltersRepoCategoryAccount);
		// only the campaign's account is re-checked here (accountVisible:
		// exact for a watch seat).
		raw, _ := payload["campaign_id"].(string)
		id, err := uuid.Parse(raw)
		if err != nil {
			return watchEvent{}, false, nil
		}
		acct, seen := campAccts[id]
		if !seen {
			acct, err = c.s.cfg.CampaignRepo.GetCampaignAccountID(c.ctx, id)
			if errors.Is(err, campaign.ErrNotFound) {
				return watchEvent{}, false, nil
			}
			if err != nil {
				return watchEvent{}, false, err
			}
			campAccts[id] = acct
		}
		if !c.accountVisible(acct) {
			return watchEvent{}, false, nil
		}
	}
	// On a per-run row, campaign_id is an id the visible run's own payload
	// carries; the campaign itself is not read or visibility-checked.
	if raw, ok := payload["campaign_id"].(string); ok {
		if id, err := uuid.Parse(raw); err == nil {
			ev.CampaignID = id.String()
		}
	}
	ev.Fields = c.watchEventFields(watchEventPayloadAllowList[e.Category], payload)
	return ev, true, nil
}

// watchEntryAccount is the entry's account as the visibility predicate reads
// it ("" for untenanted).
func watchEntryAccount(e *audit.Entry) string {
	if e.AccountID == nil {
		return ""
	}
	return e.AccountID.String()
}

// watchEventFields projects payload through allow, one category's
// allow-list row. A run id that is not visible (or unreadable) is omitted with
// its paired stage id (watchFieldSpec.Run). No production row pairs a stage
// id yet; TestWatchEventFields_DeniedRunOmitsPairedStage drives the pairing
// through a synthetic row so the rule holds before a payload relies on it.
func (c *watchComposer) watchEventFields(allow map[string]watchFieldSpec, payload map[string]any) map[string]any {
	out := map[string]any{}
	denied := map[string]bool{}
	for key, spec := range allow {
		if spec.Class != watchFieldRunID {
			continue
		}
		v, ok := watchProjectValue(spec.Class, payload[key])
		if !ok {
			denied[key] = true
			continue
		}
		s, isString := v.(string)
		if !isString {
			denied[key] = true
			continue
		}
		id, err := uuid.Parse(s)
		if err != nil {
			denied[key] = true
			continue
		}
		r, err := c.getRun(id)
		switch {
		case errors.Is(err, run.ErrNotFound):
			denied[key] = true
		case err != nil:
			c.addUnavailable(watchUnavailable{Source: watchSourceEventRunVisibility, Reason: watchReasonReadFailed,
				Detail: "a run an event names could not be read; that run id and its stage id are omitted"})
			denied[key] = true
		case !c.runRowVisible(r):
			denied[key] = true
		default:
			out[key] = v
		}
	}
	for key, spec := range allow {
		if spec.Class == watchFieldRunID {
			continue
		}
		if spec.Run != "" && denied[spec.Run] {
			continue
		}
		raw, present := payload[key]
		if !present {
			continue
		}
		if v, ok := watchProjectValue(spec.Class, raw); ok {
			out[key] = v
		}
	}
	return out
}

// watchProjectValue validates and projects one value by class; false drops
// it.
func watchProjectValue(class watchFieldClass, raw any) (any, bool) {
	switch class {
	case watchFieldUUID, watchFieldRunID, watchFieldStageID:
		s, ok := raw.(string)
		if !ok {
			return nil, false
		}
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, false
		}
		return id.String(), true
	case watchFieldToken:
		s, ok := raw.(string)
		if !ok || !watchTokenPattern.MatchString(s) {
			return nil, false
		}
		return s, true
	case watchFieldBool:
		b, ok := raw.(bool)
		return b, ok
	case watchFieldNumber:
		n, ok := raw.(float64)
		return n, ok
	case watchFieldTime:
		s, ok := raw.(string)
		if !ok {
			return nil, false
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, false
		}
		return t.UTC().Format(time.RFC3339Nano), true
	case watchFieldSHA:
		s, ok := raw.(string)
		if !ok || !watchSHAPattern.MatchString(s) {
			return nil, false
		}
		return s, true
	case watchFieldText:
		s, ok := raw.(string)
		if !ok || s == "" {
			return nil, false
		}
		return watchEnvelope(s), true
	case watchFieldTextList:
		list, ok := raw.([]any)
		if !ok {
			return nil, false
		}
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, watchEnvelope(s))
			}
		}
		return out, true
	case watchFieldPaths:
		list, ok := raw.([]any)
		if !ok {
			return nil, false
		}
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			p := map[string]any{}
			if v, ok := watchProjectValue(watchFieldText, obj["path"]); ok {
				p["path"] = v
			}
			if v, ok := watchProjectValue(watchFieldToken, obj["operation"]); ok {
				p["operation"] = v
			}
			out = append(out, p)
		}
		return out, true
	}
	return nil, false
}

// watchEventSnapshots builds the snapshots block and the unavailable entries
// it names: one composeWatchStatus (already contained) for the stuck stages,
// pending amendments and host dispatchers, plus the host thresholds. A failed
// composition omits the block and names watch_status_snapshots. For a watch
// seat the composition already withholds host_dispatchers (so runners and
// dispatchers are omitted), and the host thresholds are withheld here.
func (s *Server) watchEventSnapshots(ctx context.Context, sc watchReadScope, now time.Time) (*watchSnapshots, []watchUnavailable) {
	var unavail []watchUnavailable
	status, err := s.composeWatchStatus(ctx, sc)
	if err != nil {
		s.cfg.Logger.Warn("watch events: snapshot composition failed", "repo", sc.repo, "error", err.Error())
		return nil, []watchUnavailable{{Source: watchSourceWatchStatusSnapshots, Reason: watchReasonReadFailed}}
	}
	unavail = append(unavail, status.Unavailable...)
	snap := &watchSnapshots{Delivery: watchSnapshotDelivery, Replayed: false, ObservedAt: now}
	if status.HostDispatchers != nil {
		runners := make([]watchRunnerSnapshot, 0, len(*status.HostDispatchers))
		dispatchers := make([]watchDispatcherSnapshot, 0, len(*status.HostDispatchers))
		for _, d := range *status.HostDispatchers {
			runners = append(runners, watchRunnerSnapshot{Host: d.Host, State: watchRunnerState(d), InFlight: d.InFlight,
				LastHeartbeatAt: d.LastHeartbeatAt, AgeSeconds: d.AgeSeconds, Fresh: d.Fresh})
			dispatchers = append(dispatchers, watchDispatcherSnapshot{Host: d.Host, Health: watchDispatcherHealth(d),
				TickFailureCode: d.TickFailureCode, LastHeartbeatAt: d.LastHeartbeatAt, AgeSeconds: d.AgeSeconds,
				Fresh: d.Fresh, StaleAfterSeconds: d.StaleAfterSeconds})
		}
		snap.Runners, snap.Dispatchers = &runners, &dispatchers
	}
	if status.watchStrandedSection != nil {
		stranded := append([]watchStrandedStage{}, status.StrandedStages...)
		blocked := append([]watchDispatcherBlockedStage{}, status.DispatcherBlocked...)
		snap.StrandedStages, snap.DispatcherBlockedStages = &stranded, &blocked
	}
	if status.PendingAmendments != nil {
		pending := append([]watchPendingAmendmentView{}, *status.PendingAmendments...)
		snap.PendingAmendments = &pending
	}
	if status.CrossCampaignOverlap != nil {
		ov := *status.CrossCampaignOverlap
		snap.CrossCampaignOverlap = &ov
	}
	if sc.seat {
		unavail = append(unavail, watchWithheld(watchSourceHostAdmissionHold, watchWithheldAdmissionHoldDetail),
			watchWithheld(watchSourceThresholdCrossings, watchWithheldCrossingsDetail))
	} else {
		thr, thrUnavail := s.watchHostThresholds(ctx, sc.caller, now)
		snap.HostThresholds = &thr
		unavail = append(unavail, thrUnavail...)
	}
	return snap, unavail
}

// watchRunnerState classifies a heartbeat's runner: unknown when stale, busy
// with work in flight, quiet otherwise.
func watchRunnerState(d watchHostDispatcher) string {
	switch {
	case !d.Fresh:
		return watchRunnerUnknown
	case d.InFlight > 0:
		return watchRunnerBusy
	default:
		return watchRunnerQuiet
	}
}

// watchDispatcherHealth classifies a heartbeat's dispatcher in the
// hostDispatcherRecordVerdict order: stale, paused, tick failing, capped.
func watchDispatcherHealth(d watchHostDispatcher) string {
	switch {
	case !d.Fresh:
		return watchDispatcherStale
	case d.Paused:
		return watchDispatcherPausedState
	case d.TickFailureCode != "":
		return watchDispatcherHealthTickFailing
	case d.DailyCap > 0 && d.SpawnsToday >= d.DailyCap:
		return watchDispatcherCappedState
	default:
		return watchDispatcherHealthy
	}
}

// watchHostThresholds reads the admission hold and the latest crossing.
func (s *Server) watchHostThresholds(ctx context.Context, caller string, now time.Time) (watchHostThresholds, []watchUnavailable) {
	var out watchHostThresholds
	var unavail []watchUnavailable
	if s.cfg.HostAdmissionHold == nil {
		unavail = append(unavail, watchUnavailableFor(watchSourceHostAdmissionHold, errWatchSourceUnconfigured))
	} else {
		held, reason := s.cfg.HostAdmissionHold.Held(now)
		out.AdmissionHold = watchAdmissionHold{Configured: true, Held: held, Host: s.cfg.HostAdmissionHold.Host()}
		if held {
			out.AdmissionHold.Reason = watchEnvelope(reason)
		}
	}
	if s.cfg.AuditRepo == nil {
		return out, append(unavail, watchUnavailableFor(watchSourceThresholdCrossings, errWatchSourceUnconfigured))
	}
	cat := watchCategoryOpsMonitorAlert
	rows, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &cat, AccountID: caller, Limit: watchThresholdCrossingScan})
	if err != nil {
		return out, append(unavail, watchUnavailableFor(watchSourceThresholdCrossings, err))
	}
	for _, e := range rows {
		// ListAll with an empty account is no constraint, so the
		// ownership predicate is re-applied to every row (E2).
		if e == nil || !watchRowVisible(caller, watchEntryAccount(e)) {
			continue
		}
		if now.Sub(e.Timestamp) > watchThresholdCrossingWindow {
			break // newest first: every later row is older still
		}
		out.LatestCrossing = watchCrossingFrom(e, now)
		break
	}
	return out, unavail
}

// watchCrossingFrom projects one ops_monitor_alert row.
func watchCrossingFrom(e *audit.Entry, now time.Time) *watchThresholdCrossing {
	cr := &watchThresholdCrossing{Sequence: e.Sequence, At: e.Timestamp.UTC(),
		AgeSeconds: max(0, int64(now.Sub(e.Timestamp)/time.Second)), Conditions: []string{}}
	var p struct {
		Critical  bool `json:"critical"`
		Crossings []struct {
			Condition string `json:"condition"`
		} `json:"crossings"`
	}
	if json.Unmarshal(e.Payload, &p) == nil {
		cr.Critical = p.Critical
		for _, x := range p.Crossings {
			// A condition is a closed opsmonitor vocabulary word; any
			// other value is dropped, never echoed.
			if watchTokenPattern.MatchString(x.Condition) {
				cr.Conditions = append(cr.Conditions, x.Condition)
			}
		}
	}
	return cr
}

// watchSnapshotFingerprint is the first 16 hex of the sha256 of canonical
// JSON over the snapshot's coarse classes only, never ages: runner states,
// dispatcher health, admission held, the latest crossing's sequence, the
// stranded and dispatcher-blocked stage ids, the pending amendment ids, the
// cross_campaign_overlap classes (pairs, non-plan_absent unknown entries,
// scan_truncated and pairs_truncated; transient unknown evidence such as scope_read_failed after
// a read error can flip snapshot_changed) and the snapshot-side unavailable
// source names.
func watchSnapshotFingerprint(snap *watchSnapshots, unavail []watchUnavailable) string {
	type classes struct {
		Runners     []string `json:"runners"`
		Dispatchers []string `json:"dispatchers"`
		Held        bool     `json:"held"`
		Crossing    int64    `json:"crossing"`
		Stranded    []string `json:"stranded"`
		Blocked     []string `json:"blocked"`
		Amendments  []string `json:"amendments"`
		Unavailable []string `json:"unavailable"`
		// Overlaps is the cross_campaign_overlap classes: pair:<a>|<b>|<class>,
		// unknown:<id>|<evidence> for every evidence except plan_absent,
		// scan_truncated and pairs_truncated. omitempty keeps an empty fingerprint byte-identical.
		Overlaps []string `json:"overlaps,omitempty"`
	}
	k := classes{Runners: []string{}, Dispatchers: []string{}, Stranded: []string{}, Blocked: []string{},
		Amendments: []string{}, Unavailable: []string{}}
	if snap != nil {
		if snap.Runners != nil {
			for _, r := range *snap.Runners {
				k.Runners = append(k.Runners, r.Host+"="+r.State)
			}
		}
		if snap.Dispatchers != nil {
			for _, d := range *snap.Dispatchers {
				k.Dispatchers = append(k.Dispatchers, d.Host+"="+d.Health)
			}
		}
		if snap.HostThresholds != nil {
			k.Held = snap.HostThresholds.AdmissionHold.Held
			if snap.HostThresholds.LatestCrossing != nil {
				k.Crossing = snap.HostThresholds.LatestCrossing.Sequence
			}
		}
		if snap.StrandedStages != nil {
			for _, st := range *snap.StrandedStages {
				k.Stranded = append(k.Stranded, st.StageID)
			}
		}
		if snap.DispatcherBlockedStages != nil {
			for _, st := range *snap.DispatcherBlockedStages {
				k.Blocked = append(k.Blocked, st.StageID)
			}
		}
		if snap.PendingAmendments != nil {
			for _, a := range *snap.PendingAmendments {
				k.Amendments = append(k.Amendments, a.ID.String())
			}
		}
		if ov := snap.CrossCampaignOverlap; ov != nil {
			for _, p := range ov.Pairs {
				k.Overlaps = append(k.Overlaps, "pair:"+p.RunA.String()+"|"+p.RunB.String()+"|"+p.Class)
			}
			for _, u := range ov.Unknown {
				if u.Evidence != watchClearanceEvidencePlanAbsent {
					k.Overlaps = append(k.Overlaps, "unknown:"+u.RunID.String()+"|"+u.Evidence)
				}
			}
			if ov.ScanTruncated {
				k.Overlaps = append(k.Overlaps, watchClearanceEvidenceScanTruncated)
			}
			if ov.PairsTruncated {
				k.Overlaps = append(k.Overlaps, "pairs_truncated")
			}
		}
	}
	seen := map[string]bool{}
	for _, u := range unavail {
		name := u.Source + ":" + u.Reason
		if !seen[name] {
			seen[name] = true
			k.Unavailable = append(k.Unavailable, name)
		}
	}
	for _, list := range [][]string{k.Runners, k.Dispatchers, k.Stranded, k.Blocked, k.Amendments, k.Unavailable, k.Overlaps} {
		sort.Strings(list)
	}
	body, _ := json.Marshal(k)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])[:16]
}
