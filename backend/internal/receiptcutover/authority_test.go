package receiptcutover

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The ledger lives outside every clone. A new instance gets only the
// filename. No in-memory lock, history or grant survives a restart.
type testLedger struct {
	Authorized map[uuid.UUID]testAuthorization
	Consumed   map[uuid.UUID]reservation
	Last       map[string]uuid.UUID
	Aborted    map[uuid.UUID]bool
}

type testAuthorization struct {
	Attempt attempt
	After   uuid.UUID // proof of terminal abort must precede authorization
}

type testAuthority struct {
	path                  string
	claims, grants, reads atomic.Int32
	// Inject faults into the reply, including a lost acknowledgment
	// after persistence. These hooks never alter the stored record.
	reply func(*reservation) error
}

func newAuthority(t *testing.T, a attempt) *testAuthority {
	t.Helper()
	auth := &testAuthority{path: filepath.Join(t.TempDir(), "ledger")}
	f, err := os.Create(auth.path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := gob.NewEncoder(f).Encode(testLedger{
		Authorized: map[uuid.UUID]testAuthorization{a.ObservationID: {Attempt: a}},
		Consumed:   map[uuid.UUID]reservation{}, Last: map[string]uuid.UUID{a.Service: uuid.Nil}, Aborted: map[uuid.UUID]bool{},
	}); err != nil {
		t.Fatal(err)
	}
	return auth
}

// Serialize competing instances on the open file. A missing or unreadable
// ledger never creates a fresh history. Sync before acknowledging any edit.
func (a *testAuthority) ledger(edit func(*testLedger) error) (testLedger, error) {
	var state testLedger
	f, err := os.OpenFile(a.path, os.O_RDWR, 0)
	if err != nil {
		return state, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return state, err
	}
	if err := gob.NewDecoder(f).Decode(&state); err != nil || edit == nil {
		return state, err
	}
	if err := edit(&state); err != nil {
		return state, err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return state, err
	}
	if err := f.Truncate(0); err != nil {
		return state, err
	}
	if err := gob.NewEncoder(f).Encode(state); err != nil {
		return state, err
	}
	return state, f.Sync()
}

func cleanHistory(service string) history {
	return history{Service: service, Complete: true, NeverActivated: true, NoBindings: true,
		NoObservation: true, NoUnresolvedPredecessor: true, AdministrativeControl: true}
}

const testIssuer = "deployment-operator"
const testObserver = "release-observer"

func (a *testAuthority) Claim(_ context.Context, want attempt) (reservation, error) {
	a.claims.Add(1)
	id := want.ObservationID
	state, err := a.ledger(func(s *testLedger) error {
		allowed, ok := s.Authorized[id]
		if !ok || allowed.Attempt != want {
			return errors.New("no matching authorization")
		}
		if _, used := s.Consumed[id]; used {
			return errors.New("already consumed")
		}
		prior, known := s.Last[want.Service]
		if !known {
			return errors.New("missing service history")
		}
		if prior != uuid.Nil {
			if _, found := s.Consumed[prior]; !found || !s.Aborted[prior] || allowed.After != prior {
				return errors.New("missing terminal abort and fresh authorization")
			}
		}
		s.Consumed[id] = reservation{Attempt: want, Issuer: testIssuer, Observer: testObserver,
			Consumed: true, Unresolved: true, SoleSubmitter: true, History: cleanHistory(want.Service)}
		s.Last[want.Service] = id
		return nil
	})
	if err != nil {
		return reservation{}, err
	}
	a.grants.Add(1)
	return a.respond(state.Consumed[id])
}

func (a *testAuthority) respond(r reservation) (reservation, error) {
	var err error
	if a.reply != nil {
		err = a.reply(&r)
	}
	return r, err
}

func (a *testAuthority) Recheck(_ context.Context, want attempt) (reservation, error) {
	a.reads.Add(1)
	s, err := a.ledger(nil)
	if err != nil {
		return reservation{}, err
	}
	r, ok := s.Consumed[want.ObservationID]
	if !ok || s.Last[want.Service] != want.ObservationID || s.Aborted[want.ObservationID] {
		return reservation{}, errors.New("missing live reservation")
	}
	return a.respond(r)
}

func (a *testAuthority) edit(t *testing.T, change func(*testLedger)) {
	t.Helper()
	if _, err := a.ledger(func(s *testLedger) error {
		change(s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type testOwner struct {
	mu          sync.Mutex
	reader      *pgx.Conn
	history     history
	historyErr  error
	afterVerify func()
}

func (o *testOwner) History(context.Context, string) (history, error) {
	return o.history, o.historyErr
}

// The trusted fixture connection identifies the deployment independently.
// Check the live backend on that cluster, even for two same-label clones.
func (o *testOwner) VerifyService(ctx context.Context, service string, actual sessionIdentity) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	peer := o.reader.PgConn().Conn().RemoteAddr()
	if service != o.history.Service || actual.Network != peer.Network() || actual.Peer != peer.String() ||
		actual.Database != o.reader.Config().Database || actual.SessionUser != o.reader.Config().User ||
		actual.CurrentUser != actual.SessionUser {
		return errors.New("wrong deployment")
	}
	var match bool
	err := o.reader.QueryRow(ctx, `SELECT count(*)=1 FROM pg_catalog.pg_stat_activity
		WHERE pid=$1 AND backend_start=$2 AND datname=current_database() AND usename=session_user`,
		int32(actual.PID), actual.BackendStart).Scan(&match)
	if err != nil || !match {
		return errors.New("unverified backend")
	}
	if o.afterVerify != nil {
		o.afterVerify()
	}
	return nil
}

type evidenceDefect struct {
	name, problem string
	apply         func(*claimFixture)
}

func replyDefect(name, problem string, change func(*reservation)) evidenceDefect {
	return evidenceDefect{name, problem, func(f *claimFixture) {
		f.auth.reply = func(r *reservation) error { change(r); return nil }
	}}
}

func evidenceDefects() []evidenceDefect {
	const issuer = "invalid issuer or designated observer"
	const consumed = "unconfirmed exclusive consumption"
	cases := []evidenceDefect{
		replyDefect("issuer", issuer, func(r *reservation) { r.Issuer = "other" }),
		replyDefect("observer", issuer, func(r *reservation) { r.Observer = "" }),
		replyDefect("consumption", consumed, func(r *reservation) { r.Consumed = false }),
		replyDefect("unresolved", consumed, func(r *reservation) { r.Unresolved = false }),
		replyDefect("sole-submitter", consumed, func(r *reservation) { r.SoleSubmitter = false }),
		{"owner/unavailable", "insufficient owner history", func(f *claimFixture) { f.owner.historyErr = errors.New("private owner detail") }},
	}
	for _, tc := range []struct {
		name   string
		change func(*history)
	}{
		{"service", func(h *history) { h.Service = "another" }},
		{"incomplete", func(h *history) { h.Complete = false }},
		{"activated", func(h *history) { h.NeverActivated = false }},
		{"bindings", func(h *history) { h.NoBindings = false }},
		{"observation", func(h *history) { h.NoObservation = false }},
		{"predecessor", func(h *history) { h.NoUnresolvedPredecessor = false }},
		{"administrative-control", func(h *history) { h.AdministrativeControl = false }},
	} {
		cases = append(cases,
			replyDefect("authority/"+tc.name, "insufficient authority history", func(r *reservation) { tc.change(&r.History) }),
			evidenceDefect{"owner/" + tc.name, "insufficient owner history", func(f *claimFixture) { tc.change(&f.owner.history) }})
	}
	return cases
}

func (f *claimFixture) reopen() {
	f.auth = &testAuthority{path: f.auth.path}
	f.proof.Authority = f.auth
}

func (f *claimFixture) changeID(id uuid.UUID) {
	f.want.ObservationID = id
	f.input.ObservationID = id.String()
}

func fixtureSession(ctx context.Context, c *pgx.Conn) (sessionIdentity, error) {
	peer := c.PgConn().Conn().RemoteAddr()
	s := sessionIdentity{Network: peer.Network(), Peer: peer.String(), PID: c.PgConn().PID()}
	err := c.QueryRow(ctx, `SELECT current_database(),session_user,current_user,backend_start
		FROM pg_catalog.pg_stat_activity WHERE pid=pg_backend_pid()`).Scan(
		&s.Database, &s.SessionUser, &s.CurrentUser, &s.BackendStart)
	return s, err
}

func checkRecheck(t *testing.T, db *fixture, f *claimFixture, claim claimedAttempt, session sessionIdentity, problem string) {
	t.Helper()
	saved, err := os.ReadFile(f.auth.path)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, db)
	var mutations int
	err = claim.recheck(t.Context(), session)
	if err == nil {
		// Witness the first permitted write with a rollback-only probe.
		execSQL(t, db.writer, "BEGIN")
		mutations = value[int](t, db.writer, `WITH changed AS (
			UPDATE public.receipt_expiry_progress SET cursor_id=cursor_id RETURNING 1)
			SELECT count(*) FROM changed`)
		execSQL(t, db.writer, "ROLLBACK")
	}
	if (problem != "" && (err == nil || err.Error() != problem || mutations != 0)) || (problem == "" && (err != nil || mutations != 1)) {
		t.Fatalf("recheck want %q, got %v, reached mutation=%d", problem, err, mutations)
	}
	after, err := os.ReadFile(f.auth.path)
	if err != nil || !bytes.Equal(saved, after) || f.auth.claims.Load() != 1 || f.auth.reads.Load() != 1 {
		t.Fatalf("recheck must only read, claims=%d reads=%d err=%v", f.auth.claims.Load(), f.auth.reads.Load(), err)
	}
	before.requireChanges(t, snapshot(t, db))
}

func TestCutoverSingleUse(t *testing.T) {
	db := newFixture(t)
	_, tip := migrationSource(t)
	before := snapshot(t, db)
	for _, table := range []string{"receipt_cutover_observation", "operator_action_receipts", "run_terminal_clocks"} {
		if !before.empty(table) {
			t.Fatalf("expected physically empty %s", table)
		}
	}
	for name, omit := range map[string]func(*trust){
		"authority": func(p *trust) { p.Authority = nil },
		"owner":     func(p *trust) { p.Owner = nil },
		"issuer":    func(p *trust) { p.Issuer = " " },
	} {
		t.Run("absent/"+name, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			omit(&f.proof)
			f.check(t, db, "missing cutover trust", 0)
		})
	}
	for _, tc := range evidenceDefects() {
		t.Run("claim/"+tc.name, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			tc.apply(f)
			f.check(t, db, tc.problem, 1)
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		for _, phase := range []string{"before", "during"} {
			t.Run(phase, func(t *testing.T) {
				f := newClaimFixture(t, db, tip)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var want int32
				if phase == "before" {
					cancel()
				} else {
					want = 1
					f.auth.reply = func(*reservation) error { cancel(); return nil }
				}
				var calls submissionRecorder
				_, err := calls.submit(ctx, f, db.dsn)
				if !errors.Is(err, context.Canceled) || f.auth.claims.Load() != want || calls.connects.Load() != 0 || calls.dials.Load() != 0 {
					t.Fatalf("cancelled claim got %v claims=%d connects=%d dials=%d", err, f.auth.claims.Load(), calls.connects.Load(), calls.dials.Load())
				}
			})
		}
	})
	t.Run("cancelled/verification", func(t *testing.T) {
		f := newClaimFixture(t, db, tip)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.owner.afterVerify = cancel
		var calls submissionRecorder
		_, err := calls.submit(ctx, f, db.dsn)
		if !errors.Is(err, context.Canceled) || calls.dials.Load() != 1 || calls.submissions.Load() != 0 {
			t.Fatalf("cancelled verification got %v dials=%d submissions=%d", err, calls.dials.Load(), calls.submissions.Load())
		}
	})
	t.Run("race", func(t *testing.T) {
		f := newClaimFixture(t, db, tip)
		other := *f
		other.reopen()
		start := make(chan struct{})
		results := make(chan error, 2)
		var calls submissionRecorder
		for _, client := range []*claimFixture{f, &other} {
			go func() {
				<-start
				_, err := calls.submit(t.Context(), client, db.dsn)
				results <- err
			}()
		}
		close(start)
		a, b := <-results, <-results
		if b == nil {
			a, b = b, a
		}
		if a != nil || b == nil || b.Error() != "authority claim failed" ||
			f.auth.claims.Load() != 1 || other.auth.claims.Load() != 1 || f.auth.grants.Load()+other.auth.grants.Load() != 1 ||
			calls.dials.Load() != 1 || calls.submissions.Load() != 1 {
			t.Fatalf("race results=%v,%v claims=%d,%d grants=%d dials=%d submissions=%d", a, b, f.auth.claims.Load(), other.auth.claims.Load(),
				f.auth.grants.Load()+other.auth.grants.Load(), calls.dials.Load(), calls.submissions.Load())
		}
	})
	t.Run("failed-consumption", func(t *testing.T) {
		f := newClaimFixture(t, db, tip)
		f.want.Total++
		f.input.Total = f.want.Total.String()
		f.check(t, db, "authority claim failed", 1)
		if f.auth.grants.Load() != 0 {
			t.Fatal("granted different authorized limits")
		}
	})
	t.Run("lost-ledger", func(t *testing.T) {
		f := newClaimFixture(t, db, tip)
		f.check(t, db, "", 1)
		if err := os.Remove(f.auth.path); err != nil {
			t.Fatal(err)
		}
		f.reopen()
		f.check(t, db, "authority claim failed", 1)
	})
	t.Run("uncertain-consumption", func(t *testing.T) {
		f := newClaimFixture(t, db, tip)
		f.auth.reply = func(*reservation) error { return errors.New("private authority detail") }
		f.check(t, db, "authority claim failed", 1)
		if f.auth.grants.Load() != 1 {
			t.Fatal("missing durable grant before lost reply")
		}
		f.reopen()
		f.check(t, db, "authority claim failed", 1)
		f.changeID(uuid.New())
		f.authorize(t)
		f.reopen()
		f.check(t, db, "authority claim failed", 1)
	})
	for _, state := range []string{"unknown-reply", "committed", "lost-record", "lost-service"} {
		t.Run(state, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			f.check(t, db, "", 1)
			id := f.want.ObservationID
			// Model only external knowledge here. Transport faults and
			// actual committed installations require the complete driver.
			f.auth.edit(t, func(s *testLedger) {
				switch state {
				case "committed":
					r := s.Consumed[id]
					r.Unresolved = false
					s.Consumed[id] = r
				case "lost-record":
					delete(s.Consumed, id)
				case "lost-service":
					delete(s.Last, f.want.Service)
				}
			})
			f.reopen()
			f.check(t, db, "authority claim failed", 1)
			f.changeID(uuid.New())
			f.authorize(t)
			f.reopen()
			f.check(t, db, "authority claim failed", 1)
		})
	}
	for _, lost := range []string{"abort-proof", "consumed-record"} {
		t.Run("lost-after-authorization/"+lost, func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			old := f.want.ObservationID
			f.check(t, db, "", 1)
			f.auth.edit(t, func(s *testLedger) { s.Aborted[old] = true })
			f.changeID(uuid.New())
			f.authorize(t)
			f.auth.edit(t, func(s *testLedger) {
				if lost == "abort-proof" {
					delete(s.Aborted, old)
				} else {
					delete(s.Consumed, old)
				}
			})
			f.reopen()
			f.check(t, db, "authority claim failed", 1)
		})
	}
	t.Run("restart", func(t *testing.T) {
		restored := newFixture(t)
		f := newClaimFixture(t, db, tip)
		old := f.want.ObservationID
		f.check(t, db, "", 1)
		// Neither a rollback nor an empty restored clone is external proof.
		f.reopen()
		f.check(t, db, "authority claim failed", 1)
		f.reopen()
		f.owner.reader = restored.reader
		f.check(t, restored, "authority claim failed", 1)
		premature := uuid.New()
		f.changeID(premature)
		f.authorize(t)
		f.reopen()
		f.check(t, restored, "authority claim failed", 1)
		// Only the independent authority supplies terminal abort proof.
		f.auth.edit(t, func(s *testLedger) { s.Aborted[old] = true })
		f.changeID(old)
		f.authorize(t) // even a new authorization cannot reuse this ID
		f.reopen()
		f.check(t, restored, "authority claim failed", 1)
		f.changeID(premature)
		f.reopen()
		f.check(t, restored, "authority claim failed", 1)
		fresh := uuid.New()
		f.changeID(fresh)
		f.reopen()
		f.check(t, restored, "authority claim failed", 1)
		f.authorize(t)
		f.reopen()
		f.check(t, restored, "", 1)
		s, err := f.auth.ledger(nil)
		if err != nil || len(s.Consumed) != 2 || !s.Aborted[old] || !s.Consumed[old].Consumed || s.Last[f.want.Service] != fresh {
			t.Fatalf("lost consumed history across restart: %v", err)
		}
	})
	t.Run("recheck", func(t *testing.T) {
		session, err := fixtureSession(t.Context(), db.writer)
		if err != nil {
			t.Fatal(err)
		}
		cases := append(evidenceDefects(),
			replyDefect("replaced-observer", "invalid issuer or designated observer", func(r *reservation) { r.Observer = "replacement" }),
			evidenceDefect{"lost-service", "authority recheck failed", func(f *claimFixture) {
				f.auth.edit(t, func(s *testLedger) { delete(s.Last, f.want.Service) })
			}},
			evidenceDefect{"lost-record", "authority recheck failed", func(f *claimFixture) {
				f.auth.edit(t, func(s *testLedger) { delete(s.Consumed, f.want.ObservationID) })
			}},
			evidenceDefect{"aborted", "authority recheck failed", func(f *claimFixture) {
				f.auth.edit(t, func(s *testLedger) { s.Aborted[f.want.ObservationID] = true })
			}},
			evidenceDefect{"unknown", "authority recheck failed", func(f *claimFixture) {
				f.auth.reply = func(*reservation) error { return errors.New("private read detail") }
			}},
		)
		for _, tc := range tupleDefects() {
			cases = append(cases, replyDefect("tuple/"+tc.name, "authorized attempt mismatch", func(r *reservation) { tc.mismatch(&r.Attempt) }))
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newClaimFixture(t, db, tip)
				c, err := claimAttempt(t.Context(), f.input, f.src, f.proof)
				if err != nil {
					t.Fatal(err)
				}
				tc.apply(f)
				checkRecheck(t, db, f, c, session, tc.problem)
			})
		}
		for name, change := range map[string]func(*sessionIdentity){
			"network":  func(s *sessionIdentity) { s.Network += "x" },
			"peer":     func(s *sessionIdentity) { s.Peer += "x" },
			"database": func(s *sessionIdentity) { s.Database += "x" },
			"login":    func(s *sessionIdentity) { s.SessionUser += "x" },
			"role":     func(s *sessionIdentity) { s.CurrentUser += "x" },
			"pid":      func(s *sessionIdentity) { s.PID = 0 },
			"start":    func(s *sessionIdentity) { s.BackendStart = time.Time{} },
		} {
			t.Run("session/"+name, func(t *testing.T) {
				f := newClaimFixture(t, db, tip)
				c, err := claimAttempt(t.Context(), f.input, f.src, f.proof)
				if err != nil {
					t.Fatal(err)
				}
				actual := session
				change(&actual)
				checkRecheck(t, db, f, c, actual, "unverified database service")
			})
		}
		t.Run("pinned", func(t *testing.T) {
			f := newClaimFixture(t, db, tip)
			c, err := claimAttempt(t.Context(), f.input, f.src, f.proof)
			if err != nil {
				t.Fatal(err)
			}
			f.input = attemptInput{}
			f.src = releaseSource{}
			f.proof = trust{}
			if c.attempt != f.want {
				t.Fatal("claim followed changed inputs")
			}
			if err := c.verifyService(t.Context(), session); err != nil {
				t.Fatal(err)
			}
			checkRecheck(t, db, f, c, session, "")
		})
	})
	before.requireChanges(t, snapshot(t, db))
}
