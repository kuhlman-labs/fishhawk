package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Captain repository-partition resolver, reader and refusal writers (#6207,
// Captain ruling D89 = C; captain_partition.go). No database: every branch
// of the resolver is driven through call-recording fakes, one test each.

// staticRepoPartitions is a RepoPartitionResolver over a fixed repo ->
// partition map, the seam later slices and the watch fixture reuse. A repo
// not in the map is untenanted (app_not_installed).
type staticRepoPartitions map[string]RepoPartition

func (m staticRepoPartitions) RepoPartition(_ context.Context, repo string) (RepoPartition, error) {
	if p, ok := m[repo]; ok {
		return p, nil
	}
	return RepoPartition{Basis: captainPartitionBasisAppNotInstalled}, nil
}

// erroringRepoPartitions fails every resolution.
type erroringRepoPartitions struct{ err error }

func (e erroringRepoPartitions) RepoPartition(context.Context, string) (RepoPartition, error) {
	return RepoPartition{}, e.err
}

// fakeRepoInstallations is the GitHub installation lookup fake.
type fakeRepoInstallations struct {
	mu    sync.Mutex
	calls int
	got   []forge.RepoRef
	id    int64
	err   error
	// block, when set, is waited on inside every call (after entered is
	// signalled), so a test can hold a resolution in flight.
	entered chan struct{}
	block   chan struct{}
}

func (f *fakeRepoInstallations) GetRepoInstallation(_ context.Context, repo forge.RepoRef) (int64, error) {
	f.mu.Lock()
	f.calls++
	f.got = append(f.got, repo)
	id, err := f.id, f.err
	f.mu.Unlock()
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.block != nil {
		<-f.block
	}
	return id, err
}

func (f *fakeRepoInstallations) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeGitLabStrict is the strict GitLab registry fake.
type fakeGitLabStrict struct {
	calls int
	inst  account.GitLabInstallation
	found bool
	err   error
}

func (f *fakeGitLabStrict) ResolveGitLabProjectStrict(context.Context, string) (account.GitLabInstallation, bool, error) {
	f.calls++
	return f.inst, f.found, f.err
}

// fakeGitLabLegacy satisfies GitLabInstallationResolver WITHOUT the strict
// lookup: it cannot tell ambiguity from not-found.
type fakeGitLabLegacy struct{}

func (fakeGitLabLegacy) ResolveGitLabProject(context.Context, string) (account.GitLabInstallation, bool, error) {
	return account.GitLabInstallation{}, false, nil
}

func (fakeGitLabLegacy) ResolveGitLabInstallationByRef(context.Context, string) (account.GitLabInstallation, bool, error) {
	return account.GitLabInstallation{}, false, nil
}

// fakeInstallationAccounts is the installation -> account fake.
type fakeInstallationAccounts struct {
	calls int
	gotID int64
	acct  string
	err   error
}

func (f *fakeInstallationAccounts) AccountIDForInstallation(_ context.Context, id int64) (string, error) {
	f.calls++
	f.gotID = id
	return f.acct, f.err
}

// fakeGitLabQueries backs a REAL account.GitLabProjectResolver.
type fakeGitLabQueries struct{ rows []accountdb.Installation }

func (q fakeGitLabQueries) ListGitLabInstallationsByProjectPath(context.Context, *string) ([]accountdb.Installation, error) {
	return q.rows, nil
}

func (q fakeGitLabQueries) GetInstallationByRef(context.Context, accountdb.GetInstallationByRefParams) (accountdb.Installation, error) {
	return accountdb.Installation{}, errors.New("not used")
}

const partitionTestRepo = "acme/widgets"

var (
	partitionAcctA = uuid.MustParse("00000000-0000-4000-8000-0000000000a1")
	partitionAcctB = uuid.MustParse("00000000-0000-4000-8000-0000000000b2")
)

// partitionClock is a settable test clock.
type partitionClock struct{ t time.Time }

func (c *partitionClock) now() time.Time { return c.t }

// newTestPartitions builds the production resolver over fakes directly.
func newTestPartitions(gh repoInstallationLookup, gl gitlabProjectStrictLookup, accts *fakeInstallationAccounts, clock *partitionClock) *installationRepoPartitions {
	r := &installationRepoPartitions{
		github: gh, gitlab: gl, now: clock.now, logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		cache: map[string]captainPartitionEntry{}, inflight: map[string]*captainPartitionCall{},
	}
	if accts != nil {
		r.accounts = accts
	}
	return r
}

func newPartitionClock() *partitionClock {
	return &partitionClock{t: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)}
}

func requirePartition(t *testing.T, got RepoPartition, err error, acct *uuid.UUID, basis string) {
	t.Helper()
	if err != nil {
		t.Fatalf("resolve error = %v, want %s", err, basis)
	}
	if got.Basis != basis || !captainPartitionSame(got.AccountID, acct) {
		t.Fatalf("partition = {%v, %s}, want {%v, %s}", got.AccountID, got.Basis, acct, basis)
	}
}

func TestRepoPartition_RegistryUnwiredMakesNoLookup(t *testing.T) {
	gh, gl := &fakeRepoInstallations{id: 42}, &fakeGitLabStrict{found: true, inst: account.GitLabInstallation{AccountID: partitionAcctA.String()}}
	r := newTestPartitions(gh, gl, nil, newPartitionClock())
	got, err := r.RepoPartition(context.Background(), partitionTestRepo)
	requirePartition(t, got, err, nil, captainPartitionBasisMappingUnwired)
	if gh.n() != 0 || gl.calls != 0 {
		t.Fatalf("lookups with no registry wired: github %d, gitlab %d; want 0 and 0", gh.n(), gl.calls)
	}
}

func TestRepoPartition_GitLabHitIsItsAccount(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	gl := &fakeGitLabStrict{found: true, inst: account.GitLabInstallation{AccountID: partitionAcctA.String()}}
	r := newTestPartitions(gh, gl, &fakeInstallationAccounts{acct: partitionAcctB.String()}, newPartitionClock())
	got, err := r.RepoPartition(context.Background(), "group/sub/project")
	requirePartition(t, got, err, &partitionAcctA, captainPartitionBasisInstallationAccount)
	if gh.n() != 0 {
		t.Fatalf("a registered gitlab project asked github %d times", gh.n())
	}
}

func TestRepoPartition_GitLabHitUnregistered(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	gl := &fakeGitLabStrict{found: true, inst: account.GitLabInstallation{AccountID: ""}}
	r := newTestPartitions(gh, gl, &fakeInstallationAccounts{acct: partitionAcctB.String()}, newPartitionClock())
	got, err := r.RepoPartition(context.Background(), partitionTestRepo)
	requirePartition(t, got, err, nil, captainPartitionBasisInstallationUnregistered)
	if gh.n() != 0 {
		t.Fatalf("a registered gitlab project asked github %d times", gh.n())
	}
}

func TestRepoPartition_GitLabErrorPropagates(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	gl := &fakeGitLabStrict{err: errors.New("registry down")}
	r := newTestPartitions(gh, gl, &fakeInstallationAccounts{acct: partitionAcctB.String()}, newPartitionClock())
	if _, err := r.RepoPartition(context.Background(), partitionTestRepo); err == nil || !strings.Contains(err.Error(), "registry down") {
		t.Fatalf("err = %v, want the gitlab registry error", err)
	}
	if gh.n() != 0 {
		t.Fatalf("a gitlab registry error fell through to github (%d calls)", gh.n())
	}
}

// TestRepoPartition_GitLabDuplicateRegistrationsFailClosed (C3): two gitlab
// installations registered for one project path are AMBIGUOUS, an error
// through the real registry, never a fall-through to GitHub.
func TestRepoPartition_GitLabDuplicateRegistrationsFailClosed(t *testing.T) {
	path := partitionTestRepo
	reg := account.NewGitLabProjectResolver(fakeGitLabQueries{rows: []accountdb.Installation{
		{AccountID: partitionAcctA, Provider: "gitlab", InstallationRef: "gitlab:1", ProjectPath: &path},
		{AccountID: partitionAcctB, Provider: "gitlab", InstallationRef: "gitlab:2", ProjectPath: &path},
	}})
	gh := &fakeRepoInstallations{id: 42}
	s := New(Config{GitLabInstallations: reg, InstallationAccounts: &fakeInstallationAccounts{acct: partitionAcctB.String()}})
	s.repoPartitions.github = gh
	_, err := s.captainRepoPartition(context.Background(), path)
	if !errors.Is(err, account.ErrGitLabProjectAmbiguous) || !errors.Is(err, errCaptainPartitionUnavailable) {
		t.Fatalf("err = %v, want ErrGitLabProjectAmbiguous wrapped as captain_partition_unavailable", err)
	}
	if gh.n() != 0 {
		t.Fatalf("an ambiguous gitlab project fell through to github (%d calls)", gh.n())
	}
}

func TestRepoPartition_GitLabRegistryWithoutStrictLookupFailsClosed(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	s := New(Config{GitLabInstallations: fakeGitLabLegacy{}, InstallationAccounts: &fakeInstallationAccounts{acct: partitionAcctA.String()}})
	s.repoPartitions.github = gh
	if _, err := s.captainRepoPartition(context.Background(), partitionTestRepo); !errors.Is(err, errCaptainPartitionUnavailable) {
		t.Fatalf("err = %v, want captain_partition_unavailable", err)
	}
	if gh.n() != 0 {
		t.Fatalf("a registry that cannot report ambiguity fell through to github (%d calls)", gh.n())
	}
}

// TestRepoPartition_WiredRegistryNilGitHubFailsClosed (C4): the registry is
// wired through New with NO GitHub client; the repository is NOT untenanted.
func TestRepoPartition_WiredRegistryNilGitHubFailsClosed(t *testing.T) {
	accts := &fakeInstallationAccounts{acct: partitionAcctA.String()}
	s := New(Config{InstallationAccounts: accts})
	p, err := s.captainRepoPartition(context.Background(), partitionTestRepo)
	if !errors.Is(err, errCaptainPartitionUnavailable) || p.Basis != "" || p.AccountID != nil {
		t.Fatalf("wired registry + nil github = {%v, %q}, %v; want an unavailable error, never untenanted", p.AccountID, p.Basis, err)
	}
	if accts.calls != 0 {
		t.Fatalf("registry asked %d times with no installation to look up", accts.calls)
	}
}

// TestRepoPartition_MalformedRepoIsAnError (C4): a repo that is not exactly
// owner/name, on a wired mapping, is an error and asks no forge.
func TestRepoPartition_MalformedRepoIsAnError(t *testing.T) {
	for _, repo := range []string{"widgets", "acme/", "/widgets", "acme/widgets/x", " acme/widgets", "acme/wid gets", ""} {
		gh := &fakeRepoInstallations{id: 42}
		r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: partitionAcctA.String()}, newPartitionClock())
		if p, err := r.RepoPartition(context.Background(), repo); err == nil {
			t.Fatalf("repo %q resolved {%v, %s}, want an error", repo, p.AccountID, p.Basis)
		}
		if gh.n() != 0 {
			t.Fatalf("repo %q asked github %d times", repo, gh.n())
		}
	}
}

func TestRepoPartition_AppNotInstalledIsUntenanted(t *testing.T) {
	gh := &fakeRepoInstallations{err: forge.ErrNotInstalled}
	accts := &fakeInstallationAccounts{acct: partitionAcctA.String()}
	r := newTestPartitions(gh, nil, accts, newPartitionClock())
	got, err := r.RepoPartition(context.Background(), partitionTestRepo)
	requirePartition(t, got, err, nil, captainPartitionBasisAppNotInstalled)
	if accts.calls != 0 {
		t.Fatalf("registry asked %d times for an app that is not installed", accts.calls)
	}
}

func TestRepoPartition_GitHubErrorPropagates(t *testing.T) {
	gh := &fakeRepoInstallations{err: errors.New("github 502")}
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: partitionAcctA.String()}, newPartitionClock())
	if _, err := r.RepoPartition(context.Background(), partitionTestRepo); err == nil || !strings.Contains(err.Error(), "github 502") {
		t.Fatalf("err = %v, want the github error", err)
	}
}

func TestRepoPartition_InstallationUnregistered(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: ""}, newPartitionClock())
	got, err := r.RepoPartition(context.Background(), partitionTestRepo)
	requirePartition(t, got, err, nil, captainPartitionBasisInstallationUnregistered)
}

func TestRepoPartition_RegistryErrorPropagates(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{err: errors.New("db down")}, newPartitionClock())
	if _, err := r.RepoPartition(context.Background(), partitionTestRepo); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("err = %v, want the registry error", err)
	}
}

func TestRepoPartition_NonUUIDAccountIsAnError(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: "not-a-uuid"}, newPartitionClock())
	if p, err := r.RepoPartition(context.Background(), partitionTestRepo); err == nil {
		t.Fatalf("non-UUID installation account resolved {%v, %s}, want an error", p.AccountID, p.Basis)
	}
	gl := &fakeGitLabStrict{found: true, inst: account.GitLabInstallation{AccountID: "not-a-uuid"}}
	r = newTestPartitions(gh, gl, &fakeInstallationAccounts{acct: partitionAcctA.String()}, newPartitionClock())
	if p, err := r.RepoPartition(context.Background(), partitionTestRepo); err == nil {
		t.Fatalf("non-UUID gitlab installation account resolved {%v, %s}, want an error", p.AccountID, p.Basis)
	}
}

func TestRepoPartition_MappedAccount(t *testing.T) {
	gh := &fakeRepoInstallations{id: 4242}
	accts := &fakeInstallationAccounts{acct: partitionAcctA.String()}
	r := newTestPartitions(gh, nil, accts, newPartitionClock())
	got, err := r.RepoPartition(context.Background(), partitionTestRepo)
	requirePartition(t, got, err, &partitionAcctA, captainPartitionBasisInstallationAccount)
	if len(gh.got) != 1 || gh.got[0] != (forge.RepoRef{Owner: "acme", Name: "widgets"}) || accts.gotID != 4242 {
		t.Fatalf("github asked %v, registry asked %d; want acme/widgets and 4242", gh.got, accts.gotID)
	}
}

func TestRepoPartition_CacheHitWithinTTLThenExpiry(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	clock := newPartitionClock()
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: partitionAcctA.String()}, clock)
	ctx := context.Background()
	if _, err := r.RepoPartition(ctx, partitionTestRepo); err != nil {
		t.Fatal(err)
	}
	clock.t = clock.t.Add(captainPartitionCacheTTL - time.Second)
	got, err := r.RepoPartition(ctx, partitionTestRepo)
	requirePartition(t, got, err, &partitionAcctA, captainPartitionBasisInstallationAccount)
	if gh.n() != 1 {
		t.Fatalf("github calls within the TTL = %d, want 1", gh.n())
	}
	clock.t = clock.t.Add(2 * time.Second)
	if _, err := r.RepoPartition(ctx, partitionTestRepo); err != nil {
		t.Fatal(err)
	}
	if gh.n() != 2 {
		t.Fatalf("github calls after the TTL = %d, want 2", gh.n())
	}
}

func TestRepoPartition_ErrorIsNotCached(t *testing.T) {
	gh := &fakeRepoInstallations{err: errors.New("github 502")}
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: partitionAcctA.String()}, newPartitionClock())
	ctx := context.Background()
	if _, err := r.RepoPartition(ctx, partitionTestRepo); err == nil {
		t.Fatal("first resolve: want the github error")
	}
	gh.mu.Lock()
	gh.err, gh.id = nil, 42
	gh.mu.Unlock()
	got, err := r.RepoPartition(ctx, partitionTestRepo)
	requirePartition(t, got, err, &partitionAcctA, captainPartitionBasisInstallationAccount)
	if gh.n() != 2 {
		t.Fatalf("github calls = %d, want 2 (the error was not cached)", gh.n())
	}
}

// TestRepoPartition_StaleGraceOnRefreshError (C9): a refresh error within one
// extra TTL serves the previous value with a WARN; past it the error stands.
func TestRepoPartition_StaleGraceOnRefreshError(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	clock := newPartitionClock()
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: partitionAcctA.String()}, clock)
	var logs bytes.Buffer
	r.logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := context.Background()
	if _, err := r.RepoPartition(ctx, partitionTestRepo); err != nil {
		t.Fatal(err)
	}
	gh.mu.Lock()
	gh.err = errors.New("github 502")
	gh.mu.Unlock()
	clock.t = clock.t.Add(captainPartitionCacheTTL + captainPartitionStaleGrace - time.Second)
	got, err := r.RepoPartition(ctx, partitionTestRepo)
	requirePartition(t, got, err, &partitionAcctA, captainPartitionBasisInstallationAccount)
	if gh.n() != 2 || !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "stale grace") {
		t.Fatalf("stale serve: github calls %d (want 2), log %q (want a WARN)", gh.n(), logs.String())
	}
	clock.t = clock.t.Add(2 * time.Second)
	if p, err := r.RepoPartition(ctx, partitionTestRepo); err == nil {
		t.Fatalf("past the stale grace a refresh error served {%v, %s}, want the error", p.AccountID, p.Basis)
	}
}

// TestRepoPartition_CacheIsBounded (C9): the cache never exceeds its cap and
// inserting into a full cache evicts the OLDEST resolution only.
func TestRepoPartition_CacheIsBounded(t *testing.T) {
	gh := &fakeRepoInstallations{id: 42}
	clock := newPartitionClock()
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: partitionAcctA.String()}, clock)
	ctx := context.Background()
	resolve := func(repo string) {
		t.Helper()
		clock.t = clock.t.Add(time.Millisecond)
		if _, err := r.RepoPartition(ctx, repo); err != nil {
			t.Fatal(err)
		}
	}
	resolve("acme/oldest")
	resolve("acme/second")
	for i := 2; i <= captainPartitionCacheMax; i++ { // one past the cap
		resolve(fmt.Sprintf("acme/r%d", i))
	}
	r.mu.Lock()
	n := len(r.cache)
	_, oldest := r.cache["acme/oldest"]
	_, second := r.cache["acme/second"]
	r.mu.Unlock()
	if n != captainPartitionCacheMax || oldest || !second {
		t.Fatalf("cache size %d (want %d), oldest kept %v (want false), second kept %v (want true)",
			n, captainPartitionCacheMax, oldest, second)
	}
}

// TestRepoPartition_ConcurrentMissesShareOneResolution (C9 singleflight).
func TestRepoPartition_ConcurrentMissesShareOneResolution(t *testing.T) {
	const n = 5
	gh := &fakeRepoInstallations{id: 42, entered: make(chan struct{}, n), block: make(chan struct{})}
	r := newTestPartitions(gh, nil, &fakeInstallationAccounts{acct: partitionAcctA.String()}, newPartitionClock())
	waited := make(chan struct{}, n)
	r.onWait = func() { waited <- struct{}{} }
	ctx := context.Background()
	results := make([]RepoPartition, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); results[0], errs[0] = r.RepoPartition(ctx, partitionTestRepo) }()
	<-gh.entered
	for i := 1; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); results[i], errs[i] = r.RepoPartition(ctx, partitionTestRepo) }(i)
	}
	for i := 1; i < n; i++ {
		select {
		case <-waited:
		case <-gh.entered:
			close(gh.block)
			wg.Wait()
			t.Fatalf("a concurrent miss started its own github call (calls %d), want one shared resolution", gh.n())
		case <-time.After(10 * time.Second):
			close(gh.block)
			t.Fatal("concurrent misses neither shared the resolution nor called github")
		}
	}
	close(gh.block)
	wg.Wait()
	for i := range results {
		requirePartition(t, results[i], errs[i], &partitionAcctA, captainPartitionBasisInstallationAccount)
	}
	if gh.n() != 1 {
		t.Fatalf("github calls = %d, want 1", gh.n())
	}
}

func TestCaptainPartitionVisible_TruthTable(t *testing.T) {
	a, b := partitionAcctA, partitionAcctB
	for _, tc := range []struct {
		name          string
		tenancy, part *uuid.UUID
		want          bool
	}{
		{"untenanted reader, untenanted partition", nil, nil, true},
		{"untenanted reader, account partition", nil, &a, true},
		{"tenanted reader, untenanted partition", &a, nil, true},
		{"tenanted reader, own account", &a, &a, true},
		{"tenanted reader, other account", &a, &b, false},
	} {
		if got := captainPartitionVisible(tc.tenancy, tc.part); got != tc.want {
			t.Errorf("%s: visible = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCaptainCallerPartitionSame(t *testing.T) {
	a, b := partitionAcctA, partitionAcctB
	for _, tc := range []struct {
		caller string
		part   *uuid.UUID
		want   bool
	}{
		{"", nil, true}, {"", &a, false}, {a.String(), nil, false},
		{a.String(), &a, true}, {a.String(), &b, false},
		// A malformed account is never read as untenanted.
		{"not-a-uuid", nil, false},
	} {
		if got := captainCallerPartitionSame(tc.caller, tc.part); got != tc.want {
			t.Errorf("caller %q partition %v: same = %v, want %v", tc.caller, tc.part, got, tc.want)
		}
	}
}

func TestCaptainRepoPartition_OverrideAndErrorWrap(t *testing.T) {
	s := New(Config{})
	p, err := s.captainRepoPartition(context.Background(), partitionTestRepo)
	requirePartition(t, p, err, nil, captainPartitionBasisMappingUnwired)
	s.cfg.RepoPartitions = staticRepoPartitions{partitionTestRepo: {AccountID: &partitionAcctA, Basis: captainPartitionBasisInstallationAccount}}
	p, err = s.captainRepoPartition(context.Background(), partitionTestRepo)
	requirePartition(t, p, err, &partitionAcctA, captainPartitionBasisInstallationAccount)
	cause := errors.New("forge down")
	s.cfg.RepoPartitions = erroringRepoPartitions{err: cause}
	if _, err := s.captainRepoPartition(context.Background(), partitionTestRepo); !errors.Is(err, errCaptainPartitionUnavailable) || !errors.Is(err, cause) {
		t.Fatalf("err = %v, want the cause wrapped as captain_partition_unavailable", err)
	}
}

// TestRepoCaptainReader_NotVisibleSkipsStore: a partition of another account
// is refused before the store is touched. The store is unwired, so reaching
// it would answer a different error.
func TestRepoCaptainReader_NotVisibleSkipsStore(t *testing.T) {
	s := New(Config{RepoPartitions: staticRepoPartitions{partitionTestRepo: {AccountID: &partitionAcctB, Basis: captainPartitionBasisInstallationAccount}}})
	_, err := repoCaptainReader{s: s}.Read(context.Background(), &partitionAcctA, partitionTestRepo)
	if !errors.Is(err, errCaptainPartitionNotVisible) {
		t.Fatalf("err = %v, want errCaptainPartitionNotVisible", err)
	}
}

func TestRepoCaptainReader_ResolutionErrorPropagates(t *testing.T) {
	s := New(Config{RepoPartitions: erroringRepoPartitions{err: errors.New("forge down")}})
	snap, err := repoCaptainReader{s: s}.Read(context.Background(), nil, partitionTestRepo)
	if snap != nil || !errors.Is(err, errCaptainPartitionUnavailable) {
		t.Fatalf("Read = %v, %v; want nil and captain_partition_unavailable (never vacant)", snap, err)
	}
}

func TestNewWatchCaptainReader_NilWhenStoreUnwired(t *testing.T) {
	if newWatchCaptainReader(nil) != nil {
		t.Fatal("newWatchCaptainReader(nil) must be nil (watch seats unverifiable)")
	}
	if s := New(Config{}); s.watchCaptainRead != nil {
		t.Fatal("New without a CaptainStore wired a watch captain reader")
	}
}

var uuidPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

func TestWriteCaptainPartitionMismatch_BothDirections(t *testing.T) {
	s := New(Config{})
	for _, tc := range []struct {
		name, caller          string
		part                  RepoPartition
		wantCaller, wantRepo  string
		wantRemedy, wantBasis string
	}{
		{"account caller, untenanted repository", partitionAcctA.String(),
			RepoPartition{Basis: captainPartitionBasisAppNotInstalled}, "account", "untenanted", "untenanted api token", captainPartitionBasisAppNotInstalled},
		{"untenanted caller, account repository", "",
			RepoPartition{AccountID: &partitionAcctA, Basis: captainPartitionBasisInstallationAccount}, "untenanted", "account",
			"credential bound to the repository's workspace account", captainPartitionBasisInstallationAccount},
	} {
		w := httptest.NewRecorder()
		s.writeCaptainPartitionMismatch(w, httptest.NewRequest("POST", "/v0/captain/claim", nil), "claim", partitionTestRepo, tc.caller, tc.part)
		var env struct {
			Error struct {
				Code    string         `json:"code"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		d := env.Error.Details
		if w.Code != http.StatusConflict || env.Error.Code != "captain_partition_mismatch" || d["verb"] != "claim" || d["repo"] != partitionTestRepo ||
			d["caller_partition"] != tc.wantCaller || d["repository_partition"] != tc.wantRepo ||
			d["repository_partition_basis"] != tc.wantBasis || !strings.Contains(d["remedy"].(string), tc.wantRemedy) {
			t.Fatalf("%s: %d %s", tc.name, w.Code, w.Body.String())
		}
		if uuidPattern.MatchString(w.Body.String()) {
			t.Fatalf("%s: the mismatch body carries an account id: %s", tc.name, w.Body.String())
		}
	}
}

func TestWriteCaptainPartitionUnavailable_FixedMessage(t *testing.T) {
	s := New(Config{})
	w := httptest.NewRecorder()
	s.writeCaptainPartitionUnavailable(w, httptest.NewRequest("GET", "/v0/captain", nil), partitionTestRepo, errors.New("secret forge detail"))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "captain_partition_unavailable") ||
		strings.Contains(w.Body.String(), "secret forge detail") {
		t.Fatalf("unavailable = %d %s", w.Code, w.Body.String())
	}
}

// --- handler level: watch-seat attach (C6 / C2) and the dispatch-hold clear (C2).

// requireNoWatchAttach asserts NOTHING was written by a refused attach: no
// seat, no watch_seat_attached row, no watch token, and no captain read.
func requireNoWatchAttach(t *testing.T, f *watchFixture, acct string) {
	t.Helper()
	if _, err := f.seats.GetLive(context.Background(), acct, watchTestRepo); !errors.Is(err, watchseat.ErrNotFound) {
		t.Fatalf("a refused attach left a live seat (err %v)", err)
	}
	if rows := f.aud.globalOf(auditWatchSeatAttached); len(rows) != 0 {
		t.Fatalf("a refused attach appended %d watch_seat_attached rows", len(rows))
	}
	if toks := f.allTokens("watch/" + watchTestRepo); len(toks) != 0 {
		t.Fatalf("a refused attach minted %d watch tokens", len(toks))
	}
	if f.capReads != 0 {
		t.Fatalf("a refused attach read the captain record %d times", f.capReads)
	}
}

// TestWatchSeatAttach_CallerPartitionMismatchRefused (C6): the repository is
// untenanted and the sitting captain attaches with a TENANTED bearer; the
// captain seam would admit it, so only the partition refusal stops it.
func TestWatchSeatAttach_CallerPartitionMismatchRefused(t *testing.T) {
	f := newWatchFixture(t)
	f.s.cfg.RepoPartitions = staticRepoPartitions{watchTestRepo: {Basis: captainPartitionBasisAppNotInstalled}}
	w := f.do("POST", "/v0/watch-seats", f.captainBearer(testOperatorAccountID), watchAttachBody)
	requireWatchStatus(t, w, http.StatusConflict, "captain_partition_mismatch")
	if !strings.Contains(w.Body.String(), `"caller_partition":"account"`) || !strings.Contains(w.Body.String(), `"verb":"watch_seat_attach"`) {
		t.Fatalf("mismatch body = %s", w.Body.String())
	}
	requireNoWatchAttach(t, f, testOperatorAccountID)
}

// TestWatchSeatAttach_UntenantedCallerOnAccountRepositoryRefused (C6, the
// other direction): an untenanted bearer on an account-mapped repository.
func TestWatchSeatAttach_UntenantedCallerOnAccountRepositoryRefused(t *testing.T) {
	f := newWatchFixture(t)
	f.s.cfg.RepoPartitions = staticRepoPartitions{watchTestRepo: {AccountID: &partitionAcctA, Basis: captainPartitionBasisInstallationAccount}}
	w := f.do("POST", "/v0/watch-seats", f.captainBearer(""), watchAttachBody)
	requireWatchStatus(t, w, http.StatusConflict, "captain_partition_mismatch")
	requireNoWatchAttach(t, f, "")
}

// TestWatchSeatAttach_ResolutionFailureRefused (C2): a resolution failure is
// 503 captain_partition_unavailable with no seat, no row, no token.
func TestWatchSeatAttach_ResolutionFailureRefused(t *testing.T) {
	f := newWatchFixture(t)
	f.s.cfg.RepoPartitions = erroringRepoPartitions{err: errors.New("forge down")}
	w := f.do("POST", "/v0/watch-seats", f.captainBearer(testOperatorAccountID), watchAttachBody)
	requireWatchStatus(t, w, http.StatusServiceUnavailable, "captain_partition_unavailable")
	requireNoWatchAttach(t, f, testOperatorAccountID)
}

// TestWatchSeatAttach_SamePartitionAdmitted (D3): the fixture's own mapping
// puts the attacher in the repository partition.
func TestWatchSeatAttach_SamePartitionAdmitted(t *testing.T) {
	f := newWatchFixture(t)
	w := f.do("POST", "/v0/watch-seats", f.captainBearer(testOperatorAccountID), watchAttachBody)
	requireWatchStatus(t, w, http.StatusCreated, "")
}

// clearAuthorityIdentity is a forge-verified write:approvals human.
func clearAuthorityIdentity(acct string) Identity {
	return Identity{Subject: "github:captain", TokenID: uuid.NewString(), Scopes: []string{"write:approvals"}, AccountID: acct}
}

// TestDispatchHoldClear_ResolutionFailureRefused (C2): the sitting-captain
// leg's partition-resolution failure refuses 503
// captain_partition_unavailable before any other leg, never "not met".
func TestDispatchHoldClear_ResolutionFailureRefused(t *testing.T) {
	s := New(Config{RepoPartitions: erroringRepoPartitions{err: errors.New("forge down")}})
	s.watchCaptainRead = newWatchCaptainReader(repoCaptainReader{s: s})
	runRow := &run.Run{ID: uuid.New(), Repo: partitionTestRepo}
	auth, ref := s.dispatchHoldClearAuthority(context.Background(), clearAuthorityIdentity(""), runRow)
	if auth != nil || ref == nil || ref.Status != http.StatusServiceUnavailable || ref.Code != "captain_partition_unavailable" {
		t.Fatalf("clear authority = %+v, %+v; want 503 captain_partition_unavailable", auth, ref)
	}
}

// TestDispatchHoldClear_ForeignPartitionLegNotMet: a repository partition of
// another account than the caller's is not read and the leg is not met.
func TestDispatchHoldClear_ForeignPartitionLegNotMet(t *testing.T) {
	s := New(Config{RepoPartitions: staticRepoPartitions{partitionTestRepo: {AccountID: &partitionAcctB, Basis: captainPartitionBasisInstallationAccount}}})
	s.watchCaptainRead = newWatchCaptainReader(repoCaptainReader{s: s})
	runRow := &run.Run{ID: uuid.New(), Repo: partitionTestRepo, AccountID: partitionAcctA.String()}
	auth, ref := s.dispatchHoldClearAuthority(context.Background(), clearAuthorityIdentity(partitionAcctA.String()), runRow)
	if auth != nil || ref == nil {
		t.Fatalf("clear authority = %+v, %+v; want a refusal", auth, ref)
	}
	legs, _ := json.Marshal(ref.Details["legs"])
	if !strings.Contains(string(legs), `"leg":"sitting_captain","result":"not_met","basis":"captain_partition_not_visible"`) {
		t.Fatalf("legs = %s, want the sitting-captain leg not met on captain_partition_not_visible", legs)
	}
}
