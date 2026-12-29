package run

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Proposed v1 two-int4 advisory lock domains. The encoding may change until
// the Captain ratifies it in an ADR, required before the first writer (#6467).
const (
	receiptRepoTag    byte = 'R' // exact repository UTF-8
	receiptAccountTag byte = 'A' // 16 UUID bytes in canonical order
	receiptLocalTag   byte = 'L' // empty scope for the single local partition
)

// A pair is only for exclusion. Use the original values for authorization,
// bindings and decisions, even when two inputs map to the same pair.
type receiptLockPair struct {
	hi, lo int32
}

// receiptLockKey hashes the ASCII prefix and NUL, tag, then scope and exact
// UTF-8 key, each framed by its unsigned 64-bit big-endian byte length.
// Production supplies sha256.Sum256. Tests can force collisions per call.
func receiptLockKey(tag byte, scope []byte, key string, digest func([]byte) [sha256.Size]byte) receiptLockPair {
	input := append([]byte("fishhawk:receipt-key:v1\x00"), tag)
	input = binary.BigEndian.AppendUint64(input, uint64(len(scope)))
	input = append(input, scope...)
	input = binary.BigEndian.AppendUint64(input, uint64(len(key)))
	input = append(input, key...)
	sum := digest(input)

	// Read tag || sum[:7] as two signed big-endian words. The external
	// tag keeps domains disjoint even when the digests are identical.
	var pair [8]byte
	pair[0] = tag
	copy(pair[1:], sum[:7])
	return receiptLockPair{
		hi: int32(binary.BigEndian.Uint32(pair[:4])),
		lo: int32(binary.BigEndian.Uint32(pair[4:])),
	}
}

var errReceiptLockProbe = errors.New("run: receipt lock probe failed")

// tryReceiptLock reports a clean miss only when PostgreSQL returns false.
// Preserve a finished work context's error without exposing driver details.
func tryReceiptLock(ctx context.Context, tx pgx.Tx, pair receiptLockPair) (bool, error) {
	const query = "SELECT pg_catalog.pg_try_advisory_xact_lock($1::integer, $2::integer)"
	var got bool
	if err := tx.QueryRow(ctx, query, pair.hi, pair.lo).Scan(&got); err != nil {
		if cause := ctx.Err(); cause != nil {
			return false, cause
		}
		return false, errReceiptLockProbe
	}
	return got, nil
}
