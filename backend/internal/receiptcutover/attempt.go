// Package receiptcutover contains the owner-side receipt cutover contracts
// (ADR-179). It provides no deployment authority or automatic entry point.
package receiptcutover

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
)

type release struct {
	Version, GitSHA string
	Migration       int64
}

// Only tests supply a different source. Capture the two stamps together
// with the embedded files of the binary that will supply the SQL.
type releaseSource struct {
	version, gitSHA string
	files           fs.FS
}

func embeddedRelease() releaseSource {
	return releaseSource{version.Version, version.GitSHA, postgres.Migrations()}
}

func (s releaseSource) identify() (release, error) {
	// backend-release.yml ships final and -rc.N tags with the full commit.
	if !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`).MatchString(s.version) ||
		!regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(s.gitSHA) || strings.Trim(s.gitSHA, "0") == "" {
		return release{}, errors.New("invalid release stamps")
	}
	if s.files == nil {
		return release{}, errors.New("missing migration inventory")
	}
	entries, err := fs.ReadDir(s.files, ".")
	if err != nil {
		return release{}, errors.New("unreadable migration inventory")
	}
	// A numeric version must name one unambiguous pair, even when
	// different spellings of the number would sort far apart.
	pattern := regexp.MustCompile(`^([0-9]+)_[a-zA-Z0-9_]+\.(up|down)\.sql$`)
	up, down := map[int64]string{}, map[int64]string{}
	var tip int64
	for _, entry := range entries {
		name := entry.Name()
		m := pattern.FindStringSubmatch(name)
		if !entry.Type().IsRegular() || m == nil {
			return release{}, errors.New("invalid migration file")
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || n == 0 {
			return release{}, errors.New("invalid migration number")
		}
		files := down
		if m[2] == "up" {
			files = up
			tip = max(tip, n)
		}
		if files[n] != "" {
			return release{}, errors.New("duplicate migration version")
		}
		files[n] = strings.TrimSuffix(name, "."+m[2]+".sql")
	}
	if tip <= 139 {
		return release{}, errors.New("missing post-0139 migration")
	}
	if !maps.Equal(up, down) {
		return release{}, errors.New("unpaired migration")
	}
	return release{s.version, s.gitSHA, tip}, nil
}

type attemptInput struct {
	Service, ObservationID string
	Acquisition, Total     string
}

// All fields compare by value. Keep durations at nanosecond precision
// through authorization, regardless of PostgreSQL's timeout granularity.
type attempt struct {
	Service            string
	ObservationID      uuid.UUID
	Acquisition, Total time.Duration
	Release            release
}

// Accept decimal duration components only when exactly representable.
// ParseDuration alone can silently discard fractional nanoseconds.
func parseLimit(text string) (time.Duration, bool) {
	if len(text) > 64 {
		return 0, false
	}
	component := regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(ns|us|µs|μs|ms|s|m|h)`)
	var sum big.Rat
	for text != "" {
		m := component.FindStringSubmatch(text)
		if m == nil {
			return 0, false
		}
		// The grammar guarantees a decimal number and a known unit.
		amount, _ := new(big.Rat).SetString(m[1] + "." + m[2])
		unit, _ := time.ParseDuration("1" + m[3])
		sum.Add(&sum, amount.Mul(amount, big.NewRat(int64(unit), 1)))
		text = text[len(m[0]):]
	}
	if !sum.IsInt() || !sum.Num().IsInt64() {
		return 0, false
	}
	d := time.Duration(sum.Num().Int64())
	return d, d >= time.Millisecond
}

func (in attemptInput) validate(src releaseSource) (attempt, error) {
	r, err := src.identify()
	if err != nil {
		return attempt{}, err
	}
	// 0139 uses the Unicode White_Space set at both edges and C
	// collation's ASCII controls anywhere. Never rewrite a service name.
	if in.Service == "" || !utf8.ValidString(in.Service) || strings.TrimSpace(in.Service) != in.Service ||
		strings.ContainsFunc(in.Service, func(r rune) bool { return r < 32 || r == 127 }) {
		return attempt{}, errors.New("invalid database service")
	}
	id, err := uuid.Parse(in.ObservationID)
	if err != nil || len(in.ObservationID) != 36 || id == uuid.Nil {
		return attempt{}, errors.New("invalid observation ID")
	}
	acquisition, ok := parseLimit(in.Acquisition)
	if !ok {
		return attempt{}, errors.New("invalid acquisition limit")
	}
	total, ok := parseLimit(in.Total)
	if !ok {
		return attempt{}, errors.New("invalid total limit")
	}
	return attempt{in.Service, id, acquisition, total, r}, nil
}

// Both trusted parties must positively attest every fact for the service.
// Administrative control includes fencing other privileged changes.
type history struct {
	Service                                             string
	Complete, NeverActivated, NoBindings, NoObservation bool
	NoUnresolvedPredecessor, AdministrativeControl      bool
}

func (h history) permits(service string) bool {
	return h.Service == service && h.Complete && h.NeverActivated && h.NoBindings &&
		h.NoObservation && h.NoUnresolvedPredecessor && h.AdministrativeControl
}

type reservation struct {
	Attempt                             attempt
	Issuer, Observer                    string
	Consumed, Unresolved, SoleSubmitter bool
	History                             history
}

// Claim atomically consumes a preauthorized record outside PostgreSQL,
// durably reserving its ID and service for this invocation alone. Even
// proven abort cannot restore that right. Recheck only reads the original
// unresolved reservation and current evidence. Neither call may retry.
type deploymentAuthority interface {
	Claim(context.Context, attempt) (reservation, error)
	Recheck(context.Context, attempt) (reservation, error)
}

// The peer comes from the live transport. The database and backend
// identity come from that same session, never from the requested DSN.
type sessionIdentity struct {
	Network, Peer, Database  string
	SessionUser, CurrentUser string
	PID                      uint32
	BackendStart             time.Time
}

// VerifyService must match the actual connection against independent
// deployment evidence held by the migration owner.
type ownerVerifier interface {
	History(context.Context, string) (history, error)
	VerifyService(context.Context, string, sessionIdentity) error
}

type trust struct {
	Issuer    string
	Authority deploymentAuthority
	Owner     ownerVerifier
}

type claimedAttempt struct {
	attempt
	observer string
	trust    trust
}

// claimAttempt is the boundary before the first possible owner dial.
// Do not propagate external errors, which may include credentials.
func claimAttempt(ctx context.Context, in attemptInput, src releaseSource, proof trust) (claimedAttempt, error) {
	a, err := in.validate(src)
	if err != nil {
		return claimedAttempt{}, err
	}
	if proof.Authority == nil || proof.Owner == nil || strings.TrimSpace(proof.Issuer) == "" {
		return claimedAttempt{}, errors.New("missing cutover trust")
	}
	if err := ctx.Err(); err != nil {
		return claimedAttempt{}, err
	}
	record, err := proof.Authority.Claim(ctx, a)
	if err != nil {
		return claimedAttempt{}, errors.New("authority claim failed")
	}
	c := claimedAttempt{a, record.Observer, proof}
	if err := c.confirm(ctx, record); err != nil {
		return claimedAttempt{}, err
	}
	return c, nil
}

func (c claimedAttempt) confirm(ctx context.Context, record reservation) error {
	if record.Attempt != c.attempt {
		return errors.New("authorized attempt mismatch")
	}
	if record.Issuer != c.trust.Issuer || strings.TrimSpace(record.Observer) == "" || record.Observer != c.observer {
		return errors.New("invalid issuer or designated observer")
	}
	if !record.Consumed || !record.Unresolved || !record.SoleSubmitter {
		return errors.New("unconfirmed exclusive consumption")
	}
	if !record.History.permits(c.Service) {
		return errors.New("insufficient authority history")
	}
	h, err := c.trust.Owner.History(ctx, c.Service)
	if err != nil || !h.permits(c.Service) {
		return errors.New("insufficient owner history")
	}
	return ctx.Err()
}

// Verify before exclusion, then again with fresh evidence after drain.
func (c claimedAttempt) verifyService(ctx context.Context, session sessionIdentity) error {
	if err := c.trust.Owner.VerifyService(ctx, c.Service, session); err != nil {
		return errors.New("unverified database service")
	}
	return ctx.Err()
}

func (c claimedAttempt) recheck(ctx context.Context, session sessionIdentity) error {
	record, err := c.trust.Authority.Recheck(ctx, c.attempt)
	if err != nil {
		return errors.New("authority recheck failed")
	}
	if err := c.confirm(ctx, record); err != nil {
		return err
	}
	return c.verifyService(ctx, session)
}
