// Package allstop holds the repository all stop record (E116.1 / #5710,
// implementing ADR-151 D5): the two global-chain event kinds an engage or a
// release writes, the PURE fold (Derive) that reconstructs the stops engaged
// on a repository from those entries, the one admission predicate (Binds),
// the pure Engage and Release verbs, and the Store that serializes
// read -> derive -> decide -> append inside one advisory-locked transaction
// (see store.go).
//
// The chain is the sole authority: there is no derived table and no
// migration. Several stops may bind one repository at once; the repository
// stays frozen while any of them does. See README.md for where the stop binds.
package allstop

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The two all-stop audit categories. Each is a run-less (global-chain) entry
// keyed by payload.repo and registered in audit.KnownCategories. A stop's
// rows live in the partition (account_id) of the account that engaged it.
const (
	CategoryEngaged  = "repository_all_stop_engaged"
	CategoryReleased = "repository_all_stop_released"
)

// Categories returns the two all-stop categories in a stable order: the set
// the Store's reads filter audit_entries on.
func Categories() []string {
	return []string{CategoryEngaged, CategoryReleased}
}

// MaxTextBytes bounds a stop's reason and a release's acknowledgment, after
// trimming surrounding whitespace.
const MaxTextBytes = 1000

// One typed sentinel per refusal mode. Each verb returns exactly one of these
// (errors.Is-comparable) and the zero Event, so a refusal never also emits an
// event.
var (
	// ErrActorRequired is returned when the verb carried no acting subject.
	ErrActorRequired = errors.New("allstop: an acting subject is required")
	// ErrActorIsAgent is returned when an agent subject (run-bound token, operator-agent,
	// first-officer seat, host dispatcher) attempted a verb. ADR-151 D5 admits
	// human credentials only until the watch seat exists.
	ErrActorIsAgent = errors.New("allstop: an agent subject cannot engage or release an all stop")
	// ErrRepoRequired is returned when the verb or read named no repository.
	ErrRepoRequired = errors.New("allstop: repo is required")
	// ErrReasonRequired refuses an engage with an empty (or whitespace-only) reason.
	ErrReasonRequired = errors.New("allstop: an all stop needs a reason")
	// ErrReasonTooLong refuses an engage with a reason over MaxTextBytes after trimming.
	ErrReasonTooLong = fmt.Errorf("allstop: the reason exceeds %d bytes", MaxTextBytes)
	// ErrExpiryNotFuture refuses an engage with an expires_at that is not after now.
	ErrExpiryNotFuture = errors.New("allstop: expires_at must be in the future")
	// ErrStopIDExists refuses an engage that minted (or was handed) a stop_id already on the
	// repository's record. Practically unreachable with uuid v4 ids.
	ErrStopIDExists = errors.New("allstop: the stop id is already recorded")
	// ErrStopIDRequired refuses a release that names no stop.
	ErrStopIDRequired = errors.New("allstop: stop_id is required")
	// ErrStopNotFound refuses a release of a stop that is not engaged on the record, or
	// that does not bind the releaser's partition. The two get the same answer
	// so a release cannot probe another account's stops.
	ErrStopNotFound = errors.New("allstop: no engaged stop with that id binds the caller")
	// ErrStopAlreadyReleased refuses a release of a stop that is already released.
	ErrStopAlreadyReleased = errors.New("allstop: the stop is already released")
	// ErrAcknowledgmentRequired refuses a release with an empty acknowledgment.
	ErrAcknowledgmentRequired = errors.New("allstop: a release needs an acknowledgment of the stop's reason")
	// ErrAcknowledgmentTooLong refuses a release with an acknowledgment over
	// MaxTextBytes after trimming.
	ErrAcknowledgmentTooLong = fmt.Errorf("allstop: the acknowledgment exceeds %d bytes", MaxTextBytes)
	// ErrReleaseForbidden is returned when a release of someone else's stop by a caller
	// without captain tier (ADR-151 D5), or whose captain-tier claim is an
	// unverified trivial claim resolved through another partition's rows.
	ErrReleaseForbidden = errors.New("allstop: releasing another subject's stop needs captain tier")
	// ErrAuthorityInvalid is returned when the caller passed a ReleaseAuthority that is none
	// of the defined values, a programming error, refused.
	ErrAuthorityInvalid = errors.New("allstop: unrecognized release authority")
	// ErrEventInvalid is returned when Payload was asked to render a malformed event.
	ErrEventInvalid = errors.New("allstop: malformed event")
)

// ReleaseBasis names why a release was admitted. It is recorded on the
// release row as release_basis.
type ReleaseBasis string

const (
	// BasisOwner means the releaser engaged the stop (same subject, same partition).
	BasisOwner ReleaseBasis = "owner"
	// BasisCaptain means the releaser is the sitting captain (ADR-083 rule 2).
	BasisCaptain ReleaseBasis = "captain"
	// BasisStrictestGatePredicate means the releaser meets the repository's
	// strictest human gate predicate (ADR-083 rule 4).
	BasisStrictestGatePredicate ReleaseBasis = "strictest_gate_predicate"
)

// ReleaseAuthority is the captain tier the server resolved for a releaser in
// the releaser's OWN partition. The zero value is AuthorityNone.
type ReleaseAuthority int

const (
	// AuthorityNone means neither the sitting captain nor a caller meeting the
	// strictest human gate predicate (rejected or undeterminable).
	AuthorityNone ReleaseAuthority = iota
	// AuthoritySittingCaptain means the sitting captain of (partition, repo).
	AuthoritySittingCaptain
	// AuthorityPredicateVerified means a non-trivial predicate was checked and the
	// releaser satisfies it.
	AuthorityPredicateVerified
	// AuthorityPredicateUnverified means the predicate is positively trivial (any
	// non-agent token holder), so the release is recorded unverified, as
	// ADR-083 rule 4 records a claim.
	AuthorityPredicateUnverified
)

// Event is one all-stop chain entry before it is appended. Partition is the
// STOP's partition: the account whose chain the row is written to, so the
// fold clears the stop. The engage-only and release-only fields are rendered
// only on their own kind.
type Event struct {
	Kind      string
	Repo      string
	StopID    string
	Partition *uuid.UUID

	// Engage.
	Reason       string
	OwnerSubject string
	OwnerKind    string
	ExpiresAt    *time.Time

	// Release.
	ReleaserSubject   string
	ReleaserKind      string
	ReleaseBasis      ReleaseBasis
	IdentityVerified  bool
	ReleaserPartition *uuid.UUID
	CrossPartition    bool
	StopReason        string
	Acknowledgment    string
	NoticeTo          string
	NoticeToKind      string
}

// engagePayload is the snake_case wire shape of an engage row.
type engagePayload struct {
	Repo         string     `json:"repo"`
	StopID       string     `json:"stop_id"`
	Reason       string     `json:"reason"`
	OwnerSubject string     `json:"owner_subject"`
	OwnerKind    string     `json:"owner_kind"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

// releasePayload is the snake_case wire shape of a release row.
// releaser_partition is null for an untenanted releaser.
type releasePayload struct {
	Repo              string  `json:"repo"`
	StopID            string  `json:"stop_id"`
	ReleaserSubject   string  `json:"releaser_subject"`
	ReleaserKind      string  `json:"releaser_kind"`
	ReleaseBasis      string  `json:"release_basis"`
	IdentityVerified  bool    `json:"identity_verified"`
	ReleaserPartition *string `json:"releaser_partition"`
	CrossPartition    bool    `json:"cross_partition"`
	StopReason        string  `json:"stop_reason"`
	Acknowledgment    string  `json:"acknowledgment"`
	NoticeTo          string  `json:"notice_to"`
	NoticeToKind      string  `json:"notice_to_kind"`
}

// Payload renders the event as the JSON stored on its chain entry. It refuses
// an event that is not an all-stop category or that names no repo, stop_id or
// acting subject, so a malformed event can never be appended.
func (e Event) Payload() (json.RawMessage, error) {
	if e.Repo == "" || e.StopID == "" {
		return nil, fmt.Errorf("%w: %s needs repo and stop_id (repo=%q stop_id=%q)", ErrEventInvalid, e.Kind, e.Repo, e.StopID)
	}
	var v any
	switch e.Kind {
	case CategoryEngaged:
		if e.OwnerSubject == "" || e.Reason == "" {
			return nil, fmt.Errorf("%w: engage needs owner_subject and reason", ErrEventInvalid)
		}
		v = engagePayload{
			Repo: e.Repo, StopID: e.StopID, Reason: e.Reason,
			OwnerSubject: e.OwnerSubject, OwnerKind: e.OwnerKind, ExpiresAt: e.ExpiresAt,
		}
	case CategoryReleased:
		if e.ReleaserSubject == "" || e.ReleaseBasis == "" || e.Acknowledgment == "" {
			return nil, fmt.Errorf("%w: release needs releaser_subject, release_basis and acknowledgment", ErrEventInvalid)
		}
		v = releasePayload{
			Repo: e.Repo, StopID: e.StopID,
			ReleaserSubject: e.ReleaserSubject, ReleaserKind: e.ReleaserKind,
			ReleaseBasis: string(e.ReleaseBasis), IdentityVerified: e.IdentityVerified,
			ReleaserPartition: partitionString(e.ReleaserPartition), CrossPartition: e.CrossPartition,
			StopReason: e.StopReason, Acknowledgment: e.Acknowledgment,
			NoticeTo: e.NoticeTo, NoticeToKind: e.NoticeToKind,
		}
	default:
		return nil, fmt.Errorf("%w: kind %q is not an all-stop category", ErrEventInvalid, e.Kind)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("allstop: marshal %s payload: %w", e.Kind, err)
	}
	return b, nil
}

func partitionString(p *uuid.UUID) *string {
	if p == nil {
		return nil
	}
	s := p.String()
	return &s
}

// ChainEntry is the slice of an audit entry Derive folds over. AccountID is
// the entry's partition (nil = the untenanted partition).
type ChainEntry struct {
	Sequence  int64
	EntryHash string
	Category  string
	Timestamp time.Time
	AccountID *uuid.UUID
	Payload   json.RawMessage
}

// Stop is one engaged stop.
type Stop struct {
	StopID       string
	Repo         string
	Partition    *uuid.UUID
	Reason       string
	OwnerSubject string
	OwnerKind    string
	EngagedAt    time.Time
	ExpiresAt    *time.Time
	Sequence     int64
	EntryHash    string
}

// Expired reports whether the stop's expiry has passed at now. An expired
// stop STILL binds: past the expiry the server escalates; it never releases
// the stop (ADR-151 D5).
func (s Stop) Expired(now time.Time) bool {
	return s.ExpiresAt != nil && !now.Before(*s.ExpiresAt)
}

// ReleasedStop is one released stop with its release record.
type ReleasedStop struct {
	Stop              Stop
	ReleaserSubject   string
	ReleaserKind      string
	ReleaseBasis      ReleaseBasis
	IdentityVerified  bool
	ReleaserPartition *uuid.UUID
	CrossPartition    bool
	Acknowledgment    string
	NoticeTo          string
	NoticeToKind      string
	ReleasedAt        time.Time
	Sequence          int64
}

// State is the fold of a repository's all-stop entries. Engaged lists the
// stops still in force in engage (ascending sequence) order; Released lists
// the released stops in release order. SkippedEntries counts entries Derive
// could not use (undecodable payload, another repo, a release naming no
// engaged stop of its own partition, a duplicate engage); they are skipped,
// never guessed at.
type State struct {
	Engaged        []Stop
	Released       []ReleasedStop
	SkippedEntries int
}

// Frozen reports whether any stop is engaged.
func (s State) Frozen() bool { return len(s.Engaged) > 0 }

// stopKey identifies a stop by its partition AND its id, so a release written
// into another partition never clears it.
func stopKey(partition *uuid.UUID, stopID string) string {
	if partition == nil {
		return "untenanted\x00" + stopID
	}
	return partition.String() + "\x00" + stopID
}

// SamePartition reports whether two partitions are the same (both untenanted,
// or the same account).
func SamePartition(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// Binds is the one admission predicate: whether a stop recorded in
// stopPartition binds a run (or base, campaign, job, caller) in runPartition.
// A stop binds runs of its own partition; a stop in the untenanted (NULL)
// partition binds every account's runs; and every stop binds the untenanted
// runs, which every account can see.
func Binds(stopPartition, runPartition *uuid.UUID) bool {
	if runPartition == nil {
		return true
	}
	if stopPartition == nil {
		return true
	}
	return *stopPartition == *runPartition
}

// Derive folds entries into the repository's all-stop State, in ASCENDING
// sequence order regardless of the order given. Entries may span several
// partitions (an admission read); a release clears a stop only when its
// stop_id AND its partition match the engage row's. It is pure: no I/O, no
// clock.
func Derive(repo string, entries []ChainEntry) State {
	sorted := make([]ChainEntry, len(entries))
	copy(sorted, entries)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Sequence < sorted[j].Sequence })

	var st State
	engaged := map[string]int{} // stopKey -> index into order
	seen := map[string]bool{}
	var order []*Stop
	for _, e := range sorted {
		switch e.Category {
		case CategoryEngaged:
			var p engagePayload
			if err := json.Unmarshal(e.Payload, &p); err != nil || p.Repo != repo || p.StopID == "" {
				st.SkippedEntries++
				continue
			}
			key := stopKey(e.AccountID, p.StopID)
			if seen[key] {
				st.SkippedEntries++
				continue
			}
			seen[key] = true
			s := &Stop{
				StopID: p.StopID, Repo: p.Repo, Partition: copyUUID(e.AccountID),
				Reason: p.Reason, OwnerSubject: p.OwnerSubject, OwnerKind: p.OwnerKind,
				EngagedAt: e.Timestamp, ExpiresAt: p.ExpiresAt, Sequence: e.Sequence, EntryHash: e.EntryHash,
			}
			engaged[key] = len(order)
			order = append(order, s)
		case CategoryReleased:
			var p releasePayload
			if err := json.Unmarshal(e.Payload, &p); err != nil || p.Repo != repo || p.StopID == "" {
				st.SkippedEntries++
				continue
			}
			key := stopKey(e.AccountID, p.StopID)
			idx, ok := engaged[key]
			if !ok || order[idx] == nil {
				st.SkippedEntries++
				continue
			}
			stop := *order[idx]
			order[idx] = nil
			delete(engaged, key)
			var rp *uuid.UUID
			if p.ReleaserPartition != nil {
				if id, err := uuid.Parse(*p.ReleaserPartition); err == nil {
					rp = &id
				}
			}
			st.Released = append(st.Released, ReleasedStop{
				Stop: stop, ReleaserSubject: p.ReleaserSubject, ReleaserKind: p.ReleaserKind,
				ReleaseBasis: ReleaseBasis(p.ReleaseBasis), IdentityVerified: p.IdentityVerified,
				ReleaserPartition: rp, CrossPartition: p.CrossPartition,
				Acknowledgment: p.Acknowledgment, NoticeTo: p.NoticeTo, NoticeToKind: p.NoticeToKind,
				ReleasedAt: e.Timestamp, Sequence: e.Sequence,
			})
		default:
			st.SkippedEntries++
		}
	}
	for _, s := range order {
		if s != nil {
			st.Engaged = append(st.Engaged, *s)
		}
	}
	return st
}

func copyUUID(p *uuid.UUID) *uuid.UUID {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Notices returns the releases recorded in partition and addressed to
// subject (notice_to), newest first, at most limit of them (limit <= 0 means
// no bound). It realises "a release notifies whoever engaged the stop"
// (ADR-151 D5) as a read: there is no subject-addressed push channel.
func Notices(released []ReleasedStop, partition *uuid.UUID, subject string, limit int) []ReleasedStop {
	var out []ReleasedStop
	for i := len(released) - 1; i >= 0; i-- {
		r := released[i]
		if r.NoticeTo != subject || !SamePartition(r.Stop.Partition, partition) {
			continue
		}
		out = append(out, r)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out
}

// EngageInput is one engage request, resolved by the server. Partition is
// the engager's account partition (nil = untenanted); the stop is recorded
// there. Agent is the server's agent-subject classification of Actor.
// StopID is minted (uuid v4) when empty.
type EngageInput struct {
	Repo      string
	Actor     string
	ActorKind string
	Agent     bool
	Partition *uuid.UUID
	Reason    string
	ExpiresAt *time.Time
	Now       time.Time
	StopID    string
}

// Engage decides an engage. Any human credential the route accepts may
// engage (ADR-151 D5, as ratified): there is no relation check. It refuses an
// agent actor, an empty or over-long reason, and an expiry not in the future.
func Engage(st State, in EngageInput) (Event, error) {
	if strings.TrimSpace(in.Actor) == "" {
		return Event{}, ErrActorRequired
	}
	if in.Agent {
		return Event{}, ErrActorIsAgent
	}
	if in.Repo == "" {
		return Event{}, ErrRepoRequired
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return Event{}, ErrReasonRequired
	}
	if len(reason) > MaxTextBytes {
		return Event{}, ErrReasonTooLong
	}
	if in.ExpiresAt != nil && !in.ExpiresAt.After(in.Now) {
		return Event{}, ErrExpiryNotFuture
	}
	id := in.StopID
	if id == "" {
		id = uuid.NewString()
	}
	for _, s := range st.Engaged {
		if s.StopID == id {
			return Event{}, ErrStopIDExists
		}
	}
	for _, r := range st.Released {
		if r.Stop.StopID == id {
			return Event{}, ErrStopIDExists
		}
	}
	var exp *time.Time
	if in.ExpiresAt != nil {
		v := in.ExpiresAt.UTC()
		exp = &v
	}
	return Event{
		Kind: CategoryEngaged, Repo: in.Repo, StopID: id, Partition: copyUUID(in.Partition),
		Reason: reason, OwnerSubject: in.Actor, OwnerKind: in.ActorKind, ExpiresAt: exp,
	}, nil
}

// ReleaseInput is one release request, resolved by the server. Partition is
// the RELEASER's partition. Authority is captain tier computed in that
// partition. UnverifiedViaForeignNullRow is set when the captain-tier claim
// is an unverified trivial claim (a trivial predicate, or a sitting captain
// seated by a trivial claim) resolved through another partition's rows; such
// a claim does not count. The server decides it: by the partition of the run
// a trivial predicate was derived from, and by Store.Related for a captain
// seated by a trivial claim.
type ReleaseInput struct {
	Repo                        string
	StopID                      string
	Actor                       string
	ActorKind                   string
	Agent                       bool
	Partition                   *uuid.UUID
	Authority                   ReleaseAuthority
	UnverifiedViaForeignNullRow bool
	Acknowledgment              string
}

// Release decides a release against st, the fold of the STOP's partition.
// A human may release a stop they engaged (same subject AND same partition).
// Any other release needs captain tier resolved in the releaser's own
// partition, and the stop must bind that partition (Binds); a stop that does
// not is answered ErrStopNotFound. The event is written into the stop's
// partition and carries the stop's reason, the acknowledgment and the
// engager as notice_to.
func Release(st State, in ReleaseInput) (Event, error) {
	if strings.TrimSpace(in.Actor) == "" {
		return Event{}, ErrActorRequired
	}
	if in.Agent {
		return Event{}, ErrActorIsAgent
	}
	if in.Repo == "" {
		return Event{}, ErrRepoRequired
	}
	if in.StopID == "" {
		return Event{}, ErrStopIDRequired
	}
	ack := strings.TrimSpace(in.Acknowledgment)
	if ack == "" {
		return Event{}, ErrAcknowledgmentRequired
	}
	if len(ack) > MaxTextBytes {
		return Event{}, ErrAcknowledgmentTooLong
	}
	var stop *Stop
	for i := range st.Engaged {
		s := st.Engaged[i]
		if s.StopID == in.StopID && Binds(s.Partition, in.Partition) {
			stop = &s
			break
		}
	}
	if stop == nil {
		for _, r := range st.Released {
			if r.Stop.StopID == in.StopID && Binds(r.Stop.Partition, in.Partition) {
				return Event{}, ErrStopAlreadyReleased
			}
		}
		return Event{}, ErrStopNotFound
	}

	var basis ReleaseBasis
	verified := true
	if stop.OwnerSubject == in.Actor && SamePartition(stop.Partition, in.Partition) {
		basis = BasisOwner
	} else {
		if in.UnverifiedViaForeignNullRow {
			return Event{}, ErrReleaseForbidden
		}
		switch in.Authority {
		case AuthorityNone:
			return Event{}, ErrReleaseForbidden
		case AuthoritySittingCaptain:
			basis = BasisCaptain
		case AuthorityPredicateVerified:
			basis = BasisStrictestGatePredicate
		case AuthorityPredicateUnverified:
			basis = BasisStrictestGatePredicate
			verified = false
		default:
			return Event{}, fmt.Errorf("%w: %d", ErrAuthorityInvalid, int(in.Authority))
		}
	}
	return Event{
		Kind: CategoryReleased, Repo: in.Repo, StopID: stop.StopID, Partition: copyUUID(stop.Partition),
		ReleaserSubject: in.Actor, ReleaserKind: in.ActorKind,
		ReleaseBasis: basis, IdentityVerified: verified,
		ReleaserPartition: copyUUID(in.Partition), CrossPartition: !SamePartition(stop.Partition, in.Partition),
		StopReason: stop.Reason, Acknowledgment: ack,
		NoticeTo: stop.OwnerSubject, NoticeToKind: stop.OwnerKind,
	}, nil
}
