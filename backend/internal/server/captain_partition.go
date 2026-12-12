package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// Captain repository partition (#6207, Captain ruling D89 = C). The captain
// record of a repository is keyed by the REPOSITORY's partition: the account
// of the installation that maps the repository (a registered GitLab project
// whose project_path equals the repo, else the GitHub App installation GitHub
// reports for owner/name, looked up in the installations table), else
// untenanted. Never the newest run's account and never the caller's. Reads
// are visibility-checked (the ListRuns rule); a write whose caller partition
// differs from the repository partition is refused 409
// captain_partition_mismatch; a resolution failure is 503
// captain_partition_unavailable and NEVER authorizes anything. Long-form
// contract: backend/internal/captain/README.md § Repository partition.

// Repository-partition bases: why a repository resolved to its partition.
const (
	// captainPartitionBasisInstallationAccount: the mapping installation is
	// registered to a workspace account; the record is that account's.
	captainPartitionBasisInstallationAccount = "installation_account"
	// captainPartitionBasisInstallationUnregistered: an installation maps the
	// repository but no installations row registers it to an account.
	captainPartitionBasisInstallationUnregistered = "installation_unregistered"
	// captainPartitionBasisAppNotInstalled: the GitHub App is not installed
	// on the repository (GitHub answered 404), so nothing maps it.
	captainPartitionBasisAppNotInstalled = "app_not_installed"
	// captainPartitionBasisMappingUnwired: no installation registry is wired
	// (Config.InstallationAccounts nil: no database), so every repository is
	// untenanted and no lookup of any kind is made.
	captainPartitionBasisMappingUnwired = "mapping_unwired"
)

const (
	// captainPartitionCacheTTL is how long a resolved repository partition is
	// served without asking the forge and the registry again. A newly
	// registered installation therefore moves a repository's partition
	// within at most this window (C9).
	captainPartitionCacheTTL = 5 * time.Minute
	// captainPartitionStaleGrace is how long PAST the TTL a previously
	// resolved value is still served when its refresh errors (a forge or
	// registry outage), WARN-logged; past it the error stands and every
	// captain-gated write answers 503 (C9 / C2).
	captainPartitionStaleGrace = captainPartitionCacheTTL
	// captainPartitionCacheMax bounds the cache. Inserting into a full cache
	// first drops entries past the stale grace, then the oldest resolved
	// entry (C9).
	captainPartitionCacheMax = 1024
	// captainPartitionResolveTimeout bounds one shared (singleflight)
	// resolution, which runs detached from any single caller's cancellation
	// so one cancelled request cannot fail the callers waiting on it.
	captainPartitionResolveTimeout = 15 * time.Second
)

// errCaptainPartitionUnavailable wraps every repository-partition resolution
// failure (forge, registry, GitLab ambiguity, missing configuration). It is
// never "vacant" and never another partition: a captain-gated write answers
// 503 captain_partition_unavailable on it, and a read reports unavailable.
var errCaptainPartitionUnavailable = errors.New("captain repository partition unavailable")

// errCaptainPartitionNotVisible is repoCaptainReader's refusal when the
// repository's partition is another workspace account than the reader's (the
// ListRuns visibility rule). The record is not read.
var errCaptainPartitionNotVisible = errors.New("captain repository partition not visible to the caller's account")

// RepoPartition is a repository's captain-record partition: AccountID nil is
// the untenanted (NULL) partition. Basis is one of the captainPartitionBasis*
// constants.
type RepoPartition struct {
	AccountID *uuid.UUID
	Basis     string
}

// RepoPartitionResolver answers a repository's captain-record partition.
// Config.RepoPartitions overrides the production resolver (a test seam).
type RepoPartitionResolver interface {
	RepoPartition(ctx context.Context, repo string) (RepoPartition, error)
}

// repoInstallationLookup is the narrow GitHub surface the resolver needs
// (satisfied by *githubclient.Client): the App installation id GitHub reports
// for owner/name, or an error wrapping forge.ErrNotInstalled on a 404.
type repoInstallationLookup interface {
	GetRepoInstallation(ctx context.Context, repo forge.RepoRef) (int64, error)
}

// gitlabProjectStrictLookup is the GitLab registry surface the resolver
// needs (satisfied by *account.GitLabProjectResolver): a lookup that keeps
// ambiguity (more than one registered installation) DISTINCT from not-found,
// so an ambiguous project fails closed instead of falling through to GitHub
// (C3).
type gitlabProjectStrictLookup interface {
	ResolveGitLabProjectStrict(ctx context.Context, projectPath string) (account.GitLabInstallation, bool, error)
}

// captainPartitionEntry is one cached resolution.
type captainPartitionEntry struct {
	value      RepoPartition
	resolvedAt time.Time
}

// captainPartitionCall is one in-flight shared resolution (singleflight).
type captainPartitionCall struct {
	done  chan struct{}
	value RepoPartition
	err   error
}

// installationRepoPartitions is the production RepoPartitionResolver. It
// resolves, in order:
//
//  1. accounts nil (no registry wired): {nil, mapping_unwired}, no lookup.
//  2. gitlab wired: an exact project_path match decides (its account, or
//     installation_unregistered for an empty one; a non-UUID account, a
//     registry error and AMBIGUITY are errors, never a fall-through).
//     gitlabUnsupported (a registry without the strict lookup) is an error.
//  3. github nil: an error (the registry is wired, so a missing forge client
//     is missing configuration, never untenanted; C4).
//  4. repo not exactly owner/name: an error (C4).
//  5. GetRepoInstallation: forge.ErrNotInstalled is {nil, app_not_installed};
//     any other error propagates.
//  6. AccountIDForInstallation: "" is {nil, installation_unregistered}; a
//     non-UUID and a lookup error are errors; a UUID is installation_account.
//
// Steps 2-6 run behind a bounded per-repo cache (captainPartitionCacheTTL),
// with concurrent misses for one repo sharing a single resolution. Errors
// are never cached; a refresh error within captainPartitionStaleGrace past
// the TTL serves the previous value with a WARN.
type installationRepoPartitions struct {
	github            repoInstallationLookup
	gitlab            gitlabProjectStrictLookup
	gitlabUnsupported bool
	accounts          webhook.InstallationAccountLookup
	now               func() time.Time
	logger            *slog.Logger

	mu       sync.Mutex
	cache    map[string]captainPartitionEntry
	inflight map[string]*captainPartitionCall

	// onWait is nil in production. A test sets it to observe a caller
	// joining another caller's in-flight resolution (the singleflight
	// share) rather than starting its own.
	onWait func()
}

// newInstallationRepoPartitions builds the production resolver from cfg.
// The GitHub client is wrapped ONLY when non-nil, so a typed-nil client never
// becomes a non-nil interface.
func newInstallationRepoPartitions(cfg Config, now func() time.Time) *installationRepoPartitions {
	r := &installationRepoPartitions{
		accounts: cfg.InstallationAccounts,
		now:      now,
		logger:   cfg.Logger,
		cache:    map[string]captainPartitionEntry{},
		inflight: map[string]*captainPartitionCall{},
	}
	if cfg.GitHub != nil {
		r.github = cfg.GitHub
	}
	if cfg.GitLabInstallations != nil {
		if strict, ok := cfg.GitLabInstallations.(gitlabProjectStrictLookup); ok {
			r.gitlab = strict
		} else {
			r.gitlabUnsupported = true
		}
	}
	return r
}

// RepoPartition implements RepoPartitionResolver.
func (r *installationRepoPartitions) RepoPartition(ctx context.Context, repo string) (RepoPartition, error) {
	if r == nil || r.accounts == nil {
		return RepoPartition{Basis: captainPartitionBasisMappingUnwired}, nil
	}
	now := r.now()
	r.mu.Lock()
	entry, cached := r.cache[repo]
	if cached && now.Sub(entry.resolvedAt) < captainPartitionCacheTTL {
		r.mu.Unlock()
		return entry.value, nil
	}
	call, waiting := r.inflight[repo]
	if !waiting {
		call = &captainPartitionCall{done: make(chan struct{})}
		r.inflight[repo] = call
	}
	r.mu.Unlock()

	if !waiting {
		// This caller leads the shared resolution. It runs detached from the
		// caller's cancellation (bounded by captainPartitionResolveTimeout) so
		// one cancelled request cannot fail the callers waiting on it.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), captainPartitionResolveTimeout)
		call.value, call.err = r.resolve(rctx, repo)
		cancel()
		r.mu.Lock()
		delete(r.inflight, repo)
		if call.err == nil {
			r.storeLocked(repo, captainPartitionEntry{value: call.value, resolvedAt: r.now()})
		}
		r.mu.Unlock()
		close(call.done)
	} else {
		if r.onWait != nil {
			r.onWait()
		}
		select {
		case <-call.done:
		case <-ctx.Done():
			return RepoPartition{}, ctx.Err()
		}
	}
	if call.err == nil {
		return call.value, nil
	}
	if cached && now.Sub(entry.resolvedAt) < captainPartitionCacheTTL+captainPartitionStaleGrace {
		if r.logger != nil {
			r.logger.LogAttrs(ctx, slog.LevelWarn, "captain partition: refresh failed; serving the previous resolution within its stale grace",
				slog.String("repo", repo), slog.String("basis", entry.value.Basis),
				slog.Duration("age", now.Sub(entry.resolvedAt)), slog.String("error", call.err.Error()))
		}
		return entry.value, nil
	}
	return RepoPartition{}, call.err
}

// storeLocked inserts entry, evicting when the cache is full: first every
// entry past the stale grace, then the oldest resolved entry. r.mu is held.
func (r *installationRepoPartitions) storeLocked(repo string, entry captainPartitionEntry) {
	if _, ok := r.cache[repo]; !ok && len(r.cache) >= captainPartitionCacheMax {
		now := r.now()
		for k, e := range r.cache {
			if now.Sub(e.resolvedAt) >= captainPartitionCacheTTL+captainPartitionStaleGrace {
				delete(r.cache, k)
			}
		}
		if len(r.cache) >= captainPartitionCacheMax {
			oldest, first := "", true
			for k, e := range r.cache {
				if first || e.resolvedAt.Before(r.cache[oldest].resolvedAt) {
					oldest, first = k, false
				}
			}
			delete(r.cache, oldest)
		}
	}
	r.cache[repo] = entry
}

// resolve is one uncached resolution (steps 2-6 of the type doc).
func (r *installationRepoPartitions) resolve(ctx context.Context, repo string) (RepoPartition, error) {
	if r.gitlabUnsupported {
		return RepoPartition{}, errors.New("the gitlab installation registry cannot tell an ambiguous project from an unregistered one")
	}
	if r.gitlab != nil {
		inst, found, err := r.gitlab.ResolveGitLabProjectStrict(ctx, repo)
		if err != nil {
			return RepoPartition{}, fmt.Errorf("gitlab installation registry: %w", err)
		}
		if found {
			return partitionForAccount(inst.AccountID)
		}
	}
	if r.github == nil {
		return RepoPartition{}, errors.New("an installation registry is wired but no GitHub client is configured")
	}
	owner, name, ok := splitRepoExact(repo)
	if !ok {
		return RepoPartition{}, fmt.Errorf("repository %q is not owner/name", repo)
	}
	instID, err := r.github.GetRepoInstallation(ctx, forge.RepoRef{Owner: owner, Name: name})
	if errors.Is(err, forge.ErrNotInstalled) {
		return RepoPartition{Basis: captainPartitionBasisAppNotInstalled}, nil
	}
	if err != nil {
		return RepoPartition{}, fmt.Errorf("github repository installation: %w", err)
	}
	acct, err := r.accounts.AccountIDForInstallation(ctx, instID)
	if err != nil {
		return RepoPartition{}, fmt.Errorf("installation account: %w", err)
	}
	return partitionForAccount(acct)
}

// partitionForAccount maps an installation's account id string to a
// partition: "" is installation_unregistered, a UUID installation_account,
// anything else an error (never untenanted).
func partitionForAccount(acct string) (RepoPartition, error) {
	if acct == "" {
		return RepoPartition{Basis: captainPartitionBasisInstallationUnregistered}, nil
	}
	id, err := uuid.Parse(acct)
	if err != nil {
		return RepoPartition{}, fmt.Errorf("installation account %q is not a UUID", acct)
	}
	return RepoPartition{AccountID: &id, Basis: captainPartitionBasisInstallationAccount}, nil
}

// splitRepoExact splits repo into owner and name only when it is exactly
// owner/name: one slash, both sides non-empty, no surrounding or inner
// whitespace. The SAME string the record is keyed by is what is asked about;
// nothing is trimmed or re-derived.
func splitRepoExact(repo string) (owner, name string, ok bool) {
	owner, name, found := strings.Cut(repo, "/")
	if !found || owner == "" || name == "" || strings.Contains(name, "/") ||
		strings.ContainsAny(repo, " \t\r\n") {
		return "", "", false
	}
	return owner, name, true
}

// captainRepoPartition resolves repo's captain-record partition through
// Config.RepoPartitions when set, else the production resolver. Every error
// wraps errCaptainPartitionUnavailable.
func (s *Server) captainRepoPartition(ctx context.Context, repo string) (RepoPartition, error) {
	var (
		p   RepoPartition
		err error
	)
	if s.cfg.RepoPartitions != nil {
		p, err = s.cfg.RepoPartitions.RepoPartition(ctx, repo)
	} else {
		p, err = s.repoPartitions.RepoPartition(ctx, repo)
	}
	if err != nil {
		return RepoPartition{}, fmt.Errorf("%w: %w", errCaptainPartitionUnavailable, err)
	}
	return p, nil
}

// captainPartitionVisible is the ListRuns visibility rule over captain
// partitions: an untenanted reader (tenancy nil) sees every partition, and a
// tenanted reader sees its own account's and the untenanted one.
func captainPartitionVisible(tenancy, p *uuid.UUID) bool {
	return p == nil || tenancy == nil || *tenancy == *p
}

// captainPartitionSame reports whether two partitions are the same (both
// untenanted, or the same account).
func captainPartitionSame(a, b *uuid.UUID) bool {
	return allstop.SamePartition(a, b)
}

// captainCallerPartitionSame reports whether the caller's raw identity
// account is exactly partition p. A non-empty account that is not a UUID is
// never the same partition as anything (it is never read as untenanted).
func captainCallerPartitionSame(callerAccount string, p *uuid.UUID) bool {
	if callerAccount == "" {
		return p == nil
	}
	id, err := uuid.Parse(callerAccount)
	if err != nil {
		return false
	}
	return captainPartitionSame(&id, p)
}

// repoCaptainReader reads a repository's captain record from the
// REPOSITORY's partition. Its method set is captain.Store.Read's, so it
// satisfies handoverbrief.SnapshotReader and userreport.CaptainReader; the
// tenancy argument is the READER's account, used only for visibility.
type repoCaptainReader struct{ s *Server }

// Read resolves repo's partition (an error wraps
// errCaptainPartitionUnavailable), refuses a partition not visible to
// tenancy with errCaptainPartitionNotVisible WITHOUT reading the store, and
// otherwise reads the record in the repository's partition.
func (r repoCaptainReader) Read(ctx context.Context, tenancy *uuid.UUID, repo string) (*captain.Snapshot, error) {
	p, err := r.s.captainRepoPartition(ctx, repo)
	if err != nil {
		return nil, err
	}
	if !captainPartitionVisible(tenancy, p.AccountID) {
		return nil, errCaptainPartitionNotVisible
	}
	store := r.s.cfg.CaptainStore
	if store == nil {
		return nil, errors.New("captain store not configured")
	}
	return store.Read(ctx, p.AccountID, repo)
}

// captainPartitionKind renders a partition as "untenanted" or "account".
func captainPartitionKind(tenanted bool) string {
	if tenanted {
		return "account"
	}
	return "untenanted"
}

// writeCaptainPartitionMismatch writes 409 captain_partition_mismatch: the
// caller's partition (callerAccount, the identity's raw account) is not the
// repository's. The details carry NO account id; the remedy names the
// credential that writes in the repository's partition.
func (s *Server) writeCaptainPartitionMismatch(w http.ResponseWriter, r *http.Request, verb, repo, callerAccount string, p RepoPartition) {
	remedy := verb + " with an untenanted api token (one minted without a workspace account, for example your github: operator token)"
	if p.AccountID != nil {
		remedy = verb + " with a credential bound to the repository's workspace account (a Web UI session or an api token minted in that account)"
	}
	s.writeError(w, r, http.StatusConflict, "captain_partition_mismatch",
		"this repository's captain record lives in a different partition from the caller's credential, so "+verb+" is refused; "+remedy,
		map[string]any{
			"verb":                       verb,
			"repo":                       repo,
			"caller_partition":           captainPartitionKind(callerAccount != ""),
			"repository_partition":       captainPartitionKind(p.AccountID != nil),
			"repository_partition_basis": p.Basis,
			"remedy":                     remedy,
		})
}

// writeCaptainPartitionUnavailable writes 503 captain_partition_unavailable
// with a fixed message and no detail. The cause is logged, never served.
func (s *Server) writeCaptainPartitionUnavailable(w http.ResponseWriter, r *http.Request, repo string, cause error) {
	if cause != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "captain partition unavailable",
			slog.String("repo", repo), slog.String("error", cause.Error()))
	}
	s.writeError(w, r, http.StatusServiceUnavailable, "captain_partition_unavailable",
		"the repository's captain partition could not be resolved; retry shortly", nil)
}
