package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The watch crew-message lane's no-database suite (ADR-151 D2/D7, E116.4 /
// #5713). Each test injects a watch identity and its seat, and drives the
// handler over a crewmessage.Mailbox built on countingCrewDB: a DBTX that
// counts every call and fails each one. A refusal that fires records nothing
// (zero calls); a refusal that fails to fire reaches Mailbox.Send, whose
// pgx.BeginFunc calls Begin and fails, so the test sees a non-refusal status
// AND a non-zero call count. Every fixture makes EVERY OTHER watch check pass,
// so only the named control refuses.

// countingCrewDB is a crewmessage.DBTX that records Begin/Exec/Query/QueryRow
// calls and fails each one.
type countingCrewDB struct {
	mu    sync.Mutex
	calls int
}

var errCountingCrewDB = errors.New("countingCrewDB: no database")

func (d *countingCrewDB) hit() {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
}

func (d *countingCrewDB) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *countingCrewDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	d.hit()
	return pgconn.CommandTag{}, errCountingCrewDB
}

func (d *countingCrewDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	d.hit()
	return nil, errCountingCrewDB
}

func (d *countingCrewDB) QueryRow(context.Context, string, ...any) pgx.Row {
	d.hit()
	return countingCrewRow{}
}

func (d *countingCrewDB) Begin(context.Context) (pgx.Tx, error) {
	d.hit()
	return nil, errCountingCrewDB
}

type countingCrewRow struct{}

func (countingCrewRow) Scan(...any) error { return errCountingCrewDB }

// runReadErrRepo fails GetRun for one run id with a transport error.
type runReadErrRepo struct {
	*orchestratorRepo
	failID uuid.UUID
}

func (r runReadErrRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if id == r.failID {
		return nil, errors.New("simulated run read failure")
	}
	return r.orchestratorRepo.GetRun(ctx, id)
}

type watchCrewFixture struct {
	s    *Server
	db   *countingCrewDB
	aud  *foAuditFake
	seat watchseat.Seat
	// inSeat is a run of the seat's repository and account; otherRepo is a
	// run of another repository in the seat's account; otherAcct is a run of
	// the seat's repository in another account; unreadable fails its read.
	inSeat, otherRepo, otherAcct, unreadable *run.Run
}

func newWatchCrewFixture(t *testing.T) *watchCrewFixture {
	t.Helper()
	acct := uuid.NewString()
	rr := newOrchestratorRepo()
	seed := func(repo, account string) *run.Run {
		rn := rr.seedRun()
		rn.Repo, rn.AccountID = repo, account
		return rn
	}
	f := &watchCrewFixture{db: &countingCrewDB{}, aud: &foAuditFake{},
		seat: watchseat.Seat{ID: "seat-1", AccountID: acct, Repository: watchTestRepo, Generation: 1}}
	f.inSeat = seed(watchTestRepo, acct)
	f.otherRepo = seed("other/repo", acct)
	f.otherAcct = seed(watchTestRepo, uuid.NewString())
	f.unreadable = seed(watchTestRepo, acct)
	f.s = New(Config{
		Addr:        "127.0.0.1:0",
		RunRepo:     runReadErrRepo{orchestratorRepo: rr, failID: f.unreadable.ID},
		AuditRepo:   f.aud,
		CrewMailbox: crewmessage.NewMailbox(f.db, 0),
	})
	return f
}

var watchCrewScopes = []string{"read:runs", "read:audit", scopeWriteMessages}

// as injects a watch identity bound to the fixture's seat (seat=true) or to
// none, with scopes.
func (f *watchCrewFixture) as(withSeat bool, scopes ...string) func(*http.Request) *http.Request {
	return func(r *http.Request) *http.Request {
		id := Identity{Subject: watchseat.SubjectPrefix + watchTestRepo, TokenID: "tok-watch",
			Scopes: scopes, AccountID: f.seat.AccountID}
		ctx := context.WithValue(r.Context(), ctxKeyIdentity, id)
		if withSeat {
			seat := f.seat
			ctx = withWatchSeat(ctx, &seat)
		}
		return r.WithContext(ctx)
	}
}

func (f *watchCrewFixture) send(t *testing.T, body string, decorate func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	return crewCall(t, f.s.handleSendCrewMessage, http.MethodPost, "/v0/crew-messages", "", body, decorate)
}

// requireRefusedNothingRecorded asserts the status, the code, the details
// reason (when non-empty), ZERO mailbox database calls, and exactly ONE
// watch_action_refused row naming the code.
func (f *watchCrewFixture) requireRefusedNothingRecorded(t *testing.T, w *httptest.ResponseRecorder, status int, code, reason string) {
	t.Helper()
	requireCrewRefusal(t, w, status, code)
	if n := f.db.count(); n != 0 {
		t.Fatalf("mailbox database calls = %d, want 0: the refusal must fire before Mailbox.Send", n)
	}
	if reason != "" {
		var env errorEnvelope
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got, _ := env.Error.Details["reason"].(string); got != reason {
			t.Fatalf("details.reason = %q, want %q; body = %s", got, reason, w.Body.String())
		}
	}
	rows := f.aud.globalOf(auditWatchActionRefused)
	if len(rows) != 1 {
		t.Fatalf("watch_action_refused rows = %d, want exactly 1", len(rows))
	}
	var p struct {
		Code   string `json:"code"`
		SeatID string `json:"seat_id"`
	}
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatalf("decode refusal row: %v", err)
	}
	if p.Code != code || p.SeatID != f.seat.ID {
		t.Fatalf("refusal row = %+v, want code %q seat %q", p, code, f.seat.ID)
	}
}

const watchNoticePayload = `{"summary":"the merge queue has been stalled for an hour"}`

func repoAnchor(repo string) string { return `{"repository":"` + repo + `"}` }

// TestWatchCrewSend_TypeRefusedBeforeMailbox: a work_request and a consult,
// both to the captain on a run of the seat's repository, answer 403
// watch_type_not_permitted with nothing recorded. Mutating
// watchSendTypePermitted to `return true` reaches Mailbox.Send.
func TestWatchCrewSend_TypeRefusedBeforeMailbox(t *testing.T) {
	for name, doc := range map[string]func(f *watchCrewFixture) string{
		"work_request": func(f *watchCrewFixture) string { return workRequestDoc(runAnchor(f.inSeat.ID)) },
		"consult": func(f *watchCrewFixture) string {
			return crewDoc("consult", "", "captain", runAnchor(f.inSeat.ID), crewConsultPayload)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchCrewFixture(t)
			w := f.send(t, doc(f), f.as(true, watchCrewScopes...))
			f.requireRefusedNothingRecorded(t, w, http.StatusForbidden, "watch_type_not_permitted", "")
		})
	}
}

// TestWatchCrewSend_RecipientRefusedBeforeMailbox: a notice to the planner on
// an in-seat run, and an escalation to the operators on an in-seat run (N3:
// an operator message is run-anchored), answer 403
// watch_recipient_not_permitted. Mutating the notice arm's return to `return
// true` sends the planner notice.
func TestWatchCrewSend_RecipientRefusedBeforeMailbox(t *testing.T) {
	for name, doc := range map[string]func(f *watchCrewFixture) string{
		"notice_to_planner": func(f *watchCrewFixture) string {
			return crewDoc("notice", "", "planner", runAnchor(f.inSeat.ID), watchNoticePayload)
		},
		"escalation_to_operator": func(f *watchCrewFixture) string {
			return crewDoc("escalation", "", "operator", runAnchor(f.inSeat.ID), crewEscalationPayload(""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchCrewFixture(t)
			w := f.send(t, doc(f), f.as(true, watchCrewScopes...))
			f.requireRefusedNothingRecorded(t, w, http.StatusForbidden, "watch_recipient_not_permitted", "")
		})
	}
}

// TestWatchCrewSend_EscalationNeedsRepositoryAnchor: an escalation to the
// captain on an in-seat run answers 403 watch_anchor_out_of_seat
// (escalation_requires_repository_anchor). The run binding would pass that
// run, so mutating watchEscalationAnchorPermitted to `return true` reaches
// Mailbox.Send.
func TestWatchCrewSend_EscalationNeedsRepositoryAnchor(t *testing.T) {
	f := newWatchCrewFixture(t)
	w := f.send(t, crewDoc("escalation", "", "captain", runAnchor(f.inSeat.ID), crewEscalationPayload("")),
		f.as(true, watchCrewScopes...))
	f.requireRefusedNothingRecorded(t, w, http.StatusForbidden, "watch_anchor_out_of_seat", "escalation_requires_repository_anchor")
}

// TestWatchCrewSend_AnchorOutOfSeatRefused: every anchor outside the seat is
// refused with nothing recorded and ONE refusal row (N7: the 404 and 503 arms
// record explicitly, the 403 arms through writeError's hook). Mutating `if
// m.Anchor.Repository != seat.Repository {` to `if false {` sends the
// other/repo notice.
func TestWatchCrewSend_AnchorOutOfSeatRefused(t *testing.T) {
	cases := []struct {
		name   string
		doc    func(f *watchCrewFixture) string
		status int
		code   string
		reason string
	}{
		{"other_repository", func(*watchCrewFixture) string {
			return crewDoc("notice", "", "captain", repoAnchor("other/repo"), watchNoticePayload)
		}, http.StatusForbidden, "watch_anchor_out_of_seat", "repository_mismatch"},
		{"run_of_other_repository", func(f *watchCrewFixture) string {
			return crewDoc("notice", "", "captain", runAnchor(f.otherRepo.ID), watchNoticePayload)
		}, http.StatusForbidden, "watch_anchor_out_of_seat", "run_outside_repository"},
		{"run_of_other_account", func(f *watchCrewFixture) string {
			return crewDoc("notice", "", "captain", runAnchor(f.otherAcct.ID), watchNoticePayload)
		}, http.StatusNotFound, "run_not_found", ""},
		{"missing_run", func(*watchCrewFixture) string {
			return crewDoc("notice", "", "captain", runAnchor(uuid.New()), watchNoticePayload)
		}, http.StatusNotFound, "run_not_found", ""},
		{"issue_ref", func(*watchCrewFixture) string {
			return crewDoc("notice", "", "captain", `{"issue_ref":"kuhlman-labs/fishhawk#5713"}`, watchNoticePayload)
		}, http.StatusForbidden, "watch_anchor_out_of_seat", "anchor_kind_not_permitted"},
		{"decision_record_id", func(*watchCrewFixture) string {
			return crewDoc("notice", "", "captain", `{"decision_record_id":"ADR-151"}`, watchNoticePayload)
		}, http.StatusForbidden, "watch_anchor_out_of_seat", "anchor_kind_not_permitted"},
		{"unreadable_run", func(f *watchCrewFixture) string {
			return crewDoc("notice", "", "captain", runAnchor(f.unreadable.ID), watchNoticePayload)
		}, http.StatusServiceUnavailable, "watch_seat_unverifiable", "run_unreadable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchCrewFixture(t)
			w := f.send(t, tc.doc(f), f.as(true, watchCrewScopes...))
			f.requireRefusedNothingRecorded(t, w, tc.status, tc.code, tc.reason)
		})
	}
}

// TestWatchCrewSend_InSeatAnchorsReachMailbox is the positive control for the
// refusal suite: an in-seat repository notice, an in-seat run notice to the
// operators and a repository escalation to the captain all pass every watch
// check and reach Mailbox.Send (a database call, then the fake's failure).
func TestWatchCrewSend_InSeatAnchorsReachMailbox(t *testing.T) {
	for name, doc := range map[string]func(f *watchCrewFixture) string{
		"repository_notice_to_captain": func(*watchCrewFixture) string {
			return crewDoc("notice", "", "captain", repoAnchor(watchTestRepo), watchNoticePayload)
		},
		"run_notice_to_operator": func(f *watchCrewFixture) string {
			return crewDoc("notice", "", "operator", runAnchor(f.inSeat.ID), watchNoticePayload)
		},
		"repository_escalation_to_captain": func(*watchCrewFixture) string {
			return crewDoc("escalation", "", "captain", repoAnchor(watchTestRepo), crewEscalationPayload(""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchCrewFixture(t)
			w := f.send(t, doc(f), f.as(true, watchCrewScopes...))
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500 from the failing mailbox; body = %s", w.Code, w.Body.String())
			}
			if f.db.count() == 0 {
				t.Fatal("the in-seat message never reached Mailbox.Send")
			}
			if n := len(f.aud.globalOf(auditWatchActionRefused)); n != 0 {
				t.Fatalf("watch_action_refused rows = %d, want 0 for an admitted send", n)
			}
		})
	}
}

// TestWatchCrewSend_SenderRoleIsWatch: a body naming any other sender role is
// refused sender_role_not_settable, so a watch can never send as captain.
func TestWatchCrewSend_SenderRoleIsWatch(t *testing.T) {
	f := newWatchCrewFixture(t)
	w := f.send(t, crewDoc("notice", "captain", "captain", repoAnchor(watchTestRepo), watchNoticePayload),
		f.as(true, watchCrewScopes...))
	requireCrewRefusal(t, w, http.StatusBadRequest, "sender_role_not_settable")
	if n := f.db.count(); n != 0 {
		t.Fatalf("mailbox database calls = %d, want 0", n)
	}
}

// TestWatchCrewSend_ScopeAndSeatRequired: a watch identity without
// write:messages answers 403 insufficient_scope, and a watch subject with no
// seat on the context answers 401 watch_seat_invalid. Neither is recorded on
// a message chain, and each writes ONE refusal row.
func TestWatchCrewSend_ScopeAndSeatRequired(t *testing.T) {
	doc := crewDoc("notice", "", "captain", repoAnchor(watchTestRepo), watchNoticePayload)
	t.Run("no_write_messages", func(t *testing.T) {
		f := newWatchCrewFixture(t)
		w := f.send(t, doc, f.as(true, "read:runs", "read:audit"))
		f.requireRefusedNothingRecorded(t, w, http.StatusForbidden, "insufficient_scope", "")
	})
	t.Run("no_seat", func(t *testing.T) {
		f := newWatchCrewFixture(t)
		w := f.send(t, doc, f.as(false, watchCrewScopes...))
		requireCrewRefusal(t, w, http.StatusUnauthorized, "watch_seat_invalid")
		if n := f.db.count(); n != 0 {
			t.Fatalf("mailbox database calls = %d, want 0", n)
		}
		if n := len(f.aud.globalOf(auditWatchActionRefused)); n != 1 {
			t.Fatalf("watch_action_refused rows = %d, want 1", n)
		}
	})
}

// The watch must match both the repository anchor and the seat account.
// Each mismatch returns 404 crew_message_not_found and records one refusal.
// Keep the account equal when exercising the repository and scope checks.
func TestAuthorizeCrewRead_WatchBoundToRepositoryAnchor(t *testing.T) {
	runID := uuid.New()
	call := func(f *watchCrewFixture, withSeat bool, scopes []string, row crewmessage.Row) (*httptest.ResponseRecorder, bool) {
		req := f.as(withSeat, scopes...)(httptest.NewRequest(http.MethodGet, "/v0/crew-messages/1", nil))
		w := httptest.NewRecorder()
		reader, ok := f.s.resolveCrewReader(w, req, IdentityFrom(req.Context()))
		return w, ok && f.s.authorizeCrewRead(w, req, reader, row)
	}
	t.Run("own_repository", func(t *testing.T) {
		f := newWatchCrewFixture(t)
		acct := uuid.MustParse(f.seat.AccountID)
		if _, ok := call(f, true, watchCrewScopes, crewmessage.Row{SentSequence: 1, Repository: watchTestRepo, AccountID: &acct}); !ok {
			t.Fatal("the watch was refused its own repository's message")
		}
		if n := len(f.aud.globalOf(auditWatchActionRefused)); n != 0 {
			t.Fatalf("watch_action_refused rows = %d, want 0", n)
		}
	})
	for name, row := range map[string]crewmessage.Row{
		"other_repository":   {SentSequence: 1, Repository: "other/repo"},
		"run_anchored":       {SentSequence: 1, RunID: &runID},
		"issue_ref_anchored": {SentSequence: 1, IssueRef: watchTestRepo + "#1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchCrewFixture(t)
			acct := uuid.MustParse(f.seat.AccountID)
			row.AccountID = &acct
			w, ok := call(f, true, watchCrewScopes, row)
			if ok {
				t.Fatal("the watch was admitted to a row outside its repository anchor")
			}
			f.requireRefusedNothingRecorded(t, w, http.StatusNotFound, "crew_message_not_found", "")
		})
	}
	other := uuid.New()
	for name, account := range map[string]*uuid.UUID{"other_account": &other, "no_account": nil} {
		t.Run(name, func(t *testing.T) {
			f := newWatchCrewFixture(t)
			w, ok := call(f, true, watchCrewScopes, crewmessage.Row{SentSequence: 1, Repository: watchTestRepo, AccountID: account})
			if ok {
				t.Fatal("watch read a row outside its seat account")
			}
			f.requireRefusedNothingRecorded(t, w, http.StatusNotFound, "crew_message_not_found", "")
			if got := f.aud.globalOf(auditWatchActionRefused)[0].AccountID; got == nil || got.String() != f.seat.AccountID {
				t.Fatalf("refusal account = %v, want %s", got, f.seat.AccountID)
			}
		})
	}
	t.Run("no_read_audit", func(t *testing.T) {
		f := newWatchCrewFixture(t)
		acct := uuid.MustParse(f.seat.AccountID)
		w, ok := call(f, true, []string{"read:runs", scopeWriteMessages}, crewmessage.Row{SentSequence: 1, Repository: watchTestRepo, AccountID: &acct})
		if ok {
			t.Fatal("a watch identity without read:audit was admitted")
		}
		f.requireRefusedNothingRecorded(t, w, http.StatusForbidden, "insufficient_scope", "")
	})
	t.Run("no_seat", func(t *testing.T) {
		f := newWatchCrewFixture(t)
		w, ok := call(f, false, watchCrewScopes, crewmessage.Row{SentSequence: 1, Repository: watchTestRepo})
		if ok {
			t.Fatal("a watch subject without a seat was admitted")
		}
		requireCrewRefusal(t, w, http.StatusUnauthorized, "watch_seat_invalid")
		if n := len(f.aud.globalOf(auditWatchActionRefused)); n != 1 {
			t.Fatalf("watch_action_refused rows = %d, want 1", n)
		}
	})
}

// TestWatchSendPredicates pins the three predicates' truth tables.
func TestWatchSendPredicates(t *testing.T) {
	for _, mt := range []crewmessage.MessageType{crewmessage.TypeNotice, crewmessage.TypeEscalation} {
		if !watchSendTypePermitted(mt) {
			t.Errorf("watchSendTypePermitted(%s) = false", mt)
		}
	}
	for _, mt := range []crewmessage.MessageType{crewmessage.TypeWorkRequest, crewmessage.TypeConsult, crewmessage.TypeFinding} {
		if watchSendTypePermitted(mt) {
			t.Errorf("watchSendTypePermitted(%s) = true", mt)
		}
	}
	if !watchRecipientPermitted(crewmessage.TypeNotice, crewmessage.RoleOperator) ||
		!watchRecipientPermitted(crewmessage.TypeNotice, crewmessage.RoleCaptain) ||
		!watchRecipientPermitted(crewmessage.TypeEscalation, crewmessage.RoleCaptain) {
		t.Error("a permitted recipient was refused")
	}
	if watchRecipientPermitted(crewmessage.TypeEscalation, crewmessage.RoleOperator) ||
		watchRecipientPermitted(crewmessage.TypeNotice, crewmessage.RolePlanner) ||
		watchRecipientPermitted(crewmessage.TypeNotice, crewmessage.RoleWatch) {
		t.Error("a refused recipient was permitted")
	}
	if watchEscalationAnchorPermitted(&crewmessage.Message{Type: crewmessage.TypeEscalation}) {
		t.Error("a run-less, repository-less escalation was permitted")
	}
	if !watchEscalationAnchorPermitted(&crewmessage.Message{Type: crewmessage.TypeNotice}) {
		t.Error("a notice was held to the escalation anchor rule")
	}
}

func TestCrewMessageAPI_WatchListNeedsSeat(t *testing.T) {
	f := newWatchCrewFixture(t)
	w := crewCall(t, f.s.handleListCrewMessages, http.MethodGet, "/v0/crew-messages?repository="+watchTestRepo, "", "", f.as(false, "read:audit"))
	if n := f.db.count(); n != 0 {
		t.Errorf("mailbox calls = %d, want 0", n)
	}
	if n := len(f.aud.globalOf(auditWatchActionRefused)); n != 1 {
		t.Errorf("watch refusals = %d, want 1", n)
	}
	requireCrewRefusal(t, w, http.StatusUnauthorized, "watch_seat_invalid")
}
