package captain

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

type frozenPin struct {
	head          HistoryHead
	authenticated bool
}

func (p frozenPin) AuthenticatedHead() (HistoryHead, bool) {
	return p.head, p.authenticated
}

// Always offer the rows, even on a forbidden read, error or cancellation.
type recordingHistoryReader struct {
	rows   []*audit.Entry
	reads  []*uuid.UUID
	onRead func()
	err    error
}

func (r *recordingHistoryReader) ListGlobalByAccount(_ context.Context, id *uuid.UUID) ([]*audit.Entry, error) {
	if id != nil {
		id = new(*id)
	}
	r.reads = append(r.reads, id)
	if r.onRead != nil {
		r.onRead()
	}
	return r.rows, r.err
}

func (r *recordingHistoryReader) checkReads(t *testing.T, want ...*uuid.UUID) {
	t.Helper()
	if len(r.reads) != len(want) {
		t.Fatalf("partition reads = %d, want %d", len(r.reads), len(want))
	}
	if !reflect.DeepEqual(r.reads, want) {
		t.Fatalf("wrong partition: reads = %v, want %v", r.reads, want)
	}
}

// Rebuild from the edited row's own predecessor. A bad link can therefore
// have a correct content hash and fully consistent successors and pin.
func rechainHistory(t *testing.T, rows []*audit.Entry, start int) {
	t.Helper()
	for i := start; i < len(rows); i++ {
		e := rows[i]
		if i > start {
			e.PrevHash = new(rows[i-1].EntryHash)
		}
		hash, err := audit.ComputeEntryHash(audit.HashInputs{
			RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp, Category: e.Category,
			ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload, PrevHash: e.PrevHash,
		})
		if err != nil {
			t.Fatal(err)
		}
		e.EntryHash = hash
	}
}

func historyRows(t *testing.T, account uuid.UUID, at time.Time) []*audit.Entry {
	t.Helper()
	rows := []*audit.Entry{
		{Sequence: 3, Category: CategoryClaimed, Payload: json.RawMessage(`{"repo":"org/project","subject":"github:a"}`)},
		{Sequence: 8, Category: "digest_marked_read", Payload: json.RawMessage(`{"position":9007199254740993}`)},
		{Sequence: 14, Category: CategoryRelinquished, Payload: json.RawMessage(`{"repo":"org/project","subject":"github:a"}`)},
		{Sequence: 19, Category: "delegation_confirmed", Payload: json.RawMessage(`{}`)},
	}
	for i, e := range rows {
		e.AccountID = new(account)
		e.Timestamp = at.Add(time.Duration(i-len(rows)) * time.Minute)
		e.ActorKind, e.ActorSubject = new(audit.ActorUser), new("github:a")
	}
	rows[1].StageID = new(uuid.MustParse("11111111-2222-3333-4444-555555555555"))
	rechainHistory(t, rows, 0)
	return rows
}

func checkPrefix(t *testing.T, h *History, head HistoryHead, want []*audit.Entry) {
	t.Helper()
	if h == nil || h.Head() != head || len(h.entries) != len(want) {
		t.Fatalf("want %d checked entries through %+v, got %+v", len(want), head, h)
	}
	for i, row := range want {
		if !reflect.DeepEqual(h.entries[i], *row) {
			t.Errorf("checked row %d differs from independent read", i)
		}
	}
	last := h.entries[len(h.entries)-1]
	if last.Sequence != head.Sequence || last.EntryHash != head.EntryHash {
		t.Errorf("last row = (%d, %s), want (%d, %s)", last.Sequence, last.EntryHash, head.Sequence, head.EntryHash)
	}
}

func TestHistoryChain(t *testing.T) {
	account, other := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	rows := historyRows(t, account, at)
	head := HistoryHead{AccountID: account, Snapshot: at, Sequence: rows[2].Sequence, EntryHash: rows[2].EntryHash}
	pin := frozenPin{head, true}
	otherHash := strings.Repeat("a", 64)

	// Pair malformed values on the request and the pin when possible.
	for _, tc := range []struct {
		name    string
		account *uuid.UUID
		at      time.Time
		pin     HistoryPin
	}{
		{"nil-account", nil, at, pin},
		{"zero-account", new(uuid.Nil), at, frozenPin{HistoryHead{uuid.Nil, at, head.Sequence, head.EntryHash}, true}},
		{"missing-pin", &account, at, nil},
		{"unauthenticated-cut", &account, at, frozenPin{head, false}},
		{"zero-snapshot", &account, time.Time{}, frozenPin{HistoryHead{account, time.Time{}, head.Sequence, head.EntryHash}, true}},
		{"different-snapshot", &account, at.Add(time.Nanosecond), pin},
		{"wrong-head-account", &account, at, frozenPin{HistoryHead{other, at, head.Sequence, head.EntryHash}, true}},
		{"forbidden-account-read", &other, at, pin},
		{"missing-head-sequence", &account, at, frozenPin{HistoryHead{account, at, 0, head.EntryHash}, true}},
		{"missing-head-hash", &account, at, frozenPin{HistoryHead{account, at, head.Sequence, ""}, true}},
		{"malformed-head-hash", &account, at, frozenPin{HistoryHead{account, at, head.Sequence, strings.Repeat("G", 64)}, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := account
			if tc.account != nil {
				id = *tc.account
			}
			reader := &recordingHistoryReader{rows: historyRows(t, id, at)[:3]}
			got, err := LoadHistory(t.Context(), reader, tc.account, tc.at, tc.pin)
			reader.checkReads(t)
			if got != nil || err != ErrHistoryPin {
				t.Fatalf("invalid cut returned history=%t, err=%v", got != nil, err)
			}
			if offline, err := VerifyHistory(tc.account, tc.at, tc.pin, reader.rows); offline != nil || err != ErrHistoryPin {
				t.Fatalf("offline invalid cut returned history=%t, err=%v", offline != nil, err)
			}
		})
	}

	for _, name := range []string{
		"wrong-account", "nil-row-account", "nil-row", "run-row", "wrong-head-sequence", "wrong-head-hash",
		"non-nil-genesis-prev", "nil-interior-prev", "broken-link", "missing-middle", "missing-tail", "empty",
		"nonpositive-sequence", "negative-sequence", "duplicate-sequence", "decreasing-sequence",
		"duplicate-key", "trailing-value", "altered-unrelated-payload", "invalid-json", "altered-actor", "altered-actor-kind", "altered-stage",
		"altered-time", "altered-category", "altered-genesis", "altered-head",
		"ambiguous-suffix", "disconnected-suffix", "foreign-suffix", "nil-suffix",
	} {
		t.Run(name, func(t *testing.T) {
			all := historyRows(t, account, at)
			entries := all[:3]
			cut := pin
			rebuild := func(start int) {
				rechainHistory(t, entries, start)
				cut.head.EntryHash = entries[2].EntryHash
			}
			switch name {
			case "wrong-account":
				entries[1].AccountID = &other
			case "nil-row-account":
				entries[1].AccountID = nil
			case "nil-row":
				entries[1] = nil
			case "run-row":
				entries[1].RunID = new(uuid.New())
				rebuild(1)
			case "wrong-head-sequence":
				cut.head.Sequence++
			case "wrong-head-hash":
				cut.head.EntryHash = otherHash
			case "non-nil-genesis-prev":
				entries[0].PrevHash = new("")
				rebuild(0)
			case "nil-interior-prev":
				entries[1].PrevHash = nil
				rebuild(1)
			case "broken-link":
				entries[1].PrevHash = &otherHash
				rebuild(1)
			case "missing-middle":
				entries = []*audit.Entry{entries[0], entries[2]}
			case "missing-tail":
				entries = entries[:2]
			case "empty":
				entries = nil
			case "nonpositive-sequence":
				entries[0].Sequence = 0
			case "negative-sequence":
				entries[0].Sequence = -1
			case "duplicate-sequence":
				entries[1].Sequence = entries[0].Sequence
			case "decreasing-sequence":
				entries[1].Sequence = entries[0].Sequence - 1
			case "duplicate-key":
				entries[1].Payload = json.RawMessage(`{"items":[{"id":2}]}`)
				rebuild(1)
				entries[1].Payload = json.RawMessage(`{"items":[{"id":1,"\u0069d":2}]}`)
			case "trailing-value":
				entries[1].Payload = append(entries[1].Payload, ` {}`...)
			case "altered-unrelated-payload":
				entries[1].Payload = json.RawMessage(`{"position":9007199254740992}`)
			case "invalid-json":
				entries[1].Payload = json.RawMessage(`{`)
			case "altered-actor":
				entries[1].ActorSubject = new("github:b")
			case "altered-actor-kind":
				entries[1].ActorKind = new(audit.ActorAgent)
			case "altered-stage":
				entries[1].StageID = nil
			case "altered-time":
				entries[1].Timestamp = at
			case "altered-category":
				entries[1].Category = "delegation_confirmed"
			case "altered-genesis":
				entries[0].Payload = json.RawMessage(`{}`)
			case "altered-head":
				entries[2].Payload = json.RawMessage(`{}`)
			case "ambiguous-suffix":
				entries = all
				entries[3].Sequence = head.Sequence - 1
			case "disconnected-suffix":
				entries = all
				entries[3].PrevHash = &otherHash
				rechainHistory(t, entries, 3)
			case "foreign-suffix":
				entries = all
				entries[3].AccountID = &other
			case "nil-suffix":
				entries = append(entries, nil)
			}
			reader := &recordingHistoryReader{rows: entries}
			got, err := LoadHistory(t.Context(), reader, &account, at, cut)
			reader.checkReads(t, &account)
			if got != nil || err != ErrHistoryChain {
				t.Fatalf("invalid chain returned history=%t, err=%v", got != nil, err)
			}
			if offline, err := VerifyHistory(&account, at, cut, entries); offline != nil || err != ErrHistoryChain {
				t.Fatalf("offline invalid chain returned history=%t, err=%v", offline != nil, err)
			}
		})
	}

	for _, name := range []string{"read-error", "cancellation", "already-cancelled", "nil-reader"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader := &recordingHistoryReader{rows: rows[:3]}
			var source HistoryReader = reader
			switch name {
			case "read-error":
				reader.err = errors.New("private reader failure")
			case "cancellation":
				reader.onRead = cancel
			case "already-cancelled":
				cancel()
			case "nil-reader":
				source = nil
			}
			got, err := LoadHistory(ctx, source, &account, at, pin)
			if name == "already-cancelled" || name == "nil-reader" {
				reader.checkReads(t)
			} else {
				reader.checkReads(t, &account)
			}
			if got != nil || err != ErrHistoryUnavailable {
				t.Fatalf("unavailable read returned history=%t, err=%v", got != nil, err)
			}
		})
	}

	t.Run("pin-once", func(t *testing.T) {
		id, cut := account, pin
		reader := &recordingHistoryReader{rows: rows, onRead: func() {
			id, cut.head = other, HistoryHead{}
		}}
		got, err := LoadHistory(t.Context(), reader, &id, at, &cut)
		if err != nil {
			t.Fatal(err)
		}
		reader.checkReads(t, &account)
		checkPrefix(t, got, head, rows[:3])
	})

	for _, name := range []string{"gapped-sequence", "proven-suffix", "changed-suffix", "immutable-copies", "offline-replay"} {
		t.Run(name, func(t *testing.T) {
			input := historyRows(t, account, at)
			if name == "changed-suffix" {
				input[3].Payload = json.RawMessage(`{"changed":true}`)
			} else if name != "proven-suffix" {
				input = input[:3]
			}
			reader := &recordingHistoryReader{rows: input}
			id, cut := account, pin
			got, err := LoadHistory(t.Context(), reader, &id, at, &cut)
			if err != nil {
				t.Fatal(err)
			}
			checkPrefix(t, got, head, rows[:3])
			offline, err := VerifyHistory(&id, at, &cut, input)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "immutable-copies":
				id, cut.head = other, HistoryHead{}
				e := input[1]
				*e.AccountID, *e.StageID = other, uuid.Nil
				*e.ActorKind, *e.ActorSubject, *e.PrevHash = audit.ActorAgent, "changed", otherHash
				e.Payload[0] = '!'
				e.Sequence, e.EntryHash, e.Category = 0, otherHash, "changed"
				input[0] = nil
			case "offline-replay":
				reader.err = errors.New("reader disconnected")
				again, err := VerifyHistory(&id, at, &cut, input)
				if err != nil {
					t.Fatal(err)
				}
				checkPrefix(t, again, head, rows[:3])
			}
			checkPrefix(t, offline, head, rows[:3])
			checkPrefix(t, got, head, rows[:3])
			reader.checkReads(t, &account)
		})
	}
}

func TestHistoryPrefix_Postgres(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	account, other := makeAccount(t, pool), makeAccount(t, pool)
	repo := audit.NewPostgresRepository(pool)
	// Hold a separate connection across all writes. Freeze the cut from
	// committed data before the suffix exists, independently of the loader.
	observer, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Release()

	runID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs
		(id, repo, workflow_id, workflow_sha, trigger_source, state, account_id)
		VALUES ($1, 'org/project', 'feature_change', 'sha', 'cli', 'pending', $2)`, runID, account); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	appendGlobal := func(id uuid.UUID, category string) *audit.Entry {
		t.Helper()
		e, err := repo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
			AccountID: &id, Category: category, Timestamp: at.Add(-time.Minute),
			ActorKind: new(audit.ActorUser), ActorSubject: new("github:a"),
			Payload: json.RawMessage(`{"subject":"github:a","repo":"org/project"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	first := appendGlobal(account, CategoryClaimed)
	foreign := appendGlobal(other, CategoryClaimed)
	middle := appendGlobal(account, "digest_marked_read")
	runRow, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: runID, Timestamp: at, Category: "run_dispatched", Payload: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	last := appendGlobal(account, CategoryRelinquished)
	if first.Sequence >= foreign.Sequence || foreign.Sequence >= middle.Sequence ||
		middle.Sequence >= runRow.Sequence || runRow.Sequence >= last.Sequence {
		t.Fatal("expected gaps for another account and a run")
	}

	var head HistoryHead
	head.Snapshot = at
	if err := observer.QueryRow(ctx, `SELECT account_id, sequence, entry_hash FROM audit_entries
		WHERE account_id = $1 AND run_id IS NULL ORDER BY sequence DESC LIMIT 1`, account).
		Scan(&head.AccountID, &head.Sequence, &head.EntryHash); err != nil {
		t.Fatal(err)
	}
	if head.AccountID != account || head.Sequence != last.Sequence || head.EntryHash != last.EntryHash {
		t.Fatalf("unexpected committed cut %+v", head)
	}
	// Fetch by ID so the expected rows don't depend on the partition query.
	var want []*audit.Entry
	for _, written := range []*audit.Entry{first, middle, last} {
		row, err := repo.Get(ctx, written.ID)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, row)
	}
	pin := frozenPin{head, true}
	appendGlobal(other, CategoryRelinquished)
	appendGlobal(account, CategoryClaimed)
	appendGlobal(account, "delegation_confirmed")
	got, err := LoadHistory(ctx, repo, &account, at, pin)
	if err != nil {
		t.Fatal(err)
	}
	checkPrefix(t, got, head, want)
	replayed, err := VerifyHistory(&account, at, pin, want)
	if err != nil {
		t.Fatal(err)
	}
	checkPrefix(t, replayed, head, want)
}
