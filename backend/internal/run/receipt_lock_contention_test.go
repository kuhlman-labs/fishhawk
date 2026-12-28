package run

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type receiptPeer struct {
	pool  *pgxpool.Pool
	trace *receiptTrace
}

func receiptPeers(t *testing.T) (receiptPeer, receiptPeer, *pgx.Conn) {
	url := pgtest.NewURL(t)
	peer := func() receiptPeer {
		tr := &receiptTrace{}
		return receiptPeer{receiptPool(t, url, 4, tr), tr}
	}
	return peer(), peer(), receiptObserver(t, url)
}

func TestReceiptLockContention(t *testing.T) {
	left, right, observer := receiptPeers(t)
	start, recoverReq := receiptRequest(ReceiptStart), receiptRequest(ReceiptRecover)
	otherStart, otherRecover := start, recoverReq
	otherStart.AccountID = uuid.MustParse("11111111-2222-3333-8444-555555555555")
	otherRecover.AccountID = otherStart.AccountID
	crossRepo := receiptRequest(ReceiptRetry)
	crossRepo.Repo = "acme/other"
	local, otherLocal := recoverReq, crossRepo
	local.Local, local.AccountID = true, uuid.Nil
	otherLocal.Local, otherLocal.AccountID = true, uuid.Nil
	for _, tc := range []struct {
		name string
		a, b ReceiptLockRequest
		busy int // index of the first contested pair
	}{
		{"starts", start, otherStart, 0},
		{"start-recovery", start, otherRecover, 0},
		{"recoveries", recoverReq, otherRecover, 0},
		{"account", recoverReq, crossRepo, 1},
		{"local", local, otherLocal, 1},
		{"continuation", receiptRequest(ReceiptContinuation), crossRepo, 1},
		{"expiry", receiptRequest(ReceiptExpiry), crossRepo, 1},
	} {
		t.Run(tc.name+"/forward", func(t *testing.T) {
			raceReceiptWriters(t, observer, left, right, tc.a, tc.b, tc.busy, false)
		})
		t.Run(tc.name+"/reverse", func(t *testing.T) {
			raceReceiptWriters(t, observer, right, left, tc.b, tc.a, tc.busy, false)
		})
	}
}

func TestReceiptLockIndependence(t *testing.T) {
	left, right, observer := receiptPeers(t)
	req := receiptRequest(ReceiptRecover)
	otherKey, otherRepo, local := req, req, req
	otherKey.Key = "build-42"
	otherRepo.Repo = "acme/other"
	otherCaller := otherRepo
	otherCaller.AccountID = uuid.MustParse("11111111-2222-3333-8444-555555555555")
	local.AccountID, local.Local = uuid.Nil, true
	otherStart := otherRepo
	otherStart.Kind = ReceiptStart
	for _, tc := range []struct {
		name string
		a, b ReceiptLockRequest
	}{
		{"different-keys", req, otherKey},
		{"different-repos-and-accounts", req, otherCaller},
		{"local-and-named", local, otherRepo},
		{"starts", receiptRequest(ReceiptStart), otherStart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raceReceiptWriters(t, observer, left, right, tc.a, tc.b, -1, false)
		})
	}
}

func receiptConstantDigest([]byte) [sha256.Size]byte {
	return [sha256.Size]byte{1, 2, 3, 4, 5, 6, 7}
}

// A negative busy index requires overlap. Forced collisions use the private
// digest seam and write the original bindings on the two real transactions.
func raceReceiptWriters(t *testing.T, observer *pgx.Conn, holder, contender receiptPeer, first, second ReceiptLockRequest, busy int, collision bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(12*time.Second))
	defer cancel()
	digest := sha256.Sum256
	if collision {
		digest = receiptConstantDigest
	}
	write := func(work context.Context, locked ReceiptLockedTx, req ReceiptLockRequest) error {
		if !collision {
			return work.Err()
		}
		if err := postgres.SetTenant(work, locked.Tx(), req.AccountID.String()); err != nil {
			return err
		}
		_, err := CreateRunTx(work, locked.Tx(), CreateRunParams{
			Repo: req.Repo, WorkflowID: "change", WorkflowSHA: "abc", TriggerSource: TriggerCLI, IdempotencyKey: &req.Key,
		})
		return err
	}
	prepare := func(req ReceiptLockRequest, effect func(context.Context, ReceiptLockedTx) error) preparedReceiptLocks {
		p, err := prepareReceiptLocks(req, effect, digest)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	run := func(peer receiptPeer, req ReceiptLockRequest, p preparedReceiptLocks) error {
		if collision {
			return executeReceiptLocks(ctx, peer.pool, pglock.BudgetFor(peer.pool), p)
		}
		return WithReceiptLocks(ctx, peer.pool, req, p.effect)
	}
	parked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unpark := sync.OnceFunc(func() { close(release) })
	var active atomic.Bool
	var expired bool
	var holderCalls, contenderCalls, rollbacks int
	var overlap bool
	h := prepare(first, func(work context.Context, locked ReceiptLockedTx) error {
		holderCalls++
		active.Store(true)
		defer func() {
			active.Store(false)
			expired = errors.Is(work.Err(), context.DeadlineExceeded)
		}()
		if holderCalls == 1 {
			close(parked)
			select {
			case <-release:
			case <-work.Done():
				return work.Err()
			}
		}
		return write(work, locked, first)
	})
	c := prepare(second, func(work context.Context, locked ReceiptLockedTx) error {
		contenderCalls++
		overlap = overlap || active.Load()
		unpark()
		return write(work, locked, second)
	})
	if busy >= 0 && (len(c.pairs) <= busy || !slices.Contains(h.pairs, c.pairs[busy])) {
		t.Fatalf("missing expected shared pair at %d in %v vs %v", busy, h.pairs, c.pairs)
	}
	_, hBefore := holder.trace.snapshot()
	_, cBefore := contender.trace.snapshot()
	contender.trace.end = func(q receiptQuery) {
		if q.sql == "rollback" {
			unpark() // Also release immediately on unexpected contention.
			rollbacks++
		}
	}
	defer func() { contender.trace.end = nil }()
	var holderErr error
	go func() {
		defer close(done)
		holderErr = run(holder, first, h)
	}()
	join := func() {
		select {
		case <-done:
		case <-time.After(timescale.D(6 * time.Second)):
			t.Fatal("holder did not finish cleanup")
		}
	}
	defer func() {
		unpark()
		cancel()
		join()
	}()
	select {
	case <-parked:
	case <-done:
		t.Fatalf("holder exited before parking: %v", holderErr)
	case <-ctx.Done():
		t.Fatal("holder failed to park")
	}
	// A successful trace alone doesn't tell us the boolean result. Check
	// the holder's actual locks before starting the contender.
	checkReceiptFree(t, observer, h.pairs, false)
	err := run(contender, second, c)
	unpark()
	join()
	if expired {
		t.Fatal("fixture timing fault: parked holder exceeded pglock's 3s limit")
	}
	_, hAll := holder.trace.snapshot()
	_, cAll := contender.trace.snapshot()
	hq, cq := hAll[len(hBefore):], cAll[len(cBefore):]
	if holderErr != nil || err != nil || holderCalls != 1 || contenderCalls != 1 {
		t.Errorf("holder/contender effects %d/%d errors %v/%v", holderCalls, contenderCalls, holderErr, err)
	}
	if busy < 0 {
		if !overlap || rollbacks != 0 {
			t.Errorf("independent effects overlapped=%t, unexpected busy rollbacks=%d", overlap, rollbacks)
		}
	} else {
		if overlap || rollbacks == 0 {
			t.Errorf("conflicting effects overlapped=%t, rollbacks=%d", overlap, rollbacks)
		}
		checkReceiptMiss(t, cq, c.pairs[:busy+1])
	}
	for _, qs := range [][]receiptQuery{hq, cq} {
		commits := 0
		for _, q := range qs {
			if !q.done || q.err != nil {
				t.Errorf("unsuccessful query %+v", q)
			}
			if q.sql == "commit" {
				commits++
			}
		}
		if commits != 1 {
			t.Errorf("commits=%d, want one: %v", commits, qs)
		}
	}
	checkReceiptFree(t, observer, h.pairs, true)
	checkReceiptFree(t, observer, c.pairs, true)
}

func receiptProbeMatches(q receiptQuery, p receiptLockPair) bool {
	return q.sql == receiptProbeSQL && slices.Equal(q.args, []any{p.hi, p.lo})
}

func checkReceiptMiss(t *testing.T, qs []receiptQuery, probes []receiptLockPair) {
	t.Helper()
	n := 3 + len(probes)
	if len(qs) < n || qs[0].sql != "begin isolation level read committed" ||
		!strings.HasPrefix(qs[1].sql, "SET LOCAL ") || qs[n-1].sql != "rollback" {
		t.Errorf("want BEGIN, setup, probes %v and rollback, got %v", probes, qs)
		return
	}
	for i, p := range probes {
		if !receiptProbeMatches(qs[2+i], p) {
			t.Errorf("probe %d = %v, want %v", i, qs[2+i], p)
		}
	}
	for _, q := range qs[:n] {
		if !q.done || q.err != nil || q.pid != qs[0].pid {
			t.Errorf("want clean miss on PID %d, got %+v", qs[0].pid, q)
		}
	}
}

func blockReceiptPair(t *testing.T, c *pgx.Conn, p receiptLockPair) func() {
	t.Helper()
	tx, err := c.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timescale.D(5*time.Second))
		defer cancel()
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("release blocker: %v", err)
		}
	})
	t.Cleanup(release)
	var held bool
	if err := tx.QueryRow(t.Context(), receiptProbeSQL, p.hi, p.lo).Scan(&held); err != nil || !held {
		t.Fatalf("block %v: held %t err %v", p, held, err)
	}
	return release
}

func TestReceiptLockRetry(t *testing.T) {
	url := pgtest.NewURL(t)
	blocker, rival := receiptObserver(t, url), receiptObserver(t, url)
	r, a := receiptLockPair{1379532565, 1976958324}, receiptLockPair{1104557186, 1745548860}
	pairs := []receiptLockPair{r, a}
	for i, name := range []string{"R", "A"} {
		t.Run(name, func(t *testing.T) {
			tr := &receiptTrace{}
			pool := receiptPool(t, url, 4, tr)
			n, before := tr.snapshot()
			release := blockReceiptPair(t, blocker, pairs[i])
			repos, calls := 0, 0
			tr.start = func(ctx context.Context, q receiptQuery) context.Context {
				if receiptProbeMatches(q, a) && repos == 1 {
					checkReceiptFree(t, rival, pairs[:1], false)
				}
				if !receiptProbeMatches(q, r) {
					return ctx
				}
				repos++
				if repos == 2 {
					// Gate the second R even if the implementation forgot
					// to roll back. No query has been sent for it yet.
					defer release()
					_, all := tr.snapshot()
					qs := all[len(before):]
					checkReceiptMiss(t, qs, pairs[:i+1])
					if len(qs) != 7+i || qs[4+i].sql != "begin isolation level read committed" || !qs[4+i].done || qs[4+i].err != nil {
						t.Errorf("second R lacks fresh BEGIN after rollback: %v", qs)
					}
					checkReceiptFree(t, rival, pairs[i:i+1], false)
					if i == 1 {
						checkReceiptFree(t, rival, pairs[:1], true)
					}
				}
				return ctx
			}
			err := WithReceiptLocks(t.Context(), pool, receiptRequest(ReceiptRecover), func(ctx context.Context, l ReceiptLockedTx) error {
				calls++
				_, all := tr.snapshot()
				qs := all[len(before):]
				if repos != 2 || len(qs) != 8+i {
					t.Errorf("effect before ordered retry: %v", qs)
				} else {
					checkReceiptEntry(t, ctx, l, qs[4+i:], pairs)
				}
				return nil
			})
			release()
			after, qs := tr.snapshot()
			if len(qs) == len(before) {
				t.Fatalf("retry produced no SQL: %v", err)
			}
			last := qs[len(qs)-1]
			if err != nil || calls != 1 || repos != 2 || after-n != 2 || last.sql != "commit" || !last.done || last.err != nil {
				t.Errorf("retry err %v effects %d R probes %d checkouts %d trace %v", err, calls, repos, after-n, qs[len(before):])
			}
			checkReceiptFree(t, rival, pairs, true)
		})
	}
}

func TestReceiptLockCollision(t *testing.T) {
	left, right, observer := receiptPeers(t)
	t.Run("distinct-bindings", func(t *testing.T) {
		first, second := receiptRequest(ReceiptStart), receiptRequest(ReceiptStart)
		second.Key = "build-42"
		raceReceiptWriters(t, observer, left, right, first, second, 0, true)
		var previous uuid.UUID
		for _, req := range []ReceiptLockRequest{first, second} {
			var id uuid.UUID
			err := observer.QueryRow(t.Context(), "SELECT id FROM runs WHERE repo=$1 AND idempotency_key=$2", req.Repo, req.Key).Scan(&id)
			if err != nil || id == uuid.Nil || id == previous {
				t.Errorf("binding %q: want distinct persisted ID, got %s err %v", req.Key, id, err)
			}
			previous = id
		}
	})
	for _, name := range []string{"named", "local"} {
		t.Run(name, func(t *testing.T) {
			req := receiptRequest(ReceiptRecover)
			caller := receiptLockPair{0x41010203, 0x04050607}
			if name == "local" {
				req.Local, req.AccountID = true, uuid.Nil
				caller.hi = 0x4c010203
			}
			want := []receiptLockPair{{0x52010203, 0x04050607}, caller}
			n, before := left.trace.snapshot()
			calls := 0
			p, err := prepareReceiptLocks(req, func(ctx context.Context, l ReceiptLockedTx) error {
				calls++
				_, all := left.trace.snapshot()
				checkReceiptEntry(t, ctx, l, all[len(before):], want)
				for _, pair := range want {
					if ok, err := tryReceiptLock(ctx, l.Tx(), pair); err != nil || !ok {
						t.Errorf("reentrant probe %v: got %t err %v", pair, ok, err)
					}
				}
				checkReceiptFree(t, observer, want, false)
				return nil
			}, receiptConstantDigest)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.pairs, want) {
				t.Errorf("forced digest pairs %v, want distinct tagged pairs %v", p.pairs, want)
			}
			err = executeReceiptLocks(t.Context(), left.pool, pglock.BudgetFor(left.pool), p)
			after, _ := left.trace.snapshot()
			if err != nil || calls != 1 || after-n != 1 {
				t.Errorf("err %v effects %d attempts %d", err, calls, after-n)
			}
			checkReceiptFree(t, observer, want, true)
		})
	}
}
