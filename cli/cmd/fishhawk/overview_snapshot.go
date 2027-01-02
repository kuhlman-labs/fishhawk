package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/cli/internal/httpclient"
)

type overviewObject map[string]json.RawMessage

// Decode selected fields only. Unmarshaling null into a Go scalar would
// otherwise silently accept a missing count or flag as zero.
func field[T any](obj overviewObject, key string) (T, bool) {
	var value *T
	if json.Unmarshal(obj[key], &value) != nil || value == nil {
		var zero T
		return zero, false
	}
	return *value, true
}

func (obj overviewObject) text(key string) string {
	value, _ := field[string](obj, key)
	return value
}

func (obj overviewObject) timestamp(key string) *time.Time {
	v, err := time.Parse(time.RFC3339, obj.text(key))
	if _, offset := v.Zone(); err != nil || v.IsZero() || offset <= -86400 || offset >= 86400 {
		return nil
	}
	return &v
}

func (obj overviewObject) count(key string) bool {
	n, ok := field[int](obj, key)
	return ok && n >= 0
}

type overviewGap struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
	Remedy string `json:"remedy"`
}

// Only display data survives projection. In particular no context, raw
// response or error body can reach any output format.
type overviewRow struct {
	Kind     string     `json:"kind,omitempty"`
	Label    string     `json:"label"`
	Repo     string     `json:"repo,omitempty"`
	ID       string     `json:"id,omitempty"`
	Run      string     `json:"run_id,omitempty"`
	Campaign string     `json:"campaign_id,omitempty"`
	Issue    string     `json:"issue_ref,omitempty"`
	Title    *string    `json:"title,omitempty"`
	Since    *time.Time `json:"since,omitempty"`
	Age      *int64     `json:"age_seconds,omitempty"`
	Blocks   int        `json:"open_blocks,omitempty"`
	Pointer  string     `json:"pointer,omitempty"`
}

type overviewMoving struct {
	Total    int            `json:"total"`
	Starting int            `json:"starting"`
	Steps    map[string]int `json:"steps"`
}

type overviewWaiting struct {
	Waiting    int `json:"waiting"`
	NotStarted int `json:"not_started"`
}

type overviewSnapshot struct {
	Complete       bool             `json:"complete"`
	CheckedAt      time.Time        `json:"checked_at"`
	LastCompleteAt *time.Time       `json:"last_complete_at"`
	Repo           *string          `json:"repo"`
	Summary        string           `json:"summary"`
	Gaps           []overviewGap    `json:"gaps"`
	Needs          []overviewRow    `json:"needs_you"`
	Check          []overviewRow    `json:"to_check"`
	Stalled        []overviewRow    `json:"not_moving"`
	Moving         *overviewMoving  `json:"moving"`
	Waiting        *overviewWaiting `json:"waiting"`
	Shipped        *int             `json:"shipped_24h"`
	Next           *string          `json:"next"`
}

func (s overviewSnapshot) status() int {
	if s.Complete {
		return exitOK
	}
	return exitOverviewIncomplete
}

func (s *overviewSnapshot) gap(source, reason string) {
	g := overviewGap{source, reason, overviewRemedy(source, reason)}
	if !slices.Contains(s.Gaps, g) {
		s.Gaps = append(s.Gaps, g)
	}
}

func (s *overviewSnapshot) require(ok bool, source, key string) {
	if !ok {
		s.gap(source, "invalid_"+key)
	}
}

func (s *overviewSnapshot) cut(cut bool, source, key string) {
	if cut {
		s.gap(source, key)
	}
}

func readFailure(err error) string {
	var api *httpclient.APIError
	var transport *url.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &api):
		switch api.StatusCode {
		case 401:
			return "sign_in"
		case 403:
			return "insufficient_scope"
		}
	case errors.As(err, &transport):
		return "unreachable"
	}
	return "read_failed"
}

const escalationNotice = "Escalations with decision_record_id, issue_ref outside owner/name#<n>, or run_id without a resolvable repository are omitted."

func (s *overviewSnapshot) inbox(page overviewObject) {
	const source = "captain_inbox"
	if page[source] == nil {
		s.gap(source, "not_reported")
		return
	}
	inbox, ok := field[overviewObject](page, source)
	s.require(ok, source, "metadata")
	if !ok {
		return
	}
	for _, key := range []string{"page_cut", "escalations_truncated"} {
		cut, valid := field[bool](inbox, key)
		s.require(valid, source, key)
		s.cut(cut, source, key)
	}
	unavailable, valid := field[bool](inbox, "unavailable")
	s.require(valid, source, "unavailable")
	if unavailable {
		s.gap(source, "unavailable")
	} else if valid {
		s.require(inbox.count("closed_escalation_count"), source, "closed_escalation_count")
		s.require(inbox.text("escalation_completeness_notice") == escalationNotice, source, "escalation_completeness_notice")
	}
}

func (s *overviewSnapshot) page(source string, p overviewPage) []json.RawMessage {
	if p.err != nil || p.data == nil {
		s.gap(source, readFailure(p.err))
		return nil
	}
	page := p.data
	rows, ok := field[[]json.RawMessage](page, "items")
	s.require(ok, source, "items")
	cut, ok := field[bool](page, "truncated")
	s.require(ok, source, "truncated")
	s.cut(cut, source, "truncated")
	degraded, ok := field[[]json.RawMessage](page, "degraded")
	s.require(ok, source, "degraded")
	if source == "attention" {
		s.require(page.count("scanned_runs"), source, "scanned_runs")
		s.inbox(page)
	} else {
		s.require(page.timestamp("checked_at") != nil, source, "checked_at")
		s.shipped(page)
	}
	for _, raw := range degraded {
		var d overviewObject
		if json.Unmarshal(raw, &d) == nil && source == "work" && d.text("reason") == "shipped_read_failed" {
			s.Shipped = nil
			s.gap("shipped", "shipped_read_failed")
		} else {
			s.gap(source, "degraded")
		}
	}
	return rows
}

func (s overviewSnapshot) includes(repo string) bool {
	return s.Repo == nil || *s.Repo == repo
}

func overviewUUID(id string) bool {
	return len(id) == 36 && uuid.Validate(id) == nil
}

func (s *overviewSnapshot) shipped(page overviewObject) {
	rows, ok := field[[]json.RawMessage](page, "shipped")
	s.require(ok, "work", "shipped")
	if !ok {
		return
	}
	s.Shipped = new(int)
	for _, raw := range rows {
		var item overviewObject
		err := json.Unmarshal(raw, &item)
		repo := item.text("repo")
		if err != nil || !validInboxRepo(repo) || !overviewUUID(item.text("run_id")) || item.text("title") == "" || item.timestamp("merged_at") == nil {
			s.gap("shipped", "invalid_row")
			continue
		}
		if s.includes(repo) {
			*s.Shipped++
		}
	}
}

func cleanOverviewTitle(title string) string {
	return strings.Map(func(r rune) rune {
		if displayControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, title)
}

func overviewWork(raw json.RawMessage) (overviewRow, string, bool) {
	var item overviewObject
	if json.Unmarshal(raw, &item) != nil {
		return overviewRow{}, "", false
	}
	row := overviewRow{
		Kind: item.text("state"), Repo: item.text("repo"), Run: item.text("run_id"),
		Campaign: item.text("campaign_id"), Issue: item.text("issue_ref"), Since: item.timestamp("state_since"),
	}
	step := item.text("step")
	report := item.timestamp("last_report_at")
	title := item.text("title")
	if !validInboxRepo(row.Repo) || !overviewUUID(row.Run) || title == "" || row.Kind == "" || step == "" ||
		!item.count("steps_done") || !item.count("steps_total") || item.timestamp("started_at") == nil ||
		(item["campaign_id"] != nil && !overviewUUID(row.Campaign)) || (item["state_since"] != nil && row.Since == nil) || (item["last_report_at"] != nil && report == nil) {
		return overviewRow{}, "", false
	}
	if item["issue_ref"] != nil {
		digits, ok := strings.CutPrefix(row.Issue, "issue:")
		n, err := strconv.ParseUint(digits, 10, 64)
		if !ok || err != nil || n == 0 || digits != strconv.FormatUint(n, 10) {
			return overviewRow{}, "", false
		}
	}
	if row.Kind == "quiet" && report != nil {
		row.Since = report
	}
	row.Title = new(cleanOverviewTitle(title))
	return row, step, true
}

var overviewSteps = []string{"plan", "build", "check", "merge", "deploy", "unknown"}

func (s *overviewSnapshot) addWork(row overviewRow, step string, matched bool) {
	switch row.Kind {
	case "needs_person":
		if matched {
			return
		}
		row.Label = "to check"
		s.Check = append(s.Check, row)
	case "starting":
		s.Moving.Total++
		s.Moving.Starting++
	case "moving":
		if !slices.Contains(overviewSteps, step) {
			step = "unknown"
		}
		s.Moving.Total++
		s.Moving.Steps[step]++
	case "waiting":
		s.Waiting.Waiting++
	case "not_started":
		s.Waiting.NotStarted++
	default:
		if row.Kind != "failed" && row.Kind != "quiet" {
			row.Kind = "unknown"
		}
		row.Label = row.Kind
		s.Stalled = append(s.Stalled, row)
	}
}

var attentionLabels = map[string]string{
	"plan_gate":                 "the plan needs approval",
	"clarification":             "the planner has questions",
	"scope_amendment":           "the scope change needs approval",
	"scope_completeness":        "the scope needs review",
	"deploy_approval":           "deployment needs approval",
	"acceptance_disposition":    "acceptance needs a decision",
	"split_verdict":             "reviewers disagree",
	"paged_concern":             "a concern needs review",
	"review_gate":               "the review needs a decision",
	"attend_human_led_campaign": "the campaign needs a human lead",
}

func requestRow(item, entry overviewObject) (overviewRow, bool) {
	plain := entry
	if entry["request"] != nil {
		for _, key := range []string{"kind", "id", "repository", "reference", "state", "raised_at"} {
			if entry[key] != nil {
				return overviewRow{}, false
			}
		}
		plain, _ = field[overviewObject](entry, "request")
	}
	v := httpclient.CaptainRequestView{
		Kind: plain.text("kind"), ID: plain.text("id"),
		Repository: plain.text("repository"), Reference: plain.text("reference"),
	}
	raised := plain.timestamp("raised_at")
	blocks, ok := field[int](entry, "open_blocks")
	if !validInboxRepo(v.Repository) || item.text("repo") != v.Repository {
		return overviewRow{}, false
	}
	if !ok || blocks < 0 || raised == nil || plain.text("state") != "open" || !validInboxIdentity(v) ||
		item.text("id") != "captain_request:"+v.ID {
		// The repository alone is known. Keep it only until filtering.
		return overviewRow{Repo: v.Repository}, false
	}
	return overviewRow{Label: strings.ToUpper(v.Kind), ID: v.ID, Repo: v.Repository, Since: raised, Blocks: blocks, Pointer: "fishhawk inbox"}, true
}

func escalationRow(item, ctx overviewObject) (overviewRow, bool) {
	raw := ctx["crew_escalation"]
	var ref httpclient.EscalationReference
	var fields overviewObject
	id := item.text("id")
	repo, ok := field[string](item, "repo")
	if !ok || repo != "" || json.Unmarshal(raw, &ref) != nil || json.Unmarshal(raw, &fields) != nil || id != fmt.Sprintf("crew_escalation:%d", ref.SentSequence) {
		return overviewRow{}, false
	}
	anchor, valid := inboxAnchor(ref, fields["anchor"])
	if !valid {
		return overviewRow{}, false
	}
	a := ref.Anchor
	repo = a.Repository
	if a.IssueRef != "" {
		repo, _, _ = strings.Cut(anchor, "#")
	}
	return overviewRow{
		Kind: "crew_escalation", Label: "crew escalation from " + ref.SenderRole, Repo: repo,
		ID: id, Run: a.RunID, Issue: a.IssueRef, Age: ref.AgeSeconds, Pointer: "fishhawk inbox",
	}, true
}

func (s *overviewSnapshot) attentionRow(raw json.RawMessage) (overviewRow, bool) {
	var item overviewObject
	if json.Unmarshal(raw, &item) != nil {
		s.gap("attention", "invalid_row")
		return overviewRow{}, false
	}
	kind := item.text("kind")
	ctx, ok := field[overviewObject](item, "context")
	priority, _ := field[int](item, "priority")
	var row overviewRow
	switch kind {
	case "captain_request":
		entry, _ := field[overviewObject](ctx, kind)
		row, ok = requestRow(item, entry)
		if !ok || priority != 11 || ctx["crew_escalation"] != nil {
			s.gap("captain_inbox", "invalid_request")
			visible := s.Repo == nil || (ctx["crew_escalation"] == nil && s.includes(row.Repo))
			return overviewRow{Label: "Request details unavailable", Pointer: "fishhawk inbox"}, visible
		}
	case "crew_escalation":
		row, ok = escalationRow(item, ctx)
		if !ok || priority != 11 || ctx["captain_request"] != nil {
			s.gap("captain_inbox", "invalid_escalation")
			return overviewRow{}, false
		}
	default:
		row = overviewRow{
			Kind: kind, Label: attentionLabels[kind], ID: item.text("id"), Repo: item.text("repo"),
			Run: item.text("run_id"), Campaign: item.text("campaign_id"), Since: item.timestamp("since"),
		}
		title := item.text("title")
		campaign := kind == "attend_human_led_campaign"
		if !ok || row.Label == "" || !validInboxRepo(row.Repo) || !overviewUUID(row.ID) || priority < 1 || priority > 10 ||
			title == "" || item.text("detail_path") == "" || (item["since"] != nil && row.Since == nil) ||
			(!campaign && !overviewUUID(row.Run)) || (campaign && (row.Run != "" || !overviewUUID(row.Campaign))) ||
			(item["campaign_id"] != nil && !overviewUUID(row.Campaign)) || ctx["captain_request"] != nil || ctx["crew_escalation"] != nil {
			s.gap("attention", "invalid_row")
			return overviewRow{}, false
		}
		row.Title = new(cleanOverviewTitle(title))
	}
	// Context prose belongs to the server renderer. Only the fixed label
	// selected above crosses into the overview.
	return row, true
}

type overviewKey struct{ repo, run string }

func projectOverview(p overviewPages, repo string, now time.Time, last *time.Time) overviewSnapshot {
	s := overviewSnapshot{
		CheckedAt: now, LastCompleteAt: last, Gaps: []overviewGap{},
		Needs: []overviewRow{}, Check: []overviewRow{}, Stalled: []overviewRow{},
	}
	if repo != "" {
		s.Repo = &repo
	}
	if p.refused {
		s.gap("credentials", "sign_in")
	} else {
		attention := s.page("attention", p.attention)
		work := s.page("work", p.work)
		s.join(attention, work)
	}
	s.Complete = len(s.Gaps) == 0
	if s.Complete {
		s.LastCompleteAt = &now
	}
	s.Next = s.nextCommand()
	s.Summary = s.headline()
	return s
}

func (s *overviewSnapshot) join(attention, work []json.RawMessage) {
	// Resolve run anchors before narrowing. A conflicting mapping must
	// stay ambiguous even when only one repository would survive the filter.
	repos := map[string]string{}
	index := func(row overviewRow) {
		if row.Run == "" || row.Repo == "" {
			return
		}
		if prev, seen := repos[row.Run]; seen && prev != row.Repo {
			repos[row.Run] = ""
		} else {
			repos[row.Run] = row.Repo
		}
	}
	var decisions []overviewRow
	for _, raw := range attention {
		if row, ok := s.attentionRow(raw); ok {
			index(row)
			decisions = append(decisions, row)
		}
	}
	type progress struct {
		row  overviewRow
		step string
	}
	var visible []progress
	issues := map[overviewKey]string{}
	if work != nil {
		s.Moving = &overviewMoving{Steps: map[string]int{}}
		for _, step := range overviewSteps {
			s.Moving.Steps[step] = 0
		}
		s.Waiting = &overviewWaiting{}
	}
	for _, raw := range work {
		row, step, ok := overviewWork(raw)
		if !ok {
			s.gap("work", "invalid_row")
			continue
		}
		index(row)
		if s.includes(row.Repo) {
			issues[overviewKey{row.Repo, row.Run}] = row.Issue
			visible = append(visible, progress{row, step})
		}
	}
	matched := map[overviewKey]bool{}
	for _, row := range decisions {
		if row.Kind == "crew_escalation" && row.Run != "" {
			row.Repo = repos[row.Run]
			if row.Repo == "" && s.Repo != nil {
				s.gap("attention", "unattributed")
			}
		}
		if row.ID != "" && !s.includes(row.Repo) {
			continue
		}
		if row.Run != "" {
			key := overviewKey{row.Repo, row.Run}
			matched[key] = true
			row.Issue = issues[key]
		}
		s.Needs = append(s.Needs, row)
	}
	for _, w := range visible {
		s.addWork(w.row, w.step, matched[overviewKey{w.row.Repo, w.row.Run}])
	}
}
