package receiptcutover

import (
	"strings"
	"time"
)

// Keep only values from the accepted claim, verified session and pre-dial
// budget start. The observer never has a means to claim or recheck.
type receiptObsBinding struct {
	reservation
	owner   sessionIdentity
	started time.Time
}

// The caller supplies the independently validated attempt and trusted names.
// The owner session has already checked validity and finiteness before
// converting backend_start to time.Time.
func receiptObsBind(record reservation, intended attempt, issuer, observer string, owner sessionIdentity, started time.Time) (receiptObsBinding, bool) {
	if record.Attempt != intended ||
		strings.TrimSpace(issuer) == "" || strings.TrimSpace(observer) == "" ||
		record.Issuer != issuer || record.Observer != observer ||
		!record.Consumed || !record.Unresolved || !record.SoleSubmitter ||
		owner.PID == 0 || owner.BackendStart.IsZero() ||
		owner.Database == "" || owner.SessionUser == "" || started.IsZero() {
		return receiptObsBinding{}, false
	}
	return receiptObsBinding{record, owner, started}, true
}

// Match the whole intended binding before using even a previously sampled
// bound. Started must be the exact in-process value, including monotonic time.
func (b receiptObsBinding) receiptObsMatches(intended receiptObsBinding, r result) bool {
	return b != (receiptObsBinding{}) && b == intended &&
		r.PID == b.owner.PID && r.BackendStart.Equal(b.owner.BackendStart) &&
		r.Acquisition.Started == b.started //nolint:staticcheck // QF1009: Equal would accept a stripped epoch.
}
