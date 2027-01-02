package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func snapshot(t *testing.T, a, w sample, repo string) overviewSnapshot {
	t.Helper()
	var pages overviewPages
	for dst, src := range map[*overviewPage]sample{&pages.attention: a, &pages.work: w} {
		if err := json.Unmarshal([]byte(encoded(src)), &dst.data); err != nil {
			t.Fatal(err)
		}
	}
	return projectOverview(pages, repo, checked, nil)
}

func assertGap(t *testing.T, s overviewSnapshot, source, reason string) {
	t.Helper()
	if s.status() != 3 || len(s.Gaps) != 1 || s.Gaps[0].Source != source || s.Gaps[0].Reason != reason {
		t.Fatalf("want 3 and %s/%s, got %d %+v: %s", source, reason, s.status(), s.Gaps, s.Summary)
	}
	g := s.Gaps[0]
	long := s.render(&overviewOptions{})
	short := s.render(&overviewOptions{short: true})
	obj := decoded(t, s.render(&overviewOptions{json: true}))
	if obj["complete"] != false || obj["last_complete_at"] != nil || !strings.HasPrefix(long, short) || obj["summary"] != s.Summary || g.Remedy == "" {
		t.Fatalf("inconsistent gap: %+v", s)
	}
	requireText(t, short, g.Remedy, "known so far")
	excludeText(t, long, "Nothing needs you.", "Last complete")
}

func TestOverviewSnapshot(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		a, w := emptyOverview(t)
		a["extra"] = true
		w["extra"] = true
		s := snapshot(t, a, w, "")
		if !s.Complete || s.status() != 0 || *s.Shipped != 0 || s.Moving.Total != 0 || !s.LastCompleteAt.Equal(checked) {
			t.Fatal(s)
		}
		requireText(t, s.Summary, "Nothing needs you.")
	})
	for _, tc := range []struct{ group, source, key string }{
		{"cut", "attention", "truncated"}, {"cut", "work", "truncated"}, {"cut", "captain_inbox", "page_cut"}, {"cut", "captain_inbox", "escalations_truncated"},
		{"degraded", "attention", "degraded"}, {"degraded", "work", "degraded"}, {"degraded", "shipped", "shipped_read_failed"},
		{"unavailable", "captain_inbox", "unavailable"},
	} {
		t.Run(tc.group+"/"+tc.source+"/"+tc.key, func(t *testing.T) {
			a, w := emptyOverview(t)
			inbox := a["captain_inbox"].(sample)
			switch tc.group {
			case "cut":
				map[string]sample{"attention": a, "work": w, "captain_inbox": inbox}[tc.source][tc.key] = true
			case "unavailable":
				a["captain_inbox"] = sample{"unavailable": true, "page_cut": false, "escalations_truncated": false}
			case "degraded":
				target := w
				reason := "child_read_failed"
				if tc.source == "attention" {
					target = a
					reason = "stage_read_failed"
				}
				if tc.source == "shipped" {
					reason = tc.key
				}
				target["degraded"] = []any{sample{"reason": reason, "detail": "PRIVATE"}}
			}
			for _, mode := range []string{"empty", "known", "filtered"} {
				t.Run(mode, func(t *testing.T) {
					repo := ""
					if mode != "empty" {
						a["items"] = []any{decision(childRun)}
						w["items"] = []any{progressItem(parentRun, "needs_person")}
					}
					if mode == "filtered" {
						repo = "other/repo"
					}
					s := snapshot(t, a, w, repo)
					assertGap(t, s, tc.source, tc.key)
					if tc.source == "captain_inbox" {
						requireText(t, s.Summary, "fishhawk inbox")
					}
					if tc.source == "shipped" && s.Shipped != nil {
						t.Fatal("invented shipped count")
					}
					if mode == "known" {
						requireText(t, s.Summary, "One thing needs you. One more piece of work to check.")
					} else {
						requireText(t, s.Summary, "Can't tell whether anything needs you.")
					}
					excludeText(t, s.render(&overviewOptions{json: true}), "PRIVATE")
				})
			}
		})
	}
	t.Run("combined", func(t *testing.T) {
		a, w := emptyOverview(t)
		a["truncated"] = true
		a["degraded"] = []any{sample{"reason": "stage_read_failed", "detail": "SECRET"}}
		a["captain_inbox"].(sample)["page_cut"] = true
		a["captain_inbox"].(sample)["escalations_truncated"] = true
		w["truncated"] = true
		w["degraded"] = []any{sample{"reason": "child_read_failed"}, sample{"reason": "shipped_read_failed"}}
		s := snapshot(t, a, w, app)
		obj := decoded(t, s.render(&overviewOptions{json: true}))
		if s.Complete || s.status() != 3 || len(s.Gaps) != 7 || obj["shipped_24h"] != nil {
			t.Fatalf("lost an independent gap: %+v", s)
		}
		excludeText(t, encoded(obj), "SECRET", "Nothing needs you.")
		requireText(t, s.Summary, "captain requests", "decisions", "work", "Recent merges", "fishhawk inbox")
	})
	t.Run("fields", testOverviewFields)
	t.Run("rows", testOverviewRows)
	t.Run("omitted", func(t *testing.T) {
		a, w := emptyOverview(t)
		delete(a, "captain_inbox")
		a["items"] = []any{decision(childRun)}
		w["items"] = []any{progressItem(parentRun, "failed")}
		for range 2 {
			s := snapshot(t, a, w, "")
			assertGap(t, s, "captain_inbox", "not_reported")
			requireText(t, s.Summary, "One thing needs you.", "This sign-in or this server does not show the captain's inbox.", "Use a captain sign-in with read:audit or ask your administrator to enable the captain inbox.")
			requireText(t, s.render(&overviewOptions{}), "Visible work", "Visible run")
		}
	})
	t.Run("fallback", func(t *testing.T) {
		a, w := emptyOverview(t)
		w["items"] = []any{progressItem(parentRun, "needs_person")}
		for _, page := range []sample{a, nil} {
			s := snapshot(t, page, w, "")
			if len(s.Check) != 1 || s.Check[0].Run != parentRun || s.Complete != (page != nil) {
				t.Fatalf("lost work to check: %s", s.Summary)
			}
			requireText(t, s.Summary, "One piece of work may need you.")
		}
	})
	t.Run("match", func(t *testing.T) {
		for _, mode := range []string{"same_issue", "split", "campaign", "other_repo"} {
			t.Run(mode, func(t *testing.T) {
				a, w := emptyOverview(t)
				d := decision(childRun)
				child, parent := progressItem(childRun, "needs_person"), progressItem(parentRun, "needs_person")
				child["campaign_id"], parent["campaign_id"] = campaignID, campaignID
				a["items"] = []any{d}
				w["items"] = []any{parent}
				switch mode {
				case "same_issue":
					another := decision(childRun)
					another["id"] = campaignID
					a["items"] = []any{d, another}
					w["items"] = []any{child, parent}
				case "campaign":
					d["kind"], d["campaign_id"], d["id"] = "attend_human_led_campaign", campaignID, campaignID
					delete(d, "run_id")
				case "other_repo":
					d["repo"], d["run_id"] = "acme/other", parentRun
				}
				s := snapshot(t, a, w, "")
				if !s.Complete || len(s.Check) != 1 || s.Check[0].Run != parentRun || len(s.Needs) != len(a["items"].([]any)) {
					t.Fatalf("wrong decision/work match: %+v", s)
				}
				if mode == "same_issue" {
					requireText(t, s.Summary, "Two things need you. One more piece of work to check.")
					if s.Needs[0].Issue != "issue:42" {
						t.Fatal("missing joined issue")
					}
				}
				if mode == "split" {
					requireText(t, s.render(&overviewOptions{}), "11111111…1111", "22222222…2222", "One thing needs you. One more piece of work to check.")
				}
			})
		}
	})
	t.Run("repo", testOverviewRepo)
	t.Run("unattributed", func(t *testing.T) {
		for _, conflict := range []bool{false, true} {
			t.Run(fmt.Sprint(conflict), func(t *testing.T) {
				a, w := emptyOverview(t)
				a["items"] = []any{escalation(sample{"run_id": childRun})}
				if conflict {
					one, two := progressItem(childRun, "moving"), progressItem(childRun, "moving")
					one["repo"], two["repo"] = "hidden/app", "other/app"
					w["items"] = []any{one, two}
				}
				if all := snapshot(t, a, w, ""); len(all.Needs) != 1 || !all.Complete {
					t.Fatal(all)
				}
				s := snapshot(t, a, w, app)
				assertGap(t, s, "attention", "unattributed")
				excludeText(t, s.render(&overviewOptions{json: true}), childRun, "hidden/app", "other/app", "planner")
			})
		}
	})
	t.Run("states", testOverviewStates)
	t.Run("requests", testOverviewRequests)
}

func testOverviewFields(t *testing.T) {
	for source, keys := range map[string][]string{
		"attention":     {"items", "truncated", "degraded", "scanned_runs", "captain_inbox"},
		"work":          {"items", "truncated", "degraded", "shipped", "checked_at"},
		"captain_inbox": {"unavailable", "page_cut", "escalations_truncated", "closed_escalation_count", "escalation_completeness_notice"},
	} {
		for _, key := range keys {
			bad := []any{"absent", nil, 17}
			if key == "scanned_runs" || key == "closed_escalation_count" {
				bad = []any{"absent", nil, "0", -1, 1.5}
			}
			if key == "checked_at" || key == "escalation_completeness_notice" {
				bad = append(bad, "", "wrong")
			}
			if key == "captain_inbox" {
				bad = bad[1:]
			}
			for i, value := range bad {
				t.Run(fmt.Sprintf("%s/%s/%d", source, key, i), func(t *testing.T) {
					a, w := emptyOverview(t)
					target := map[string]sample{"attention": a, "work": w, "captain_inbox": a["captain_inbox"].(sample)}[source]
					if value == "absent" {
						delete(target, key)
					} else {
						target[key] = value
					}
					src, reason := source, "invalid_"+key
					if key == "captain_inbox" {
						src, reason = "captain_inbox", "invalid_metadata"
					}
					s := snapshot(t, a, w, "")
					assertGap(t, s, src, reason)
					obj := decoded(t, s.render(&overviewOptions{json: true}))
					if key == "shipped" && obj["shipped_24h"] != nil || source == "work" && key == "items" && (obj["moving"] != nil || obj["waiting"] != nil) {
						t.Fatal("unread count should be null")
					}
					if source == "work" {
						a["items"] = []any{decision(childRun)}
					} else {
						w["items"] = []any{progressItem(parentRun, "needs_person")}
					}
					s = snapshot(t, a, w, "")
					assertGap(t, s, src, reason)
					requireText(t, s.render(&overviewOptions{}), "Visible")
					s = snapshot(t, a, w, "foreign/app")
					assertGap(t, s, src, reason)
					excludeText(t, s.render(&overviewOptions{}), "Visible")
				})
			}
		}
	}
}

func testOverviewRows(t *testing.T) {
	for source, keys := range map[string][]string{
		"attention": {"kind", "id", "title", "repo", "priority", "context", "detail_path", "run_id", "since"},
		"work":      {"state", "step", "title", "repo", "steps_done", "steps_total", "run_id", "started_at", "issue_ref", "last_report_at", "state_since", "campaign_id"},
		"shipped":   {"run_id", "repo", "title", "merged_at"},
	} {
		for _, key := range keys {
			t.Run(source+"/"+key, func(t *testing.T) {
				a, w := emptyOverview(t)
				good, bad, other := progressItem(childRun, "failed"), progressItem(parentRun, "quiet"), progressItem(campaignID, "failed")
				target, list := w, "items"
				if source == "attention" {
					target = a
					good, bad, other = decision(childRun), decision(parentRun), decision(campaignID)
				}
				if source == "shipped" {
					list = "shipped"
					for _, v := range []sample{good, bad, other} {
						v["merged_at"] = recorded
					}
				}
				good["title"], other["title"] = "Before", "After"
				for _, value := range []any{"absent", nil, false, ""} {
					if value == "absent" {
						if key == "since" || key == "campaign_id" || key == "issue_ref" || key == "state_since" || key == "last_report_at" {
							continue
						}
						delete(bad, key)
					} else {
						bad[key] = value
					}
					if key == "kind" && value == "" {
						bad[key] = "future"
					}
					if key == "issue_ref" && value == "" {
						bad[key] = "issue:;false"
					}
					target[list] = []any{good, bad, other}
					s := snapshot(t, a, w, "")
					assertGap(t, s, source, "invalid_row")
					if source == "shipped" {
						if *s.Shipped != 2 {
							t.Error("lost readable merges")
						}
					} else {
						requireText(t, s.render(&overviewOptions{}), "Before", "After")
					}
				}
			})
		}
	}
	for _, source := range []string{"attention", "work", "shipped"} {
		t.Run(source+"/malformed", func(t *testing.T) {
			a, w := emptyOverview(t)
			switch source {
			case "attention":
				a["items"] = []any{decision(childRun), false, decision(parentRun)}
			case "work":
				w["items"] = []any{progressItem(childRun, "failed"), "bad", progressItem(parentRun, "quiet")}
			case "shipped":
				w["shipped"] = []any{nil}
			}
			s := snapshot(t, a, w, "")
			assertGap(t, s, source, "invalid_row")
			if source != "shipped" {
				requireText(t, s.render(&overviewOptions{}), "11111111…1111", "22222222…2222")
			}
		})
	}
}

func testOverviewRepo(t *testing.T) {
	const nested = "Acme/team/app"
	a, w := emptyOverview(t)
	foreign := decision(parentRun)
	foreign["title"], foreign["repo"] = "FOREIGN", "acme/team/app"
	local := decision(childRun)
	local["repo"] = nested
	d7, _, plain := captainItem(t, 0)
	d7["repo"], plain["repository"], plain["reference"] = nested, nested, nested+" D7"
	other, _, _ := captainItem(t, 0)
	a["items"] = []any{foreign, local, d7, other, escalation(sample{"repository": nested}), escalation(sample{"issue_ref": "acme/app#45"}), escalation(sample{"run_id": childRun}), escalation(sample{"run_id": campaignID})}
	first := progressItem(parentRun, "failed")
	first["title"] = "FOREIGN WORK"
	second := progressItem(campaignID, "moving")
	second["repo"] = nested
	w["items"] = []any{first, second, progressItem(parentRun, "moving")}
	w["shipped"] = []any{sample{"repo": app, "title": "FOREIGN MERGE", "run_id": parentRun, "merged_at": recorded}, sample{"repo": nested, "title": "local", "run_id": childRun, "merged_at": recorded}}
	all, s := snapshot(t, a, w, ""), snapshot(t, a, w, nested)
	if !all.Complete || *all.Next != "fishhawk run status "+parentRun || len(all.Needs) != 8 || len(all.Stalled) != 1 || all.Moving.Total != 2 || *all.Shipped != 2 {
		t.Fatal(all)
	}
	if !s.Complete || *s.Next != "fishhawk run status "+childRun || len(s.Needs) != 5 || len(s.Stalled) != 0 || s.Moving.Total != 1 || *s.Shipped != 1 {
		t.Fatalf("filter failed: %+v", s)
	}
	for _, row := range s.Needs {
		if row.Repo != nested {
			t.Fatal(row)
		}
	}
	excludeText(t, s.render(&overviewOptions{json: true}), "FOREIGN", parentRun, "acme/team/app")
	scoped := snapshot(t, a, w, app)
	if len(scoped.Needs) != 2 || scoped.Needs[1].Issue != "acme/app#45" {
		t.Fatal(scoped)
	}
	w["truncated"] = true
	assertGap(t, snapshot(t, a, w, "absent/repo"), "work", "truncated")

	for name, change := range map[string]sample{
		"age": {"age_seconds": -1}, "missing": {"age_seconds": nil}, "role": {"sender_role": "operator"}, "sequence": {"sent_sequence": 0},
		"extra": {"anchor": sample{"repository": app, "extra": nil}}, "empty": {"anchor": sample{}}, "run": {"anchor": sample{"run_id": "BAD"}}, "issue": {"anchor": sample{"issue_ref": "x/y#0"}}, "repo": {"anchor": sample{"repository": "BAD"}},
	} {
		t.Run(name, func(t *testing.T) {
			a, w := emptyOverview(t)
			row := escalation(sample{"repository": app})
			ref := row["context"].(sample)["crew_escalation"].(sample)
			for k, v := range change {
				if v == nil {
					delete(ref, k)
				} else {
					ref[k] = v
				}
			}
			a["items"] = []any{decision(childRun), row, decision(parentRun)}
			s := snapshot(t, a, w, app)
			assertGap(t, s, "captain_inbox", "invalid_escalation")
			if len(s.Needs) != 2 {
				t.Fatal("lost good decisions")
			}
			excludeText(t, s.render(&overviewOptions{json: true}), "BAD", "operator", "planner")
		})
	}
}

func testOverviewStates(t *testing.T) {
	a, _ := emptyOverview(t)
	w := wirePage(t, "work_list")
	quiet := progressItem(childRun, "quiet")
	quiet["state_since"] = recorded
	rows := w["items"].([]any)
	rows[0].(sample)["last_report_at"] = recorded
	rows = append(rows, quiet, progressItem(parentRun, "future"))
	for _, step := range []string{"plan", "check", "merge", "future", "unknown"} {
		r := progressItem(childRun, "moving")
		r["step"] = step
		rows = append(rows, r)
	}
	w["items"] = rows
	d := decision(childRun)
	delete(d, "since")
	a["items"] = []any{d}
	s := snapshot(t, a, w, "")
	if !s.Complete || *s.Shipped != 2 || s.Moving.Total != 8 || s.Moving.Starting != 1 || s.Waiting.Waiting != 2 || s.Waiting.NotStarted != 1 || len(s.Stalled) != 5 {
		t.Fatalf("state counts: %+v", s)
	}
	for _, step := range []string{"plan", "build", "check", "merge", "deploy"} {
		if s.Moving.Steps[step] != 1 {
			t.Errorf("lost %s", step)
		}
	}
	if s.Moving.Steps["unknown"] != 2 || s.Stalled[4].Kind != "unknown" {
		t.Fatal(s)
	}
	out := s.render(&overviewOptions{})
	if strings.Count(out, "quiet for 8 min") != 2 {
		t.Fatal(out)
	}
	requireText(t, out, "waiting unknown", "2 waiting", "1 not started", "2 in the past 24 hours", "2 unknown")
}

func testOverviewRequests(t *testing.T) {
	for i, name := range []string{"DECISION acme/app D7", "DECISION acme/app D1", "ACTION acme/app A3"} {
		t.Run(name, func(t *testing.T) {
			a, w := emptyOverview(t)
			row, entry, plain := captainItem(t, i)
			plain["raised_at"] = recorded
			entry["open_blocks"] = i
			a["items"] = []any{row}
			s := snapshot(t, a, w, "")
			long := s.render(&overviewOptions{})
			obj := s.render(&overviewOptions{json: true})
			requireText(t, long, name+", waiting 8 min", "fishhawk inbox")
			if !s.Complete || len(s.Needs) != 1 || s.Needs[0].Blocks != i || s.Needs[0].Pointer != "fishhawk inbox" {
				t.Fatal(s)
			}
			requireText(t, obj, recorded, `"label":"`+strings.Fields(name)[0], `"id":"`+strings.Fields(name)[2])
			if i == 0 {
				excludeText(t, obj, "open_blocks")
				excludeText(t, long, "blocks")
			} else {
				requireText(t, long, []string{"", "blocks 1 open item —", "blocks 2 open items"}[i])
			}
			for _, v := range []any{"absent", nil, false, sample{"text": "PRIVATE", "markdown": 7}} {
				if v == "absent" {
					delete(plain, "rendered")
				} else {
					plain["rendered"] = v
				}
				after := snapshot(t, a, w, "")
				if after.render(&overviewOptions{}) != long || after.render(&overviewOptions{json: true}) != obj {
					t.Error("rendering depended on request prose")
				}
			}
		})
	}
	for key, bad := range map[string][]any{
		"kind": {"action", "unexpected"}, "id": {"D0", "X2", "A7", "D01", "D!", "d7", "D1234567890123456789"}, "repository": {"", "bad", "other/repo"}, "reference": {"", "other/repo D7", "acme/app D8"},
		"state": {"closed"}, "raised_at": {"not a time"}, "open_blocks": {-1, 1.5}, "outer_id": {"captain_request:D8"}, "outer_repo": {"other/repo"}, "request": {sample{}},
	} {
		for i, value := range append([]any{"absent", nil, true}, bad...) {
			t.Run(fmt.Sprintf("%s/%d", key, i), func(t *testing.T) {
				a, w := emptyOverview(t)
				row, entry, plain := captainItem(t, 0)
				target, field := plain, key
				if key == "open_blocks" || key == "request" {
					target = entry
				}
				if strings.HasPrefix(key, "outer_") {
					target = row
					field = strings.TrimPrefix(key, "outer_")
				}
				if value == "absent" {
					delete(target, field)
				} else {
					target[field] = value
				}
				a["items"] = []any{decision(childRun), row, decision(parentRun)}
				s := snapshot(t, a, w, "")
				assertGap(t, s, "captain_inbox", "invalid_request")
				if len(s.Needs) != 3 || s.Needs[1].ID != "" {
					t.Fatal("expected identity-free placeholder")
				}
				for _, out := range []string{s.render(&overviewOptions{}), s.render(&overviewOptions{json: true})} {
					requireText(t, out, "Two things need you.", "Request details unavailable", "fishhawk inbox", childRun[:8], parentRun[:8])
					excludeText(t, out, "D7", "D8", "other/repo", "Three things")
				}
			})
		}
	}
	for _, kind := range []string{"captain_request", "crew_escalation", "clarification"} {
		t.Run("conflict_"+kind, func(t *testing.T) {
			a, w := emptyOverview(t)
			var row sample
			switch kind {
			case "captain_request":
				row, _, _ = captainItem(t, 0)
				row["context"].(sample)["crew_escalation"] = sample{}
			case "crew_escalation":
				row = escalation(sample{"repository": app})
				row["context"].(sample)["captain_request"] = sample{}
			default:
				row = decision(childRun)
				row["kind"] = kind
				row["context"].(sample)["captain_request"] = sample{}
			}
			a["items"] = []any{row}
			s := snapshot(t, a, w, app)
			if len(s.Needs) != 0 || s.status() != 3 {
				t.Fatalf("showed ambiguous row: %+v", s)
			}
		})
	}
	t.Run("known_repository", func(t *testing.T) {
		a, w := emptyOverview(t)
		row, entry, _ := captainItem(t, 0)
		entry["open_blocks"] = -1
		a["items"] = []any{row}
		for _, repo := range []string{app, "other/repo"} {
			s := snapshot(t, a, w, repo)
			assertGap(t, s, "captain_inbox", "invalid_request")
			if (len(s.Needs) == 1) != (repo == app) {
				t.Fatalf("placeholder filter: %+v", s)
			}
			excludeText(t, s.render(&overviewOptions{json: true}), "D7")
		}
	})
	t.Run("ambiguous", func(t *testing.T) {
		a, w := emptyOverview(t)
		row, entry, _ := captainItem(t, 0)
		entry["repository"] = "other/repo"
		a["items"] = []any{row}
		s := snapshot(t, a, w, app)
		assertGap(t, s, "captain_inbox", "invalid_request")
		excludeText(t, s.render(&overviewOptions{json: true}), "other/repo", "D7", "Request details unavailable")
		requireText(t, s.Summary, "Can't tell whether anything needs you.")
	})
	t.Run("clarification", func(t *testing.T) {
		a, w := emptyOverview(t)
		a["items"] = []any{wirePage(t, "attention_list_mixed")["items"].([]any)[1]}
		s := snapshot(t, a, w, "")
		requireText(t, s.render(&overviewOptions{}), `"Clarification run"`, "the planner has questions")
		excludeText(t, s.render(&overviewOptions{json: true}), "Which auth backend", "the existing session store")
	})
}
