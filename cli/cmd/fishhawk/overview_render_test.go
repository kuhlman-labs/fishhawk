package main

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestOverviewRender(t *testing.T) {
	for _, tc := range []struct {
		name    string
		needs   int
		states  string
		partial bool
		prefix  string
	}{
		{"zero", 0, "", false, "Nothing needs you."},
		{"one", 1, "", false, "One thing needs you."},
		{"crew", 1, "", false, "One thing needs you."},
		{"several", 3, "", false, "Three things need you."},
		{"moving", 0, strings.Repeat("moving ", 7), false, "Nothing needs you. Seven pieces of work are moving."},
		{"quiet", 0, "quiet", false, "Nothing needs you. One piece of work is quiet."},
		{"failed", 0, "failed", false, "Nothing needs you. One piece of work has failed."},
		{"unknown", 0, "unknown", false, "Nothing needs you. One piece of work is in an unknown state."},
		{"stalled", 0, "failed failed quiet quiet unknown unknown", false, "Nothing needs you. Two pieces of work have failed. Two pieces of work are quiet. Two pieces of work are in an unknown state."},
		{"check", 0, "needs_person", false, "One piece of work may need you."},
		{"checks", 0, "needs_person needs_person", false, "Two pieces of work may need you."},
		{"split", 2, "needs_person", false, "Two things need you. One more piece of work to check."},
		{"plural", 1, "needs_person needs_person", false, "One thing needs you. Two more pieces of work to check."},
		{"partial", 2, "needs_person quiet failed unknown", true, "Two things need you. One more piece of work to check. Captain requests couldn't be read."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, w := emptyOverview(t)
			for range tc.needs {
				a["items"] = append(a["items"].([]any), decision(childRun))
			}
			if tc.name == "crew" {
				a["items"] = []any{escalation(sample{"repository": app})}
			}
			for _, state := range strings.Fields(tc.states) {
				w["items"] = append(w["items"].([]any), progressItem(parentRun, state))
			}
			status := 0
			if tc.partial {
				a["captain_inbox"] = sample{"unavailable": true, "page_cut": false, "escalations_truncated": false}
				status = 3
			}
			s := snapshot(t, a, w, "")
			long, short := s.render(&overviewOptions{}), s.render(&overviewOptions{short: true})
			obj := decoded(t, s.render(&overviewOptions{json: true}))
			if !strings.HasPrefix(long, short) || !strings.HasPrefix(short, tc.prefix) || obj["summary"] != strings.TrimSuffix(short, "\n") || s.status() != status {
				t.Fatalf("want %q (%d), got %d: %s", tc.prefix, status, s.status(), long)
			}
			requireText(t, short, "Checked "+checked.Local().Format("15:04")+".")
			if tc.partial {
				requireText(t, short, "One piece of work has failed.", "One piece of work is quiet.", "One piece of work is in an unknown state.", "known so far")
			}
			if tc.name == "split" || tc.partial {
				excludeText(t, long, "Three things", "3 to check")
				requireText(t, long, "11111111…1111", "22222222…2222", "1 to check")
			}
			if tc.name == "crew" {
				requireText(t, long, "crew escalation from planner", "waiting 1 min", "fishhawk inbox")
			}
			if strings.Count(long, "\n !") != len(s.Stalled) {
				t.Fatal(long)
			}
		})
	}
	t.Run("next", func(t *testing.T) {
		for _, name := range []string{"run", "campaign", "inbox", "malicious", "bad_campaign", "list", "check", "stalled"} {
			t.Run(name, func(t *testing.T) {
				a, w := emptyOverview(t)
				d := decision(childRun)
				d["title"] = "fishhawk show ; echo bad"
				a["items"] = []any{d}
				want := "fishhawk run list"
				switch name {
				case "run":
					want = "fishhawk run status " + childRun
				case "campaign":
					d["kind"], d["campaign_id"] = "attend_human_led_campaign", campaignID
					delete(d, "run_id")
					want = "fishhawk campaign status " + campaignID
				case "inbox":
					row, _, _ := captainItem(t, 0)
					a["items"] = []any{row}
					want = "fishhawk inbox"
				case "bad_campaign":
					d["kind"], d["campaign_id"] = "attend_human_led_campaign", campaignID+";date"
					delete(d, "run_id")
				case "malicious":
					d["run_id"] = childRun + ";id"
					w["items"] = []any{progressItem("$(id)", "failed")}
				default:
					a["items"] = []any{}
					if name != "list" {
						state := "failed"
						if name == "check" {
							state = "needs_person"
						}
						w["items"] = []any{progressItem(parentRun, state)}
						want = "fishhawk run status " + parentRun
					}
				}
				s := snapshot(t, a, w, "")
				if s.Next == nil || *s.Next != want || strings.Count(s.render(&overviewOptions{}), "\nNext: ") != 1 {
					t.Fatalf("want %q, got %+v", want, s)
				}
			})
		}
	})
	t.Run("cleaner", func(t *testing.T) {
		for _, r := range []rune{'\x1b', '\r', '\n', '\t', '\x00', '\x07', '\x1f', '\x7f', '\u0085', '\u009b', '\u202e', '\u2066', '\u2028', '\u2029'} {
			t.Run(fmt.Sprintf("U+%04X", r), func(t *testing.T) {
				a, w := emptyOverview(t)
				d, work := decision(childRun), progressItem(parentRun, "failed")
				const clean = `left"right\end`
				dirty := "left" + string(r) + `"right\end`
				d["kind"], d["title"], work["title"] = "clarification", dirty, dirty
				a["items"], w["items"] = []any{d}, []any{work}
				s := snapshot(t, a, w, "")
				obj := decoded(t, s.render(&overviewOptions{json: true}))
				for _, key := range []string{"needs_you", "not_moving"} {
					if got := obj[key].([]any)[0].(sample)["title"]; got != clean {
						t.Errorf("%s title=%q, want %q", key, got, clean)
					}
				}
				out := s.render(&overviewOptions{})
				if strings.Count(out, strconv.Quote(clean)) != 2 || *s.Next != "fishhawk run status "+childRun || strings.Count(out, "\n !") != 1 {
					t.Errorf("unexpected quoting or Next: %q", out)
				}
			})
		}
	})
	t.Run("waits", func(t *testing.T) {
		a, w := emptyOverview(t)
		d := decision(childRun)
		for _, tc := range []struct {
			since string
			age   string
		}{{"2026-01-01T11:08:00Z", "1 d"}, {"2026-01-02T08:08:00Z", "3 hr"}, {"2026-01-02T11:07:53Z", "7 sec"}} {
			d["since"] = tc.since
			a["items"] = []any{d}
			requireText(t, snapshot(t, a, w, "").render(&overviewOptions{}), "waiting "+tc.age)
		}
	})
	t.Run("local_date", func(t *testing.T) {
		past := checked.Add(-24 * time.Hour)
		s := projectOverview(overviewPages{refused: true}, "", checked, &past)
		requireText(t, s.Summary, "Last complete "+past.Local().Format("2006-01-02 15:04")+".")
		requireText(t, s.render(&overviewOptions{json: true}), past.Format(time.RFC3339), checked.Format(time.RFC3339))
	})
}

func TestOverviewWatch(t *testing.T) {
	oldWait, oldNow := overviewWait, overviewNow
	t.Cleanup(func() { overviewWait, overviewNow = oldWait, oldNow })
	for _, mode := range []string{"long", "short", "json"} {
		args := []string{"--watch"}
		if mode != "long" {
			args = append(args, "--"+mode)
		}
		t.Run("time/"+mode, func(t *testing.T) {
			a, w := emptyOverview(t)
			start := time.Date(2026, 1, 2, 14, 4, 0, 0, time.Local)
			now := start
			overviewNow = func() time.Time { return now }
			var active atomic.Int32
			srv := overviewServer(t, func(out http.ResponseWriter, r *http.Request, n int) {
				active.Add(1)
				defer active.Add(-1)
				if n > 5 {
					t.Error("extra request")
					return
				}
				if n == 0 || n == 5 {
					http.Error(out, "private", http.StatusServiceUnavailable)
					return
				}
				if r.URL.Path == attentionPath {
					if n == 1 {
						a := maps.Clone(a)
						a["items"] = []any{decision(childRun)}
						io.WriteString(out, encoded(a))
						return
					}
					if n == 2 {
						http.Error(out, "private", http.StatusInternalServerError)
						return
					}
					io.WriteString(out, encoded(a))
				} else {
					work := maps.Clone(w)
					work["checked_at"] = start.Add(time.Duration(n+10) * time.Minute)
					work["truncated"] = n == 3
					io.WriteString(out, encoded(work))
				}
			})
			loads := countOverviewLoads(t)
			rounds := 0
			var output, diag strings.Builder
			var blocks []string
			overviewWait = func(_ chan os.Signal, interval time.Duration) bool {
				rounds++
				if active.Load() != 0 || interval != 30*time.Second || *loads != rounds {
					t.Error("overlap, delay or credentials", interval, rounds, *loads)
				}
				srv.check(t, rounds, "Bearer stored")
				blocks = append(blocks, output.String())
				output.Reset()
				now = now.Add(time.Minute)
				return rounds < 6
			}
			if code := run(args, &output, &diag); code != 3 || diag.Len() != 0 || rounds != 6 {
				t.Fatalf("rounds=%d status=%d stderr=%q", rounds, code, diag.String())
			}
			for i, block := range blocks {
				if !strings.HasSuffix(block, "\n") || (mode == "long" && strings.HasPrefix(block, "\n") != (i != 0)) || (mode != "long" && strings.Count(block, "\n") != 1) {
					t.Fatalf("framing round %d: %q", i, block)
				}
				complete := i == 1 || i == 4
				last := []int{-1, 1, 1, 1, 4, 4}[i]
				observed := start.Add(time.Duration(i) * time.Minute)
				requireText(t, block, "Checked "+observed.Format("15:04"))
				if i != 1 {
					excludeText(t, block, childRun, "Visible run", "One thing needs you.")
				}
				if mode == "json" {
					obj := decoded(t, block)
					var want any
					if last >= 0 {
						want = start.Add(time.Duration(last) * time.Minute).Format(time.RFC3339)
					}
					if obj["last_complete_at"] != want || obj["complete"] != complete || obj["checked_at"] != observed.Format(time.RFC3339) {
						t.Errorf("round %d last_complete_at=%v want %v", i, obj["last_complete_at"], want)
					}
				}
				if !complete && last >= 0 {
					requireText(t, block, "Last complete "+start.Add(time.Duration(last)*time.Minute).Format("15:04"))
				} else {
					excludeText(t, block, "Last complete")
				}
			}
		})
		t.Run("writes/"+mode+"/broken_pipe", func(t *testing.T) {
			a, w := emptyOverview(t)
			srv := serveOverview(t, a, w)
			overviewWait = func(chan os.Signal, time.Duration) bool { t.Fatal("retried closed pipe"); return true }
			var diag strings.Builder
			if code := run(args, closedOverviewPipe{}, &diag); code != 0 || diag.Len() != 0 {
				t.Fatalf("status=%d stderr=%q", code, diag.String())
			}
			srv.check(t, 1, "Bearer synthetic")
		})
		for _, kind := range []string{"short_write", "read_only"} {
			t.Run("writes/"+mode+"/"+kind, func(t *testing.T) {
				a, w := emptyOverview(t)
				srv := serveOverview(t, a, w)
				overviewWait = func(chan os.Signal, time.Duration) bool { t.Fatal("retried broken output"); return true }
				var writer io.Writer = inboxFault{short: true}
				if kind == "read_only" {
					f := readOnlyOverviewFile(t)
					defer f.Close()
					writer = f
				}
				var diag strings.Builder
				if code := run(args, writer, &diag); code != 1 || diag.String() != "fishhawk: cannot write overview to stdout\n" {
					t.Fatalf("status=%d stderr=%s", code, diag.String())
				}
				srv.check(t, 1, "Bearer synthetic")
			})
		}
	}
	for _, status := range []int{0, 3} {
		for _, kind := range []string{"cancel", "handback", "elapsed"} {
			t.Run(fmt.Sprintf("%s/%d", kind, status), func(t *testing.T) {
				a, w := emptyOverview(t)
				srv := overviewServer(t, func(out http.ResponseWriter, r *http.Request, n int) {
					if n == 0 && status == 3 {
						http.Error(out, "PRIVATE", http.StatusServiceUnavailable)
						return
					}
					if r.URL.Path == attentionPath {
						io.WriteString(out, encoded(a))
					} else {
						io.WriteString(out, encoded(w))
					}
				})
				loads := countOverviewLoads(t)
				waits := 0
				overviewWait = func(signals chan os.Signal, _ time.Duration) bool {
					waits++
					if waits > 1 {
						return false
					}
					if cap(signals) != 1 {
						t.Fatal("expected one-slot channel")
					}
					switch kind {
					case "cancel":
						signals <- os.Interrupt
						return oldWait(signals, time.Minute)
					case "handback":
						signals <- os.Interrupt
					}
					return true
				}
				rounds, want := 1, status
				if kind == "elapsed" {
					rounds, want = 2, 0
				}
				out := invokeOverview(t, want, "--watch", "--short")
				if *loads != rounds || waits != rounds || strings.Count(out, "\n") != rounds {
					t.Fatalf("loads=%d waits=%d output=%q", *loads, waits, out)
				}
				srv.check(t, rounds, "Bearer stored")
			})
		}
	}
	t.Run("cancel/blocked", func(t *testing.T) {
		signals := make(chan os.Signal, 1)
		canceled := make(chan struct{}, 2)
		var calls atomic.Int32
		srv := overviewServer(t, func(_ http.ResponseWriter, r *http.Request, _ int) {
			if calls.Add(1) == 2 {
				signals <- os.Interrupt
			}
			<-r.Context().Done()
			canceled <- struct{}{}
		})
		_, opts := overviewFlags(io.Discard)
		if _, interrupted := readOverview(newClient(opts.commonFlags), signals); !interrupted {
			t.Fatal("did not discard canceled round")
		}
		for range 2 {
			select {
			case <-canceled:
			case <-time.After(overviewBound):
				t.Fatal("request not canceled")
			}
		}
		srv.check(t, 1, "Bearer synthetic")
	})
}

type closedOverviewPipe struct{}

func (closedOverviewPipe) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func readOnlyOverviewFile(t *testing.T) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "output")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
