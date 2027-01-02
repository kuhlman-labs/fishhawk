package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

func overviewRemedy(source, reason string) string {
	switch reason {
	case "not_reported":
		return "Use a captain sign-in with read:audit or ask your administrator to enable the captain inbox."
	case "sign_in":
		return "Run fishhawk token login."
	case "insufficient_scope":
		return "Use a credential with read:audit."
	case "unreachable":
		return "Check FISHHAWK_BACKEND_URL or start fishhawkd."
	case "timeout":
		return "Retry or increase --timeout."
	case "unattributed":
		return "Run fishhawk without --repo."
	}
	switch source {
	case "captain_inbox":
		return "Use fishhawk inbox to check the paged list."
	case "attention":
		return "Retry fishhawk to check decisions."
	case "shipped":
		return "Retry fishhawk to check recent merges."
	default:
		return "Retry fishhawk to check work."
	}
}

func (g overviewGap) message() string {
	source := map[string]string{"attention": "Decisions", "work": "Work", "shipped": "Recent merges", "captain_inbox": "Captain requests"}[g.Source]
	switch g.Reason {
	case "not_reported":
		return "This sign-in or this server does not show the captain's inbox."
	case "sign_in":
		return "Fishhawk rejected the sign-in for " + strings.ToLower(source) + "."
	case "insufficient_scope":
		return "The sign-in lacks permission to read " + strings.ToLower(source) + "."
	case "timeout":
		return source + " timed out."
	case "unreachable":
		return "Fishhawk is unreachable for " + strings.ToLower(source) + "."
	case "unattributed":
		return "An escalation could not be assigned to a repository."
	case "read_failed", "unavailable", "shipped_read_failed":
		return source + " couldn't be read."
	case "truncated", "page_cut", "escalations_truncated":
		return "The server cut the " + strings.ToLower(source) + " list short."
	default:
		if g.Reason == "invalid_shipped" {
			return "Recent merges couldn't be read."
		}
		return "Incomplete " + strings.ToLower(source) + " data."
	}
}

func countOverview(n int, one, many string) string {
	words := []string{"Zero", "One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight", "Nine", "Ten", "Eleven", "Twelve"}
	if n == 1 {
		return "One " + one
	}
	if n < len(words) {
		return words[n] + " " + many
	}
	return strconv.Itoa(n) + " " + many
}

func localOverviewTime(t, now time.Time) string {
	t = t.Local()
	if t.Format(time.DateOnly) == now.Local().Format(time.DateOnly) {
		return t.Format("15:04")
	}
	return t.Format("2006-01-02 15:04")
}

func (s overviewSnapshot) headline() string {
	n := 0
	for _, r := range s.Needs {
		if r.ID != "" {
			n++
		}
	}
	var parts []string
	if n > 0 {
		parts = append(parts, countOverview(n, "thing needs you.", "things need you."))
	}
	if m := len(s.Check); m > 0 {
		if n > 0 {
			parts = append(parts, countOverview(m, "more piece of work to check.", "more pieces of work to check."))
		} else {
			parts = append(parts, countOverview(m, "piece of work may need you.", "pieces of work may need you."))
		}
	}
	if len(parts) == 0 {
		if s.Complete {
			parts = append(parts, "Nothing needs you.")
		} else {
			parts = append(parts, "Can't tell whether anything needs you.")
		}
	}
	if !s.Complete {
		parts = s.describeGaps(parts)
		if n > 0 || len(s.Check) > 0 || s.Moving != nil || s.Shipped != nil {
			parts = append(parts, "Counts show what is known so far.")
		}
	}
	counts := map[string]int{}
	for _, row := range s.Stalled {
		counts[row.Kind]++
	}
	for _, state := range []struct{ kind, one, many string }{
		{"failed", "has failed.", "have failed."}, {"quiet", "is quiet.", "are quiet."}, {"unknown", "is in an unknown state.", "are in an unknown state."},
	} {
		if total := counts[state.kind]; total > 0 {
			parts = append(parts, countOverview(total, "piece of work "+state.one, "pieces of work "+state.many))
		}
	}
	if s.Moving != nil {
		if s.Moving.Total > 0 {
			parts = append(parts, countOverview(s.Moving.Total, "piece of work is moving.", "pieces of work are moving."))
		} else {
			parts = append(parts, "0 moving.")
		}
	}
	parts = append(parts, "Checked "+localOverviewTime(s.CheckedAt, s.CheckedAt)+".")
	if !s.Complete && s.LastCompleteAt != nil {
		parts = append(parts, "Last complete "+localOverviewTime(*s.LastCompleteAt, s.CheckedAt)+".")
	}
	return strings.Join(parts, " ")
}

func (s overviewSnapshot) describeGaps(parts []string) []string {
	// Combine identical failures of both reads into one actionable sentence.
	if s.Gaps[0].Source == "credentials" || (len(s.Gaps) == 2 && s.Gaps[0].Source == "attention" && s.Gaps[1].Source == "work" && s.Gaps[0].Reason == s.Gaps[1].Reason) {
		var why string
		switch s.Gaps[0].Reason {
		case "unreachable":
			why = "Fishhawk is unreachable for decisions and work, so check FISHHAWK_BACKEND_URL or start fishhawkd."
		case "sign_in":
			why = "Fishhawk rejected the sign-in for decisions and work, so run fishhawk token login."
		case "insufficient_scope":
			why = "the sign-in lacks permission for decisions and work, so use a credential with read:audit."
		}
		if why != "" {
			return []string{"Can't tell whether anything needs you — " + why}
		}
	}
	for _, g := range s.Gaps {
		if msg := g.message(); !slices.Contains(parts, msg) {
			parts = append(parts, msg)
		}
		if !slices.Contains(parts, g.Remedy) {
			parts = append(parts, g.Remedy)
		}
	}
	return parts
}

func (s overviewSnapshot) nextCommand() *string {
	var cmd string
	switch {
	case len(s.Needs) > 0:
		r := s.Needs[0]
		switch {
		case r.Pointer != "":
			cmd = r.Pointer
		case r.Run != "":
			cmd = "fishhawk run status " + r.Run
		case r.Campaign != "":
			cmd = "fishhawk campaign status " + r.Campaign
		}
	case len(s.Check) > 0:
		cmd = "fishhawk run status " + s.Check[0].Run
	case len(s.Stalled) > 0:
		cmd = "fishhawk run status " + s.Stalled[0].Run
	case s.Moving != nil:
		cmd = "fishhawk run list"
	default:
		return nil
	}
	return &cmd
}

func (r overviewRow) age(now time.Time) string {
	var seconds int64
	switch {
	case r.Age != nil:
		seconds = *r.Age
	case r.Since != nil:
		seconds = max(0, int64(now.Sub(*r.Since).Seconds()))
	default:
		return "unknown"
	}
	switch {
	case seconds < 60:
		return fmt.Sprintf("%d sec", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%d min", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%d hr", seconds/3600)
	default:
		return fmt.Sprintf("%d d", seconds/86400)
	}
}

func (r overviewRow) line(now time.Time) string {
	if r.ID == "" && r.Pointer != "" {
		return r.Label + " — " + r.Pointer
	}
	if r.Pointer != "" && r.Kind == "" {
		line := fmt.Sprintf("%s %s %s, waiting %s", r.Label, r.Repo, r.ID, r.age(now))
		if r.Blocks == 1 {
			line += ", blocks 1 open item"
		} else if r.Blocks > 1 {
			line += fmt.Sprintf(", blocks %d open items", r.Blocks)
		}
		return line + " — " + r.Pointer
	}
	identity := r.Repo
	if n, ok := strings.CutPrefix(r.Issue, "issue:"); ok {
		identity += "#" + n
	} else if r.Issue != "" {
		identity = r.Issue
	}
	if r.Run != "" {
		identity += " run " + r.Run[:8] + "…" + r.Run[32:]
	} else if r.Campaign != "" {
		identity += " campaign " + r.Campaign[:8] + "…" + r.Campaign[32:]
	}
	if r.Kind == "crew_escalation" {
		return fmt.Sprintf("%s %s · %s, waiting %s — %s", r.ID, strings.TrimSpace(identity), r.Label, r.age(now), r.Pointer)
	}
	line := fmt.Sprintf("%s %q · %s", identity, *r.Title, r.Label)
	switch r.Kind {
	case "quiet":
		return line + " for " + r.age(now)
	case "failed", "unknown", "needs_person":
		if r.Since != nil {
			return line + " since " + localOverviewTime(*r.Since, now)
		}
		return line
	default:
		return line + ", waiting " + r.age(now)
	}
}

func (s overviewSnapshot) render(o *overviewOptions) string {
	if o.short {
		return s.Summary + "\n"
	}
	if o.json {
		b, _ := json.Marshal(s)
		return string(b) + "\n"
	}
	var b strings.Builder
	fmt.Fprintln(&b, s.Summary)
	if len(s.Needs) > 0 || len(s.Check) > 0 {
		fmt.Fprintln(&b, "\nNEEDS YOU")
		for _, row := range s.Needs {
			fmt.Fprintln(&b, " ", row.line(s.CheckedAt))
		}
		if len(s.Check) > 0 {
			fmt.Fprintf(&b, "  %d to check\n", len(s.Check))
			for _, row := range s.Check {
				fmt.Fprintln(&b, "   ", row.line(s.CheckedAt))
			}
		}
	}
	if len(s.Stalled) > 0 {
		fmt.Fprintln(&b, "\nNOT MOVING")
		for _, row := range s.Stalled {
			fmt.Fprintln(&b, " !", row.line(s.CheckedAt))
		}
	}
	if m := s.Moving; m != nil {
		fmt.Fprintf(&b, "\nMOVING  %d total · %d starting", m.Total, m.Starting)
		for _, step := range overviewSteps {
			if n := m.Steps[step]; n > 0 {
				fmt.Fprintf(&b, " · %d %s", n, step)
			}
		}
		fmt.Fprintf(&b, "\nWAITING  %d waiting · %d not started\n", s.Waiting.Waiting, s.Waiting.NotStarted)
	}
	shipped := "unknown"
	if s.Shipped != nil {
		shipped = strconv.Itoa(*s.Shipped)
	}
	fmt.Fprintf(&b, "\nSHIPPED  %s in the past 24 hours\n", shipped)
	if s.Next != nil {
		fmt.Fprintln(&b, "\nNext:", *s.Next)
	}
	return b.String()
}
