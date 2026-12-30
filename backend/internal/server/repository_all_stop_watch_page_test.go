package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
)

// One source and one event per clone. Reconstruct the candidate from the
// two durable histories without starting a sweep.
type watchPageFaults struct {
	*watchAllStopPG
	clock *testClock
	log   watchActLog
	pager *stubRepositoryPager
	act   *allstop.Applied
	id    watchPageID
	key   string
}

func newWatchPageFaults(t *testing.T, kind string) *watchPageFaults {
	t.Helper()
	return newWatchPageFaultsFor(t, kind, false)
}

func newWatchPageFaultsFor(t *testing.T, kind string, tenanted bool) *watchPageFaults {
	t.Helper()
	pg := newWatchPagePG(t)
	f := &watchPageFaults{watchAllStopPG: pg, clock: &testClock{t: pg.s.nowFunc()}}
	f.pager = &stubRepositoryPager{pageClassRecorder: &pageClassRecorder{}, sinks: []string{"local"},
		res: issuecomment.RepositoryPageResult{Sinks: []string{"local"}, ClaimSequences: []int64{42}}}
	f.s.cfg.Logger = slog.New(slog.NewTextHandler(&f.log, nil))
	var account *uuid.UUID
	if tenanted {
		id := seedPGAccount(t, f.pool)
		account = &id
	}
	f.act = f.pageEngage(account, f.clock.now())
	f.id = pageIDFor(f.act, kind)
	f.wire()
	f.key = fmt.Sprintf("all-stop:%d:%s", f.act.Entry.Sequence, kind)
	return f
}

func (f *watchPageFaults) wire() {
	captain := &captainStub{}
	captain.seat(f.id.Partition, watchAllStopPGRepo, "github:captain", true)
	f.s.watchCaptainRead, f.s.issueNotifier, f.s.nowFunc = captain.read, f.pager, f.clock.now
}

func (f *watchPageFaults) restart() {
	f.drain()
	f.s = New(f.s.cfg)
	f.wire()
}

func (f *watchPageFaults) candidate() watchPageCandidate {
	f.t.Helper()
	st, err := f.store.Read(f.t.Context(), f.id.Partition, f.id.Repo)
	if err != nil {
		f.t.Fatal(err)
	}
	var pages []allstop.ChainEntry
	for _, e := range f.pageEntries(allstop.CategoryWatchPage) {
		pages = append(pages, allstop.ChainEntry{Sequence: e.Sequence, Category: e.Category,
			Timestamp: e.Timestamp, AccountID: e.AccountID, Payload: e.Payload})
	}
	for _, c := range watchPageCandidates(st, pages, f.clock.now()) {
		if c.id.matches(f.id) {
			return c
		}
	}
	f.t.Fatalf("missing candidate for %s", f.key)
	return watchPageCandidate{}
}

func (f *watchPageFaults) deliver(id watchPageID, sender holdNoticeSender) {
	f.t.Helper()
	err := f.s.deliverWatchPage(f.t.Context(), f.store, sender, id)
	f.drain()
	if err != nil {
		f.t.Fatal(err)
	}
}

// Count actual claims and check the key and outcome correlation independently
// of the decoder's fold. Return the last row for case-specific assertions.
func (f *watchPageFaults) protocol(phases ...string) watchPagePayload {
	f.t.Helper()
	rows := f.pageEntries(allstop.CategoryWatchPage)
	if len(rows) != len(phases) {
		f.t.Fatalf("got %d protocol rows, want %v", len(rows), phases)
	}
	var claim int64
	var last watchPagePayload
	attempt := 0
	for i, e := range rows {
		var p watchPagePayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			f.t.Fatal(err)
		}
		p.Partition = e.AccountID
		if phases[i] == "claimed" {
			attempt++
			claim = e.Sequence
		} else if p.ClaimSequence != claim {
			f.t.Fatalf("outcome references claim %d, want %d", p.ClaimSequence, claim)
		}
		if p.Phase != phases[i] || p.Attempt != attempt || p.DedupeKey != f.key || !p.matches(f.id) {
			f.t.Fatalf("row %d: got %s, want %s attempt %d key %s", i, e.Payload, phases[i], attempt, f.key)
		}
		last = p
	}
	return last
}

// Read the chain even when the projection failed. Every durable send must
// have its own pager handoff, including a duplicate after a lost outcome.
func (f *watchPageFaults) reports(want int) []*audit.Entry {
	f.t.Helper()
	crew, calls := f.pageEntries(crewmessage.CategorySent), f.pager.calls()
	pages := f.pageEntries(CategoryCrewEscalationPage)
	if len(crew) != want || len(calls) != want || len(pages) != want {
		f.t.Fatalf("crew=%d pager calls=%d pager records=%d, want %d each", len(crew), len(calls), len(pages), want)
	}
	for i, e := range crew {
		var page crewEscalationPagePayload
		if err := json.Unmarshal(pages[i].Payload, &page); err != nil {
			f.t.Fatal(err)
		}
		if !allstop.SamePartition(e.AccountID, f.id.Partition) || !allstop.SamePartition(pages[i].AccountID, f.id.Partition) ||
			!allstop.SamePartition(calls[i].AccountID, f.id.Partition) {
			f.t.Fatal("crew message or pager crossed accounts")
		}
		if calls[i].SourceSequence != e.Sequence || page.SourceSequence != e.Sequence || page.Outcome != "paged" {
			f.t.Fatalf("crew %d: pager source %d, record %+v", e.Sequence, calls[i].SourceSequence, page)
		}
		if summary := watchPageSummary(f.t, e); !strings.HasSuffix(summary, "\ndedupe_key: "+f.key) {
			f.t.Fatalf("want stable key %s in %q", f.key, summary)
		}
	}
	return crew
}

func watchPageSummary(t *testing.T, e *audit.Entry) string {
	t.Helper()
	var wire struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(e.Payload, &wire); err != nil {
		t.Fatal(err)
	}
	msg, err := crewmessage.Parse(wire.Message)
	if err != nil {
		t.Fatal(err)
	}
	return msg.Payload.Summary
}

func (f *watchPageFaults) requireLog(level, text string) {
	f.t.Helper()
	for line := range strings.SplitSeq(f.log.String(), "\n") {
		if strings.Contains(line, "level="+level) && strings.Contains(line, "dedupe_key="+f.key) && strings.Contains(line, text) {
			return
		}
	}
	f.t.Fatalf("missing %s %q for %s in %s", level, text, f.key, f.log.String())
}

func (f *watchPageFaults) exec(sql string) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), sql); err != nil {
		f.t.Fatal(err)
	}
}

func TestWatchPage_ClaimAndSendFailures(t *testing.T) {
	for _, fault := range []string{"read", "append", "commit", "missing mailbox", "missing store"} {
		t.Run(fault, func(t *testing.T) {
			f := newWatchPageFaults(t, "engage")
			claims, sends := 0, 0
			var store watchPageStore = watchPageAppendFunc(func(ctx context.Context, part *uuid.UUID, repo, stop string, stamp time.Time,
				decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
				claims++
				if fault == "read" {
					return nil, errors.New("claim read failed")
				}
				return f.store.AppendWatchPage(ctx, part, repo, stop, stamp, decide)
			})
			var sender holdNoticeSender = watchPageSendFunc(func(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
				sends++
				return f.s.cfg.CrewMailbox.Send(ctx, p)
			})
			wantClaims, diagnostic := 1, "claim read failed"
			switch fault {
			case "append":
				f.exec(`ALTER TABLE audit_entries ADD CONSTRAINT reject_claim CHECK (payload->>'phase' <> 'claimed') NOT VALID`)
				diagnostic = "reject_claim"
			case "commit":
				f.exec(`CREATE FUNCTION reject_claim() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN RAISE EXCEPTION 'claim commit rejected'; END $$;
					CREATE CONSTRAINT TRIGGER reject_claim AFTER INSERT ON audit_entries
					DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.payload->>'phase' = 'claimed')
					EXECUTE FUNCTION reject_claim()`)
				diagnostic = "claim commit rejected"
			case "missing mailbox":
				sender, wantClaims, diagnostic = nil, 0, "needs a page store and crew mailbox"
			case "missing store":
				store, wantClaims, diagnostic = nil, 0, "needs a page store and crew mailbox"
			}
			err := f.s.deliverWatchPage(t.Context(), store, sender, f.id)
			f.drain()
			if err == nil || claims != wantClaims || sends != 0 {
				t.Fatalf("claims=%d sends=%d err=%v, want %d claims, no send and a pre-claim error", claims, sends, err, wantClaims)
			}
			f.requireLog("WARN", diagnostic)
			f.protocol()
			f.reports(0)
		})
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"transient", errors.New("mailbox unavailable")},
		{"parse", &crewmessage.ParseError{Msg: "invalid JSON"}},
		{"schema", &crewmessage.SchemaError{Path: "/", Message: "invalid message"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchPageFaults(t, "engage")
			stamp := f.clock.now()
			sends := 0
			f.deliver(f.id, watchPageSendFunc(func(_ context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
				sends++
				if err := crewmessage.Validate(p.RawMessage); err != nil {
					t.Fatal(err)
				}
				f.clock.advance(5 * time.Second)
				return nil, fmt.Errorf("mailbox: %w", tc.err)
			}))
			if sends != 1 {
				t.Fatalf("mailbox calls=%d, want 1", sends)
			}
			f.reports(0)
			if tc.name == "transient" {
				f.requireLog("WARN", "error_class=send_failed")
				p := f.protocol("claimed", "failed")
				if p.ErrorClass != "send_failed" || p.RetryAt == nil || !p.RetryAt.Equal(stamp.Add(30*time.Second)) || p.CrewSequence != 0 {
					t.Fatalf("wrong transient outcome: %+v", p)
				}
				f.clock.advance(24 * time.Second)
				f.deliver(f.id, f.s.cfg.CrewMailbox)
				f.protocol("claimed", "failed")
				f.clock.advance(time.Second)
				f.deliver(f.id, f.s.cfg.CrewMailbox)
				f.protocol("claimed", "failed", "claimed", "sent")
				f.reports(1)
				return
			}
			f.requireLog("ERROR", "error_class=message_invalid")
			p := f.protocol("claimed", "refused")
			if p.ErrorClass != "message_invalid" || p.RetryAt != nil || p.CrewSequence != 0 {
				t.Fatalf("wrong invalid-content outcome: %+v", p)
			}
			f.clock.advance(24 * time.Hour)
			f.deliver(f.id, f.s.cfg.CrewMailbox)
			f.protocol("claimed", "refused")
			f.reports(0)
		})
	}

	t.Run("projection", func(t *testing.T) {
		f := newWatchPageFaults(t, "expiry")
		f.exec(`ALTER TABLE crew_messages ADD CONSTRAINT reject_projection CHECK (false) NOT VALID`)
		f.deliver(f.id, f.s.cfg.CrewMailbox)
		crew := f.reports(1)
		p := f.protocol("claimed", "sent")
		if p.CrewSequence != crew[0].Sequence || p.RetryAt != nil || p.ErrorClass != "" ||
			f.count("SELECT count(*) FROM crew_messages WHERE sent_sequence=$1", crew[0].Sequence) != 0 {
			t.Fatalf("expected a durable but unprojected message %d: %+v", crew[0].Sequence, p)
		}
		f.requireLog("WARN", "reject_projection")
		f.requireLog("WARN", fmt.Sprintf("crew_sequence=%d", crew[0].Sequence))
		f.exec("ALTER TABLE crew_messages DROP CONSTRAINT reject_projection")
		f.clock.advance(24 * time.Hour)
		f.deliver(f.id, f.s.cfg.CrewMailbox)
		f.protocol("claimed", "sent")
		f.reports(1)
	})
}

// Bracket deadline construction on the wall clock. Only the remaining
// duration comes from the event clock. No sleeps or shared clock epoch.
func requireWatchPageDeadline(t *testing.T, ctx context.Context, start time.Time, budget time.Duration) {
	t.Helper()
	end, ok := ctx.Deadline()
	if !ok || end.Before(start.Add(budget)) || end.After(time.Now().Add(budget)) || ctx.Err() != nil {
		t.Fatalf("deadline=%v err=%v, want live context with %v budget", end, ctx.Err(), budget)
	}
}

func TestWatchPage_LeaseWindows(t *testing.T) {
	// The 2m claim leaves 90s to send. The post-build hook distinguishes
	// early rejection from the independent last check before Send.
	for _, tc := range []struct {
		name                    string
		lock, build             time.Duration
		cancelBuilt, cancelSent bool
		wantBuild, wantSend     int
	}{
		{name: "lock short", lock: 81 * time.Second},
		{name: "lock boundary", lock: 80 * time.Second, wantBuild: 1, wantSend: 1},
		{name: "build short", build: 81 * time.Second, wantBuild: 1},
		{name: "build boundary", build: 80 * time.Second, wantBuild: 1, wantSend: 1},
		{name: "cancel before send", cancelBuilt: true, wantBuild: 1},
		{name: "cancel during send", lock: 20 * time.Second, build: 40 * time.Second, cancelSent: true, wantBuild: 1, wantSend: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchPageFaults(t, "engage")
			stamp := f.clock.now()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var sendStart, outcomeStart time.Time
			builds, sends, appends := 0, 0, 0
			prev := noticeAfterSendDeadline
			noticeAfterSendDeadline = func(_ context.Context, key string) {
				builds++
				if key != f.key {
					t.Fatalf("built %q, want %q", key, f.key)
				}
				f.clock.advance(tc.build)
				if tc.cancelBuilt {
					cancel()
				}
				sendStart = time.Now()
				outcomeStart = sendStart
			}
			t.Cleanup(func() { noticeAfterSendDeadline = prev })
			start := time.Now()
			store := watchPageAppendFunc(func(c context.Context, part *uuid.UUID, repo, stop string, at time.Time,
				decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
				appends++
				if appends == 1 {
					requireWatchPageDeadline(t, c, start, 30*time.Second)
					f.clock.advance(tc.lock)
					outcomeStart = time.Now()
				} else {
					budget := 30 * time.Second
					if tc.cancelSent {
						budget = 15 * time.Second
					}
					requireWatchPageDeadline(t, c, outcomeStart, budget)
				}
				return f.store.AppendWatchPage(c, part, repo, stop, at, decide)
			})
			sender := watchPageSendFunc(func(c context.Context, _ crewmessage.SendParams) (*crewmessage.Row, error) {
				sends++
				pause := tc.lock + tc.build
				requireWatchPageDeadline(t, c, sendStart, 90*time.Second-pause)
				if tc.cancelSent {
					cancel()
					f.clock.advance(105*time.Second - pause)
				}
				outcomeStart = time.Now()
				return nil, errors.New("transient send")
			})
			err := f.s.deliverWatchPage(ctx, store, sender, f.id)
			f.drain()
			if err != nil || builds != tc.wantBuild || sends != tc.wantSend || appends != 2 {
				t.Fatalf("builds=%d sends=%d appends=%d err=%v, want %d builds, %d sends, 2 appends", builds, sends, appends, err, tc.wantBuild, tc.wantSend)
			}
			class := "lease_short"
			if tc.wantSend == 1 {
				class = "send_failed"
			}
			p := f.protocol("claimed", "failed")
			if p.ErrorClass != class || p.RetryAt == nil || !p.RetryAt.Equal(stamp.Add(30*time.Second)) {
				t.Fatalf("want %s with backoff from pre-lock stamp, got %+v", class, p)
			}
			f.reports(0)
		})
	}
	// Advance both the parent deadline and event clock in virtual time.
	// Only the locked state comes from PostgreSQL, outside the time bubble.
	f := newWatchPageFaults(t, "engage")
	for _, tc := range []struct {
		name                string
		lock, build         time.Duration
		wantBuild, wantSend int
	}{
		{"detached lock short", 16 * time.Second, 0, 0, 0},
		{"detached build short", 0, 16 * time.Second, 1, 0},
		{"detached pause", 5 * time.Second, 5 * time.Second, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				end, _ := ctx.Deadline()
				s := New(Config{})
				s.nowFunc = time.Now
				builds, sends := 0, 0
				setVar(t, &noticeAfterSendDeadline, func(context.Context, string) {
					builds++
					time.Sleep(tc.build)
				})
				store := watchPageAppendFunc(func(c context.Context, _ *uuid.UUID, _, _ string, _ time.Time,
					decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
					if d, _ := c.Deadline(); !d.Equal(end) {
						t.Fatalf("claim deadline %v, want %v", d, end)
					}
					time.Sleep(tc.lock)
					_, err := decide(f.act.State, nil)
					return &audit.Entry{Sequence: 1}, err
				})
				claim, err := s.claimWatchPage(ctx, store, f.id)
				if err != nil || !claim.deadline.Equal(end) {
					t.Fatalf("claim=%+v err=%v", claim, err)
				}
				sender := watchPageSendFunc(func(c context.Context, _ crewmessage.SendParams) (*crewmessage.Row, error) {
					sends++
					if d, _ := c.Deadline(); !d.Equal(end) {
						t.Fatalf("send deadline %v, want %v", d, end)
					}
					return nil, errors.New("transient send")
				})
				_, class, err := s.sendWatchPage(ctx, sender, claim)
				want := "lease_short"
				if tc.wantSend == 1 {
					want = "send_failed"
				}
				if err == nil || class != want || builds != tc.wantBuild || sends != tc.wantSend {
					t.Fatalf("class=%s builds=%d sends=%d err=%v", class, builds, sends, err)
				}
			})
		})
	}
}

func TestWatchPage_AtLeastOnce(t *testing.T) {
	for _, fault := range []string{"sent append", "failed append", "refused append", "crash after claim", "lost commit reply", "backoff exceeds lease"} {
		t.Run(fault, func(t *testing.T) {
			f := newWatchPageFaults(t, "expiry")
			// Leave room for prior expired claims in the longer backoff case.
			f.clock.advance(20 * time.Minute)
			stamp := f.clock.now()
			due := 2 * time.Minute
			phases := []string{"claimed"}
			committed := 0
			calls := 0
			sender := watchPageSendFunc(func(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
				calls++
				if fault == "refused append" {
					return nil, &crewmessage.ParseError{Msg: "invalid content"}
				}
				return f.s.cfg.CrewMailbox.Send(ctx, p)
			})
			switch fault {
			case "sent append", "failed append", "refused append":
				// Reject only the outcome, leaving both claim and mailbox
				// transactions free to commit.
				f.exec(`ALTER TABLE audit_entries ADD CONSTRAINT reject_outcome CHECK
					(category <> 'repository_all_stop_watch_page' OR payload->>'phase' NOT IN ('sent','failed','refused')) NOT VALID`)
				switch fault {
				case "refused append":
					f.deliver(f.id, sender)
					f.requireLog("ERROR", "error_class=message_invalid")
				case "sent append":
					f.deliver(f.id, sender)
					committed = 1
				default:
					f.deliver(f.id, watchPageSendFunc(func(context.Context, crewmessage.SendParams) (*crewmessage.Row, error) {
						calls++
						return nil, errors.New("mailbox unavailable")
					}))
					f.requireLog("WARN", "error_class=send_failed")
				}
				if calls != 1 {
					t.Fatalf("initial sends=%d, want 1", calls)
				}
				f.requireLog("WARN", "reject_outcome")
				f.exec("ALTER TABLE audit_entries DROP CONSTRAINT reject_outcome")
			case "lost commit reply":
				lost := errors.New("lost claim commit reply")
				store := watchPageAppendFunc(func(ctx context.Context, part *uuid.UUID, repo, stop string, at time.Time,
					decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
					if _, err := f.store.AppendWatchPage(ctx, part, repo, stop, at, decide); err != nil {
						t.Fatal(err)
					}
					return nil, lost
				})
				err := f.s.deliverWatchPage(t.Context(), store, sender, f.id)
				f.drain()
				if !errors.Is(err, lost) || calls != 0 {
					t.Fatalf("unacknowledged claim: err=%v sends=%d", err, calls)
				}
				f.requireLog("WARN", lost.Error())
			case "crash after claim", "backoff exceeds lease":
				if fault == "backoff exceeds lease" {
					// Attempt four must wait four minutes even though its
					// lease expires after two.
					for i := 1; i <= 3; i++ {
						f.seedPage(f.id, "claimed", i, 0, stamp.Add(time.Duration(i-4)*5*time.Minute))
						phases = append(phases, "claimed")
					}
					due = 4 * time.Minute
				}
				if _, err := f.s.claimWatchPage(t.Context(), f.store, f.id); err != nil {
					t.Fatal(err)
				}
			}
			f.protocol(phases...)
			f.reports(committed)
			f.restart()
			c := f.candidate()
			if !c.state.owed() || !c.state.pendingClaimAt.Equal(stamp) || !c.state.retryAt.Equal(stamp.Add(due)) {
				t.Fatalf("unsettled claim due at %v, got %+v", stamp.Add(due), c.state)
			}
			calls = 0
			f.clock.advance(due - time.Microsecond)
			f.deliver(c.id, sender)
			if calls != 0 {
				t.Fatalf("premature mailbox calls=%d", calls)
			}
			f.protocol(phases...)
			f.reports(committed)
			f.clock.advance(time.Microsecond)
			f.deliver(c.id, sender)
			if calls != 1 {
				t.Fatalf("calls at retry deadline=%d, want exactly one", calls)
			}
			if fault == "refused append" {
				f.clock.advance(24 * time.Hour)
				f.deliver(c.id, sender)
				p := f.protocol("claimed", "claimed", "refused")
				if calls != 1 || p.ErrorClass != "message_invalid" || p.RetryAt != nil {
					t.Fatalf("terminal retry: calls=%d payload=%+v", calls, p)
				}
				f.reports(0)
				return
			}
			phases = append(phases, "claimed", "sent")
			p := f.protocol(phases...)
			crew := f.reports(committed + 1)
			if p.CrewSequence != crew[committed].Sequence || (committed == 1 && p.CrewSequence == crew[0].Sequence) {
				t.Fatalf("retry did not settle on its own crew sequence: %+v", p)
			}
			f.clock.advance(24 * time.Hour)
			f.deliver(c.id, sender)
			if calls != 1 {
				t.Fatalf("settled page sent again: %d calls", calls)
			}
			f.protocol(phases...)
			f.reports(committed + 1)
		})
	}
}

func TestWatchPage_LateDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, kind, event string
		delay             time.Duration
	}{
		{"unpaid engagement", "engage", "engagement", 0},
		{"failed expiry", "expiry", "expiry", 30 * time.Second},
		{"outcomeless expiry", "expiry", "expiry", 2 * time.Minute},
		{"release after claim", "expiry", "expiry", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchPageFaultsFor(t, tc.kind, tc.name == "failed expiry")
			stamp := f.clock.now()
			var phases []string
			switch tc.name {
			case "failed expiry":
				f.deliver(f.id, watchPageSendFunc(func(context.Context, crewmessage.SendParams) (*crewmessage.Row, error) {
					return nil, errors.New("mailbox unavailable")
				}))
				phases = []string{"claimed", "failed"}
			case "outcomeless expiry":
				if _, err := f.s.claimWatchPage(t.Context(), f.store, f.id); err != nil {
					t.Fatal(err)
				}
				phases = []string{"claimed"}
			}
			f.protocol(phases...)
			f.reports(0)
			beforeClaim := tc.name != "release after claim"
			if beforeClaim {
				f.pageRelease(f.act)
			} else {
				prev := noticeAfterSendDeadline
				noticeAfterSendDeadline = func(context.Context, string) {
					f.protocol("claimed")
					f.reports(0)
					f.pageRelease(f.act)
				}
				t.Cleanup(func() { noticeAfterSendDeadline = prev })
			}
			f.restart()
			c := f.candidate()
			if !c.state.owed() || c.released != beforeClaim {
				t.Fatalf("wrong reconstructed obligation: %+v", c)
			}
			if tc.delay > 0 {
				if !c.state.retryAt.Equal(stamp.Add(tc.delay)) {
					t.Fatalf("retry at %v, want %v", c.state.retryAt, stamp.Add(tc.delay))
				}
				f.clock.advance(tc.delay - time.Microsecond)
				f.deliver(c.id, f.s.cfg.CrewMailbox)
				f.protocol(phases...)
				f.reports(0)
				f.clock.advance(time.Microsecond)
			}
			f.deliver(c.id, f.s.cfg.CrewMailbox)
			p := f.protocol(append(phases, "claimed", "sent")...)
			report := f.reports(1)[0]
			if p.CrewSequence != report.Sequence {
				t.Fatalf("sent sequence %d, want %d", p.CrewSequence, report.Sequence)
			}
			want := fmt.Sprintf("Delayed report of watch all-stop %s for %s, stop %s. This stop has already been released. No release is needed for this stop. Check current repository status for other stops.", tc.event, f.id.Repo, f.id.StopID)
			if !beforeClaim {
				want = fmt.Sprintf("Watch all-stop %s for %s, stop %s. This stop may since have been released. Check current status before acting.", tc.event, f.id.Repo, f.id.StopID)
			}
			want += fmt.Sprintf(" For the reason, read engagement audit entry %d.\ndedupe_key: %s", f.id.ActSequence, f.key)
			if got := watchPageSummary(t, report); got != want {
				t.Errorf("summary=%q, want %q", got, want)
			}
			if n, m := len(f.pageEntries(allstop.CategoryEngaged)), len(f.pageEntries(allstop.CategoryReleased)); n != 1 || m != 1 {
				t.Fatalf("delivery changed stop acts: engaged=%d released=%d", n, m)
			}
		})
	}
}

func TestWatchPage_MissingRow(t *testing.T) {
	for _, projection := range []bool{false, true} {
		t.Run(fmt.Sprintf("projection=%t", projection), func(t *testing.T) {
			f := newWatchPageFaults(t, "engage")
			if projection {
				f.exec("ALTER TABLE crew_messages ADD CONSTRAINT reject_projection CHECK (false) NOT VALID")
			}
			f.deliver(f.id, watchPageSendFunc(func(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
				if !projection {
					return nil, nil
				}
				_, err := f.s.cfg.CrewMailbox.Send(ctx, p)
				return nil, err
			}))
			if projection {
				p := f.protocol("claimed", "sent")
				crew := f.pageEntries(crewmessage.CategorySent)
				if len(crew) != 1 || p.CrewSequence != crew[0].Sequence {
					t.Fatalf("lost projected sequence: %+v", p)
				}
			} else if p := f.protocol("claimed", "failed"); p.ErrorClass != "send_failed" || p.RetryAt == nil {
				t.Fatalf("missing row must retry: %+v", p)
			}
		})
	}
}
