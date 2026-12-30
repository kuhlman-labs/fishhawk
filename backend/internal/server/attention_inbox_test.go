package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Use an actual parked amendment so the supplemental read cannot hide a
// missing parked contribution behind a correct-looking count.
func inboxParked(accountID string) *attnFixture {
	f := newAttnFixture()
	ru := f.runs.seed(attnID(1), crRepo, run.StateRunning, attnT0, "Expand scope")
	ru.AccountID = accountID
	f.runs.addStage(ru.ID, attnID(2), run.StageTypeImplement, run.StageStateRunning, attnT0)
	am := &scopeamendment.Amendment{ID: attnID(3), RunID: ru.ID, StageID: attnID(2), Status: scopeamendment.StatusPending, RequestedAt: attnT0, Reason: "Include tests"}
	f.amends.rows[am.ID] = am
	f.amends.order = append(f.amends.order, am.ID)
	return f
}

func inboxConfig(pg *crPG) Config {
	cfg := inboxParked(pg.account.String()).config()
	cfg.CaptainRequestDesk, cfg.AuditRepo = pg.desk, pg.audit
	return cfg
}

func inboxRead(ctx context.Context, s *Server, id Identity, query string, list attentionListFunc) *httptest.ResponseRecorder {
	req := withIdentity(httptest.NewRequestWithContext(ctx, http.MethodGet, "/v0/attention"+query, nil), id)
	w := httptest.NewRecorder()
	w.Code = 0 // Distinguish no write from an explicit 200.
	s.listAttention(w, req, list)
	return w
}

func inboxObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func inboxKeys(t *testing.T, v map[string]any, want string) {
	t.Helper()
	if got := strings.Join(sortedKeys(v), ","); got != want {
		t.Fatalf("keys = %s, want %s", got, want)
	}
}

func inboxMetadata(t *testing.T, w *httptest.ResponseRecorder, unavailable, cut, overflow bool, closed int) attentionResponse {
	t.Helper()
	resp := decodeAttention(t, w)
	want := map[string]any{"unavailable": unavailable, "page_cut": cut, "escalations_truncated": overflow}
	if !unavailable {
		want["closed_escalation_count"] = float64(closed)
		want["escalation_completeness_notice"] = crWantNotice
	}
	obj := inboxObject(t, w.Body.Bytes())
	inboxKeys(t, obj, "captain_inbox,degraded,items,scanned_runs,truncated")
	if !reflect.DeepEqual(obj["captain_inbox"], want) {
		t.Fatalf("inbox = %v, want %v", obj["captain_inbox"], want)
	}
	return resp
}

type inboxVisibility func(context.Context, string) (bool, error)

func (v inboxVisibility) Visible(ctx context.Context, _, _, repo string) (bool, error) {
	return v(ctx, repo)
}
func (inboxVisibility) InvalidateSubject(context.Context, string, string) error { return nil }

func TestAttention_InboxIsolation(t *testing.T) {
	t.Run("account", func(t *testing.T) {
		f := newCRPG(t, captainrequest.Limits{}, nil)
		other := *f
		other.account = f.newAccount(t)
		for _, p := range []*crPG{f, &other} {
			if id := p.raise(t, p.alice(), crRepo, p.account.String()); id != "D1" {
				t.Fatal(id)
			}
		}
		decoy, err := f.desk.Raise(t.Context(), captainrequest.RaiseParams{
			Actor: captainrequest.Actor{Subject: "github:alice", Kind: audit.ActorUser},
			Input: &captainrequest.RaiseInput{Repository: crRepo, Kind: captainrequest.KindDecision, Question: "NULL tenant", Options: []captainrequest.Option{{Label: "Yes", Recommended: true}, {Label: "No"}}},
		})
		if err != nil || decoy.Request.ID().String() != "D1" {
			t.Fatalf("decoy: %v %v", decoy, err)
		}
		for _, acct := range []string{f.account.String(), other.account.String(), ""} {
			id := f.session("github:alice")
			id.AccountID = acct
			want := acct
			if acct == "" {
				want = "NULL tenant"
			}
			w := getAttention(t, f.srv, id, "")
			items := inboxMetadata(t, w, false, false, false, 0).Items
			if len(items) != 1 || items[0].ID != "captain_request:D1" || items[0].Context.CaptainRequest.(map[string]any)["question"] != want {
				t.Fatalf("account %q got %s", acct, w.Body)
			}
		}
	})
	for _, hidden := range []string{"requests", "open", "history"} {
		t.Run("visibility/"+hidden, func(t *testing.T) {
			limits := captainrequest.DefaultLimits()
			limits.ListScanMax, limits.EscalationListMax = 1, 1
			f := newCRPGWithNow(t, limits, newFakeRepoVisibility(map[string]bool{crRepo: true}), func() time.Time { return crInstant })
			f.srv.cfg.AccountRoles = fakeAccountRoles{role: account.RoleMember}
			f.raise(t, f.alice(), crRepo, "Visible?")
			read := func() string {
				t.Helper()
				w := getAttention(t, f.srv, f.session("github:alice"), "?limit=1")
				resp := inboxMetadata(t, w, false, false, false, 0)
				if len(resp.Items) != 1 || resp.Items[0].Repo != crRepo || !strings.Contains(w.Body.String(), "Visible?") {
					t.Fatal(w.Body)
				}
				return w.Body.String()
			}
			before := read()
			for i := range 2 {
				switch hidden {
				case "requests":
					f.raise(t, f.alice(), crHidden, fmt.Sprintf("Denied %d?", i))
				case "open":
					f.crRoot(t, crewmessage.Anchor{Repository: crHidden}, crInstant)
				case "history":
					old := crInstant.Add(-10 * 24 * time.Hour)
					f.crRule(t, "", f.crRoot(t, crewmessage.Anchor{Repository: crHidden}, old), "expired", old)
				}
			}
			if after := read(); after != before {
				t.Fatalf("denied %s changed page: %s", hidden, after)
			}
		})
	}
	t.Run("fault", func(t *testing.T) {
		f := newCRPG(t, captainrequest.Limits{}, nil)
		f.raise(t, f.alice(), crHidden, "Private?")
		cfg := inboxConfig(f)
		cfg.RepoVisibility = inboxVisibility(func(_ context.Context, repo string) (bool, error) {
			if repo == crHidden {
				return false, errors.New("private lookup fault")
			}
			return true, nil
		})
		var logs bytes.Buffer
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		w := getAttention(t, New(cfg), f.session("github:alice"), "")
		inboxCheckFault(t, w, logs.String(), "private lookup fault")
	})
}

func TestAttention_InboxCredentials(t *testing.T) {
	t.Run("barred", func(t *testing.T) {
		f := newCRPG(t, captainrequest.Limits{}, nil)
		f.raise(t, f.alice(), crRepo, "Readable?")
		cfg := inboxConfig(f)
		cfg.APITokenRepo = apitoken.NewPostgresRepository(f.pool)
		s := New(cfg)
		parked := decodeAttention(t, getAttention(t, s, f.alice(), ""))
		if len(parked.Items) != 2 || parked.Items[0].AmendmentID != attnID(3).String() {
			t.Fatalf("positive control: %+v", parked)
		}
		parked.Items = parked.Items[:1]
		parked.CaptainInbox = nil
		before := f.crHeads(t)
		check := func(t *testing.T, w *httptest.ResponseRecorder) {
			t.Helper()
			got := decodeAttention(t, w)
			inboxKeys(t, inboxObject(t, w.Body.Bytes()), "degraded,items,scanned_runs,truncated")
			if !reflect.DeepEqual(got, parked) || !reflect.DeepEqual(before, f.crHeads(t)) {
				t.Fatalf("want read-only parked queue: %s", w.Body)
			}
		}
		for name, subject := range map[string]string{
			"run": "mcp:run:" + attnID(1).String(), "seat": runSeat(attnID(1)),
			"watch": watchseat.SubjectPrefix + crRepo, "dispatcher": hostdispatcher.SubjectPrefix + "host-1",
		} {
			t.Run(name, func(t *testing.T) {
				var calls atomic.Int32
				w := inboxRead(t.Context(), s, f.bearer(subject, "read:audit"), "", func(ctx context.Context, p captainrequest.ListParams) (captainrequest.ListResult, error) {
					calls.Add(1)
					return f.desk.List(ctx, p)
				})
				if calls.Load() != 0 {
					t.Errorf("barred %s made %d Desk calls", name, calls.Load())
				}
				check(t, w)
			})
		}
		tok, err := cfg.APITokenRepo.IssueForAccount(t.Context(), runSeat(attnID(1)), []string{"read:audit"}, f.account.String())
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/v0/attention", nil)
		req.Header.Set("Authorization", "Bearer "+tok.PlainText)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		check(t, w)
	})
	t.Run("envelope", func(t *testing.T) {
		f := newCRPG(t, captainrequest.Limits{}, nil)
		for _, body := range []string{
			strings.Replace(crDecision(crRepo, crProbeQuestion), "Ship it", crProbeOption, 1),
			crJSON(t, map[string]string{"kind": "action", "repository": crRepo, "step": crProbeStep, "command": crProbeCommand}),
		} {
			if w := f.do(t, "raise", "", "", body, f.alice(), nil); w.Code != 201 {
				t.Fatal(w.Body)
			}
		}
		for name, id := range map[string]Identity{
			"session": f.session("github:alice"), "bearer": f.alice(), "operator": f.bearer(operatorAgentSubject, "read:audit"),
		} {
			t.Run(name, func(t *testing.T) {
				w := getAttention(t, f.srv, id, "")
				got := inboxMetadata(t, w, false, false, false, 0)
				if len(got.Items) != 2 {
					t.Fatal(w.Body)
				}
				if id.SessionID == "" && crAssertEnveloped(t, id.Subject, w.Body.Bytes()) == 0 {
					t.Fatal("missing envelope probes")
				}
				for i, it := range got.Items {
					key := []string{"D1", "A1"}[i]
					ref := crRepo + " " + key
					if it.Title != "Captain request "+key || it.ID != "captain_request:"+key || it.Repo != crRepo || it.Since == nil {
						t.Fatal(it)
					}
					body := it.Context.CaptainRequest.(map[string]any)
					if id.SessionID != "" {
						if body["reference"] != ref || (i == 0 && (body["question"] != crProbeQuestion || body["options"].([]any)[0].(map[string]any)["label"] != crProbeOption)) ||
							(i == 1 && (body["step"] != crProbeStep || body["command"] != crProbeCommand)) {
							t.Fatal(body)
						}
						continue
					}
					outer := inboxObject(t, w.Body.Bytes())["items"].([]any)[i].(map[string]any)
					inboxKeys(t, outer, "context,id,kind,priority,repo,since,title")
					inboxKeys(t, body, "open_blocks,request")
					view := body["request"].(map[string]any)
					inboxKeys(t, view, "id,kind,raised_at,reference,rendered,repository,state")
					if view["reference"] != ref || view["repository"] != crRepo || view["id"] != key {
						t.Fatal(view)
					}
					for _, k := range []string{"markdown", "text"} {
						form := view["rendered"].(map[string]any)[k].(string)
						crInboxWithoutFraming(t, k, form)
						form = strings.ReplaceAll(form, `\-`, "-")
						if !strings.Contains(form, "\nCaptain request · "+ref+"\n"+crEnvBegin+"\n") ||
							!strings.Contains(form, []string{crProbeQuestion, crProbeStep}[i]) || !strings.Contains(form, []string{crProbeOption, crProbeCommand}[i]) {
							t.Fatal(form)
						}
					}
				}
			})
		}
	})
	t.Run("malformed", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", CaptainRequestDesk: captainrequest.NewDesk(nil, captainrequest.Options{})})
		req := &captainrequest.Request{Raised: captainrequest.NewRaisedPayload(captainrequest.ID{Kind: captainrequest.KindDecision, Number: 7}, &captainrequest.RaiseInput{
			Kind: captainrequest.KindDecision, Repository: "bad " + crProbeTopic, Question: crProbeQuestion,
		}), State: captainrequest.StateOpen, RaisedAt: crInstant}
		it := s.attentionInboxItem(attnReader(""), captainrequest.Listed{Request: req}, crInstant)
		if crAssertEnveloped(t, "bad repo", []byte(crJSON(t, it))) == 0 || it.Repo != "" || it.Title != "Captain request D7" {
			t.Fatal(it)
		}
	})
}

func TestAttention_InboxReference(t *testing.T) {
	f := newCRPGWithNow(t, captainrequest.Limits{}, nil, func() time.Time { return crInstant })
	anchors := []crewmessage.Anchor{{RunID: f.crSeedOpenRun(t)}, {Repository: crRepo}, {IssueRef: crRepo + "#12"}}
	var seqs []int64
	for i, a := range anchors {
		msg := crEscalation(a)
		msg.Payload.Summary += fmt.Sprint(i)
		msg.Payload.RecommendedDefault += fmt.Sprint(i)
		msg.Payload.Tradeoffs += fmt.Sprint(i)
		seq := f.crAppend(t, a.RunID, crewmessage.CategorySent, crInstant.Add(-1500*time.Millisecond), map[string]any{"message": msg})
		f.crAppend(t, a.RunID, crewmessage.CategoryDisposed, crInstant, map[string]any{"disposition": "expired", "sent_sequence": seq, "thread_root_sequence": seq, "reason": fmt.Sprintf("CREW-REASON%d", i)})
		seqs = append(seqs, seq)
	}
	w := getAttention(t, f.srv, f.session("github:alice"), "")
	inboxMetadata(t, w, false, false, false, 0)
	rows := inboxObject(t, w.Body.Bytes())["items"].([]any)
	if len(rows) != 3 || strings.Contains(w.Body.String(), "CREW-") {
		t.Fatal(w.Body)
	}
	for i, row := range rows {
		outer := row.(map[string]any)
		inboxKeys(t, outer, "context,id,kind,priority,repo,title")
		ctx := outer["context"].(map[string]any)
		inboxKeys(t, ctx, "crew_escalation")
		ref := ctx["crew_escalation"].(map[string]any)
		inboxKeys(t, ref, "age_seconds,anchor,sender_role,sent_sequence")
		if outer["repo"] != "" || outer["id"] != fmt.Sprintf("crew_escalation:%d", seqs[i]) || outer["title"] != fmt.Sprintf("Crew escalation %d", seqs[i]) ||
			ref["sent_sequence"] != float64(seqs[i]) || ref["age_seconds"] != float64(1) || ref["sender_role"] != "planner" ||
			!reflect.DeepEqual(ref["anchor"], inboxObject(t, []byte(crJSON(t, anchors[i])))) {
			t.Fatal(row)
		}
	}
}

func inboxCheckLog(t *testing.T, logs, code, cause string) {
	t.Helper()
	found := 0
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if !strings.Contains(line, cause) {
			continue
		}
		row := inboxObject(t, []byte(line))
		if row["level"] != "ERROR" || row["code"] != code || !strings.Contains(fmt.Sprint(row["error"]), cause) {
			t.Fatalf("wrong fault log: %s", line)
		}
		found++
	}
	if found != 1 {
		t.Fatalf("want one %q cause, got %s", cause, logs)
	}
}

func inboxCheckFault(t *testing.T, w *httptest.ResponseRecorder, logs, cause string) {
	t.Helper()
	if w.Code != 503 || crCode(t, w) != "service_unavailable" {
		t.Fatalf("visibility: want 503 service_unavailable, got %d %s", w.Code, w.Body)
	}
	obj := inboxObject(t, w.Body.Bytes())
	inboxKeys(t, obj, "error")
	info := obj["error"].(map[string]any)
	inboxKeys(t, info, "code,message")
	if info["message"] != "could not resolve repository visibility; retry shortly" {
		t.Fatal(w.Body)
	}
	inboxCheckLog(t, logs, "service_unavailable", cause)
}

func inboxUnavailable(t *testing.T, w *httptest.ResponseRecorder, parked attentionResponse) {
	t.Helper()
	got := inboxMetadata(t, w, true, false, false, 0)
	got.CaptainInbox = nil
	if !reflect.DeepEqual(got, parked) {
		t.Fatalf("parked response changed: %s", w.Body)
	}
}

func TestAttention_InboxFailure(t *testing.T) {
	cfg := inboxParked("").config()
	id := attnReader("")
	base := getAttention(t, New(cfg), id, "")
	parked := decodeAttention(t, base)
	t.Run("nil Desk", func(t *testing.T) {
		inboxKeys(t, inboxObject(t, base.Body.Bytes()), "degraded,items,scanned_runs,truncated")
		if len(parked.Items) != 1 || parked.Items[0].AmendmentID != attnID(3).String() || strings.Contains(base.Body.String(), "captain_request") || strings.Contains(base.Body.String(), "crew_escalation") {
			t.Fatal(base.Body)
		}
	})
	t.Run("scan overflow", func(t *testing.T) {
		limits := captainrequest.DefaultLimits()
		limits.ListScanMax = 1
		f := newCRPG(t, limits, nil)
		for _, q := range []string{"Secret one?", "Secret two?"} {
			f.raise(t, f.alice(), crRepo, q)
		}
		var logs bytes.Buffer
		c := inboxConfig(f)
		c.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		w := getAttention(t, New(c), f.alice(), "")
		inboxUnavailable(t, w, parked)
		inboxCheckLog(t, logs.String(), captainrequest.CodeListTooBroad, captainrequest.ErrListTooBroad.Error())
		if strings.Contains(w.Body.String(), "Secret") || strings.Contains(w.Body.String(), captainrequest.CodeListTooBroad) {
			t.Fatal(w.Body)
		}
	})
	for _, mode := range []string{"store", "expiry", "panic"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				c := cfg
				c.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				cause := "private database stack trace"
				if mode == "expiry" {
					cause = "250ms deadline exceeded"
				}
				w := inboxRead(t.Context(), New(c), id, "", func(ctx context.Context, _ captainrequest.ListParams) (captainrequest.ListResult, error) {
					if mode == "panic" {
						panic(cause)
					}
					if mode == "expiry" {
						<-ctx.Done()
						return captainrequest.ListResult{}, ctx.Err()
					}
					return captainrequest.ListResult{ClosedEscalationCount: 7, EscalationsTruncated: true}, errors.New(cause)
				})
				inboxUnavailable(t, w, parked)
				inboxCheckLog(t, logs.String(), "service_unavailable", cause)
				for _, bad := range []string{cause, "stack", "diagnostic", "error", "deadline", "private"} {
					if strings.Contains(w.Body.String(), bad) {
						t.Fatal(w.Body)
					}
				}
			})
		})
	}
}

func TestAttention_InboxDeadline(t *testing.T) {
	for _, mode := range []string{"stalled", "lookup", "parent", "independent"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				cfg := inboxParked("").config()
				cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				id := Identity{Subject: "github:alice", SessionID: "s"}
				parked := decodeAttention(t, getAttention(t, New(cfg), id, "?limit=500"))
				if len(parked.Items) != 1 || parked.Items[0].AmendmentID != attnID(3).String() {
					t.Fatal(parked)
				}
				cfg.RepoVisibility = inboxVisibility(func(ctx context.Context, repo string) (bool, error) {
					if repo == crRepo {
						return true, nil
					}
					if mode == "independent" {
						return false, fmt.Errorf("upstream timeout: %w", context.DeadlineExceeded)
					}
					<-ctx.Done()
					return false, fmt.Errorf("mirror deadline: %w", ctx.Err())
				})
				wait := time.Second
				if mode == "parent" {
					wait = 50 * time.Millisecond
				}
				parent, cancel := context.WithTimeout(t.Context(), wait)
				defer cancel()
				release, finished := make(chan struct{}), make(chan struct{})
				child := make(chan context.Context, 1)
				var lookupErr error
				var lookupTime time.Duration
				start := time.Now()
				w := inboxRead(parent, New(cfg), id, "?limit=500", func(ctx context.Context, p captainrequest.ListParams) (captainrequest.ListResult, error) {
					defer close(finished)
					child <- ctx
					if mode == "lookup" {
						began := time.Now()
						_, lookupErr = p.Visible(ctx, crHidden)
						lookupTime = time.Since(began)
						return captainrequest.ListResult{}, lookupErr
					}
					if mode == "independent" {
						_, _ = p.Visible(ctx, crHidden)
					}
					<-release // ignore cancellation, including during cleanup
					return captainrequest.ListResult{Items: []captainrequest.Listed{{Escalation: &captainrequest.Escalation{SentSequence: 77}}}, ClosedEscalationCount: 42}, nil
				})
				elapsed := time.Since(start)
				body := w.Body.String()
				close(release)
				<-finished
				synctest.Wait()
				if w.Body.String() != body || (<-child).Err() == nil {
					t.Fatal("late result changed response or child still live")
				}
				if mode == "lookup" && (lookupTime != 250*time.Millisecond || !errors.Is(lookupErr, context.DeadlineExceeded) || !strings.Contains(lookupErr.Error(), "mirror deadline")) {
					t.Fatalf("visibility lookup after %s: %v", lookupTime, lookupErr)
				}
				if mode == "parent" {
					if elapsed != wait || parent.Err() == nil || w.Code != 0 || len(w.Header()) != 0 || w.Body.Len() != 0 || logs.Len() != 0 {
						t.Fatalf("parent cancellation after %s: status=%d headers=%v %s %s", elapsed, w.Code, w.Header(), w.Body, &logs)
					}
					return
				}
				if parent.Err() != nil {
					t.Fatal("probe expired")
				}
				if mode == "independent" {
					if elapsed != 0 {
						t.Fatalf("visibility fault took %s", elapsed)
					}
					inboxCheckFault(t, w, logs.String(), "upstream timeout")
					return
				}
				if elapsed != 250*time.Millisecond {
					t.Fatalf("supplemental wait = %s, want 250ms", elapsed)
				}
				inboxUnavailable(t, w, parked)
				inboxCheckLog(t, logs.String(), "service_unavailable", "250ms deadline exceeded")
			})
		})
	}
}

func TestAttention_InboxGaps(t *testing.T) {
	limits := captainrequest.DefaultLimits()
	limits.EscalationListMax = 1
	f := newCRPGWithNow(t, limits, nil, func() time.Time { return crInstant })
	cfg := inboxConfig(f)
	s := New(cfg)
	check := func(t *testing.T, w *httptest.ResponseRecorder, n int, unavailable, cut, overflow bool) {
		t.Helper()
		got := inboxMetadata(t, w, unavailable, cut, overflow, 0)
		if got.ScannedRuns != 1 || got.Truncated || got.Degraded == nil || len(got.Degraded) != 0 || len(got.Items) != n || got.Items[0].AmendmentID != attnID(3).String() {
			t.Fatalf("parked completeness or count changed: scanned=%d truncated=%t degraded=%v rows=%d", got.ScannedRuns, got.Truncated, got.Degraded, len(got.Items))
		}
		if n == 2 && got.Items[1].ID != "captain_request:D1" {
			t.Fatalf("first Desk row = %s, want captain_request:D1", got.Items[1].ID)
		}
	}
	check(t, getAttention(t, s, f.alice(), "?limit=1"), 1, false, false, false)
	f.raise(t, f.alice(), crRepo, "Ready?")
	f.crRoot(t, crewmessage.Anchor{Repository: crRepo}, crInstant)
	t.Run("unavailable", func(t *testing.T) {
		w := inboxRead(t.Context(), s, f.alice(), "", func(context.Context, captainrequest.ListParams) (captainrequest.ListResult, error) {
			return captainrequest.ListResult{}, errors.New("offline")
		})
		check(t, w, 1, true, false, false)
	})
	for _, n := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("slots%d", n-1), func(t *testing.T) {
			check(t, getAttention(t, s, f.alice(), fmt.Sprintf("?limit=%d", n)), n, false, n < 3, false)
		})
	}
	t.Run("degraded", func(t *testing.T) {
		c := cfg
		c.ConcernRepo = nil
		got := inboxMetadata(t, getAttention(t, New(c), f.alice(), ""), false, false, false, 0)
		if got.Truncated || !attnHasDegraded(got, "concern_store_unconfigured", "") || len(got.Items) != 3 {
			t.Fatal(got)
		}
	})
	t.Run("overflow", func(t *testing.T) {
		f.crRoot(t, crewmessage.Anchor{Repository: crRepo}, crInstant)
		check(t, getAttention(t, s, f.alice(), "?limit=500"), 3, false, false, true)
	})
	t.Run("parked", func(t *testing.T) {
		park := inboxParked(f.account.String())
		c := park.config()
		c.CaptainRequestDesk = f.desk
		park.seedPlanGateRun(attnID(5), attnID(6), crRepo, run.StatePending, attnT0).AccountID = f.account.String()
		got := inboxMetadata(t, getAttention(t, New(c), f.alice(), "?limit=1"), false, true, true, 0)
		if !got.Truncated || got.ScannedRuns != 2 || len(got.Items) != 1 || got.Items[0].Kind != "plan_gate" {
			t.Fatal(got)
		}
		c.ConcernRepo = nil
		got = inboxMetadata(t, getAttention(t, New(c), f.alice(), ""), false, false, true, 0)
		if got.Truncated || !attnHasDegraded(got, "concern_store_unconfigured", "") {
			t.Fatal(got)
		}
		for i := range attentionRunScanLimit {
			park.runs.seed(attnID(100+i), crRepo, run.StateRunning, attnT0, "").AccountID = f.account.String()
		}
		got = inboxMetadata(t, getAttention(t, New(c), f.alice(), ""), false, false, true, 0)
		if !got.Truncated || got.ScannedRuns != attentionRunScanLimit || !attnHasDegraded(got, "concern_store_unconfigured", "") {
			t.Fatal(got)
		}
	})
}

func TestAttention_InboxOrder(t *testing.T) {
	now := crInstant
	limits := captainrequest.DefaultLimits()
	limits.Cap = 20
	f := newCRPGWithNow(t, limits, nil, func() time.Time { return now })
	repo := crewmessage.Anchor{Repository: crRepo}
	live, done := f.crSeedOpenRun(t), f.crRun(t, crRepo, "succeeded")
	// D2 and D10 tie each other and two roots. Sequence and ID are
	// numeric. The following issue root has the same whole-second age.
	for i := 1; i <= 10; i++ {
		id := f.raise(t, f.alice(), crRepo, fmt.Sprintf("Question %d?", i))
		if i != 2 && i != 10 {
			if w := f.do(t, "withdraw", id, "repository="+crRepo, crCloseBody, f.alice(), nil); w.Code != 200 {
				t.Fatal(w.Body)
			}
		}
	}
	tie := f.crRoot(t, repo, now)
	other := f.crRoot(t, repo, now)
	issue := f.crRoot(t, crewmessage.Anchor{IssueRef: crRepo + "#7"}, now.Add(100*time.Millisecond))
	f.crRule(t, "", issue, "expired", now.Add(125*time.Millisecond))
	now = now.Add(200 * time.Millisecond)
	f.raise(t, f.alice(), crRepo, "Later?")
	now = now.Add(100 * time.Millisecond)
	body := crJSON(t, map[string]any{"repository": crRepo, "kind": "decision", "question": "Block?", "options": []captainrequest.Option{{Label: "Yes", Recommended: true}, {Label: "No"}}, "blocks": []map[string]string{{"kind": "run", "ref": live}}})
	if w := f.do(t, "raise", "", "", body, f.alice(), nil); w.Code != 201 {
		t.Fatal(w.Body)
	}
	running := f.crRoot(t, crewmessage.Anchor{RunID: live}, now.Add(time.Second))
	f.crRule(t, live, running, "expired", now.Add(1500*time.Millisecond))
	f.crRule(t, done, f.crRoot(t, crewmessage.Anchor{RunID: done}, now), "expired", now)
	old := now.Add(-10 * 24 * time.Hour)
	f.crRule(t, "", f.crRoot(t, repo, old), "expired", old)
	for _, word := range []string{"accepted", "rejected"} {
		f.crRule(t, "", f.crRoot(t, repo, now), word, now)
	}
	for _, a := range []crewmessage.Anchor{{DecisionRecordID: "DR-1"}, {IssueRef: "issue:7"}} {
		f.crRoot(t, a, now)
	}
	now = crInstant.Add(2500 * time.Millisecond)
	before := f.crHeads(t)
	id := f.session("github:alice")
	page := crCheckPage(t, f.do(t, "list", "", "", "", id, nil), 2, false)
	var calls atomic.Int32
	w := inboxRead(t.Context(), New(inboxConfig(f)), id, "", func(ctx context.Context, p captainrequest.ListParams) (captainrequest.ListResult, error) {
		calls.Add(1)
		return f.desk.List(ctx, p)
	})
	got := inboxMetadata(t, w, false, false, false, 2)
	want := []string{"D12", crRef(running), "D2", "D10", crRef(tie), crRef(other), crRef(issue), "D11"}
	if calls.Load() != 1 || len(got.Items) != len(want)+1 || len(page.Items) != len(want) || page.Next != "" || got.Items[0].Kind != "scope_amendment" {
		t.Fatalf("calls=%d list=%d: %s", calls.Load(), len(page.Items), w.Body)
	}
	for i, it := range got.Items[1:] {
		raw := page.Items[i]
		ctx := inboxObject(t, []byte(crJSON(t, it.Context)))
		if crItemID(t, raw) != want[i] || !reflect.DeepEqual(ctx[it.Kind], inboxObject(t, raw)) {
			t.Fatalf("tail[%d] = %v, want %s matching %s", i, ctx, want[i], raw)
		}
	}
	if !reflect.DeepEqual(before, f.crHeads(t)) {
		t.Fatal("reads changed chain heads or projections")
	}
}

// One observation, with no elapsed-time assertion. Include both open and
// closed history in the same tenant and use the real Desk over Postgres.
func TestAttention_InboxHistory(t *testing.T) {
	f := newCRPGWithNow(t, captainrequest.Limits{}, nil, func() time.Time { return crInstant })
	for i := range 8 {
		repo := fmt.Sprintf("org/project-%d", i)
		f.raise(t, f.alice(), repo, "Deploy?")
		for j := range 24 {
			at := crInstant.Add(-time.Duration(j+1) * 24 * time.Hour)
			seq := f.crRoot(t, crewmessage.Anchor{Repository: repo}, at)
			if j%2 == 1 {
				f.crRule(t, "", seq, "expired", at)
			}
		}
	}
	n := f.total(t)
	start := time.Now()
	page, err := f.desk.List(t.Context(), captainrequest.ListParams{Account: &f.account, Visible: func(context.Context, string) (bool, error) { return true, nil }})
	t.Logf("Desk.List over 8 repositories and %d audit entries took %s (%d open rows, %d historical roots)", n, time.Since(start), len(page.Items), page.ClosedEscalationCount)
	if err != nil || n != 296 || len(page.Items) != 128 || page.ClosedEscalationCount != 72 {
		t.Fatalf("history count: %v", err)
	}
}
