package captain

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// HistoryReader is the single account-scoped read needed from audit.Repository.
type HistoryReader interface {
	ListGlobalByAccount(context.Context, *uuid.UUID) ([]*audit.Entry, error)
}

// HistoryHead identifies the terminal run-less row at a snapshot instant.
type HistoryHead struct {
	AccountID uuid.UUID
	Snapshot  time.Time
	Sequence  int64
	EntryHash string
}

// HistoryPin is supplied by the independent snapshot provider. AuthenticatedHead
// returns an in-memory value only when the provider authenticated the entire
// cut independently of the candidate and the rows being checked (#6366).
type HistoryPin interface {
	AuthenticatedHead() (HistoryHead, bool)
}

// History holds one checked ADR-057 prefix. Keep the rows private so the
// snapshot can reuse it across acts without exposing mutable audit data.
type History struct {
	head    HistoryHead
	entries []audit.Entry
}

// Head returns the checked cut by value.
func (h History) Head() HistoryHead { return h.head }

var (
	// ErrHistoryPin means the independent cut cannot authorize this read.
	ErrHistoryPin = errors.New("captain: invalid history pin")
	// ErrHistoryUnavailable covers failed and cancelled reads.
	ErrHistoryUnavailable = errors.New("captain: history unavailable")
	// ErrHistoryChain means the rows do not establish the pinned prefix.
	ErrHistoryChain = errors.New("captain: invalid history chain")

	historyHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func historyHead(accountID *uuid.UUID, snapshot time.Time, pin HistoryPin) (HistoryHead, bool) {
	if accountID == nil || snapshot.IsZero() || pin == nil {
		return HistoryHead{}, false
	}
	account := *accountID
	head, ok := pin.AuthenticatedHead()
	return head, ok && account != uuid.Nil && head.AccountID == account && head.Snapshot.Equal(snapshot) &&
		head.Sequence > 0 && historyHash.MatchString(head.EntryHash)
}

// LoadHistory reads once per selected workspace during snapshot assembly.
// The caller must establish ownership first. Never derive the pin from this
// read or fall back to the untenanted partition.
func LoadHistory(ctx context.Context, reader HistoryReader, accountID *uuid.UUID, snapshot time.Time, pin HistoryPin) (*History, error) {
	head, ok := historyHead(accountID, snapshot, pin)
	if !ok {
		return nil, ErrHistoryPin
	}
	if reader == nil || ctx.Err() != nil {
		return nil, ErrHistoryUnavailable
	}
	account := head.AccountID
	rows, err := reader.ListGlobalByAccount(ctx, &account)
	if err != nil || ctx.Err() != nil {
		return nil, ErrHistoryUnavailable
	}
	return verifyPrefix(head, rows)
}

// VerifyHistory checks a captured partition offline under the same pin
// requirements as LoadHistory. It establishes chain integrity only.
func VerifyHistory(accountID *uuid.UUID, snapshot time.Time, pin HistoryPin, rows []*audit.Entry) (*History, error) {
	head, ok := historyHead(accountID, snapshot, pin)
	if !ok {
		return nil, ErrHistoryPin
	}
	return verifyPrefix(head, rows)
}

func verifyPrefix(head HistoryHead, rows []*audit.Entry) (*History, error) {
	h := &History{head: head}
	var previousSequence int64
	var previousHash string
	var reachedHead bool
	for _, row := range rows {
		if row == nil {
			return nil, ErrHistoryChain
		}
		e := *row
		e.AccountID = historyCopy(e.AccountID)
		e.PrevHash = historyCopy(e.PrevHash)
		// Account and sequence are outside HashInputs. Sequence is
		// table-wide, so other chains can leave gaps in this partition.
		if e.RunID != nil || e.AccountID == nil || *e.AccountID != head.AccountID {
			return nil, ErrHistoryChain
		}
		if !follows(previousSequence, previousHash, &e) {
			return nil, ErrHistoryChain
		}
		previousSequence, previousHash = e.Sequence, e.EntryHash
		// A later append must still be in the same ordered, linked
		// suffix. Its contents are outside the authenticated snapshot.
		if reachedHead {
			continue
		}
		e.StageID = historyCopy(e.StageID)
		e.ActorKind = historyCopy(e.ActorKind)
		e.ActorSubject = historyCopy(e.ActorSubject)
		e.Payload = bytes.Clone(e.Payload)
		// Hashing normalizes JSON. Require one value with unique names
		// throughout the same bytes we retain for replay.
		if !jsontext.Value(e.Payload).IsValid() {
			return nil, ErrHistoryChain
		}
		hash, err := audit.ComputeEntryHash(audit.HashInputs{
			RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp,
			Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject,
			Payload: e.Payload, PrevHash: e.PrevHash,
		})
		if err != nil || hash != e.EntryHash {
			return nil, ErrHistoryChain
		}
		h.entries = append(h.entries, e)
		reachedHead = e.Sequence == head.Sequence
	}
	if !reachedHead || h.entries[len(h.entries)-1].EntryHash != head.EntryHash {
		return nil, ErrHistoryChain
	}
	return h, nil
}

func follows(previousSequence int64, previousHash string, e *audit.Entry) bool {
	if e.Sequence <= previousSequence {
		return false
	}
	if previousSequence == 0 {
		return e.PrevHash == nil
	}
	return e.PrevHash != nil && *e.PrevHash == previousHash
}

func historyCopy[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}
