package server

// merge_queue_depth.go resolves a base's EFFECTIVE merge-train depth (ADR-150
// D1, #5645). It gathers D1's inputs — the declared depth and merge_method from
// the run's admission spec, the forge family, the base's up-to-date
// requirement (a cached forge read), and the D6 stop and D1 capability outcome
// from the TrainStore — and hands them to the pure mergequeue.ResolveDepth.
// Every unreadable input fails closed to depth 1 with a named reason. The
// production callers are the merge-queue read (mergeQueueBaseViewFor,
// merge_queue_read.go, ADR-150 D8 #5651), which resolves for the head-of-line
// entry's run, and the candidate-building child (#5648) once it lands.
// docs/merge-queue.md § "Effective train depth" is the contract.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// Protection-read cache lifetimes: a successful read is reused for 5 minutes, a
// failed one for 30 seconds, following the default-branch resolver's split
// TTLs. ADR-150 sets no value.
const (
	trainProtectionCacheTTL         = 5 * time.Minute
	trainProtectionNegativeCacheTTL = 30 * time.Second
)

// trainProtectionReader is the base up-to-date requirement read, satisfied by
// *githubclient.Client.
type trainProtectionReader interface {
	ReadBaseUpToDateRequirement(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, branch string) (githubclient.UpToDateRequirement, error)
}

// trainDepthStateReader is the subset of mergequeue.TrainStore the resolver
// reads.
type trainDepthStateReader interface {
	Train(ctx context.Context, base mergequeue.Base) (mergequeue.Train, bool, error)
	CapabilityOutcome(ctx context.Context, accountID, repo string) (mergequeue.CapabilityReading, bool, error)
}

// noTrainDepthState is the state reader for a store without TrainStore: no
// train and no capability outcome, so it never clamps.
type noTrainDepthState struct{}

func (noTrainDepthState) Train(context.Context, mergequeue.Base) (mergequeue.Train, bool, error) {
	return mergequeue.Train{}, false, nil
}

func (noTrainDepthState) CapabilityOutcome(context.Context, string, string) (mergequeue.CapabilityReading, bool, error) {
	return mergequeue.CapabilityReading{}, false, nil
}

// trainDepthStateReaderFor type-asserts store's TrainStore capability and
// otherwise returns noTrainDepthState.
func trainDepthStateReaderFor(store mergequeue.Store) trainDepthStateReader {
	if ts, ok := store.(mergequeue.TrainStore); ok {
		return ts
	}
	return noTrainDepthState{}
}

// trainProtectionCacheKey keys the protection cache by base AND the credential
// scope the read used, so one base read under two installations is two
// entries.
type trainProtectionCacheKey struct {
	base  mergequeue.Base
	scope string
}

type trainProtectionCacheEntry struct {
	req        githubclient.UpToDateRequirement
	unreadable bool
	expires    time.Time
	// started is the start stamp of the forge read that produced the entry:
	// the resolver's fill sequence taken under mu immediately before the read
	// began. store keeps an entry whose read started later than an arriving
	// one, so overlapping fills resolve to the NEWEST read (#5648).
	started uint64
}

// trainDepthResolver gathers D1's inputs and evaluates them.
type trainDepthResolver struct {
	protection trainProtectionReader
	state      trainDepthStateReader
	now        func() time.Time
	logger     *slog.Logger

	mu    sync.Mutex
	cache map[trainProtectionCacheKey]trainProtectionCacheEntry
	// fillSeq stamps each forge read's start (guarded by mu). A counter, not
	// a clock reading: two reads that start in the same clock tick still
	// order strictly.
	fillSeq uint64
}

func newTrainDepthResolver(protection trainProtectionReader, state trainDepthStateReader, now func() time.Time, logger *slog.Logger) *trainDepthResolver {
	if state == nil {
		state = noTrainDepthState{}
	}
	if now == nil {
		now = time.Now
	}
	return &trainDepthResolver{protection: protection, state: state, now: now, logger: logger,
		cache: map[trainProtectionCacheKey]trainProtectionCacheEntry{}}
}

// trainDepthRequest is one resolution's inputs, derived from the run whose
// admission spec carries the declaration.
type trainDepthRequest struct {
	Base mergequeue.Base
	// Spec is the run's admission spec; empty means declared 1.
	Spec []byte
	// InstallationRef names the forge family (observationForgeID).
	InstallationRef *string
	// Scope is the protection-read credential (mergeObservationScope).
	Scope forge.CredentialScope
	// RunMismatch: the run is not on Base's repository or account, so no
	// forge read is made and the protection is unreadable.
	RunMismatch bool
}

// trainDepthRequestForRun builds base's request from runRow. A run whose
// repository or account differs from base's is a mismatch: with a declared
// depth above 1 it is protection_unreadable. A nil run carries no spec, so it
// declares nothing and Resolve returns (1, nil) on the fast path; it is still
// marked a mismatch so no forge read can ever be made from it.
func trainDepthRequestForRun(base mergequeue.Base, runRow *run.Run) trainDepthRequest {
	if runRow == nil {
		return trainDepthRequest{Base: base, RunMismatch: true}
	}
	return trainDepthRequest{
		Base:            base,
		Spec:            runRow.WorkflowSpec,
		InstallationRef: runRow.InstallationRef,
		Scope:           mergeObservationScope(runRow),
		RunMismatch:     runRow.Repo != base.Repo || runRow.AccountID != base.AccountID,
	}
}

// Resolve returns req.Base's effective depth. It never fails: every input it
// cannot read clamps to depth 1 with a named reason.
func (r *trainDepthResolver) Resolve(ctx context.Context, req trainDepthRequest) mergequeue.EffectiveDepth {
	in := mergequeue.DepthInputs{Declared: spec.DefaultMergeQueueDepth}
	if len(req.Spec) > 0 {
		parsed, err := spec.ParseBytes(req.Spec)
		if err != nil {
			in.DeclarationUnreadable = true
			return mergequeue.ResolveDepth(in)
		}
		in.Declared = parsed.DeclaredMergeQueueDepth()
		in.MergeMethodRebase = parsed.MergeMethod == spec.MergeMethodRebase
	}
	// ADR-150 D1: an undeclared or depth-1 repository changes nothing, so no
	// forge or train-state read is made.
	if in.Declared <= 1 {
		return mergequeue.ResolveDepth(in)
	}

	forgeID := observationForgeID(req.InstallationRef)
	in.ForgeUnsupported = forgeID != observationForgeGitHub
	if !in.ForgeUnsupported {
		r.readProtection(ctx, req, &in)
	}
	r.readTrainState(ctx, req.Base, &in)
	return mergequeue.ResolveDepth(in)
}

// readProtection fills in's up-to-date requirement from the cached forge read,
// or marks it unreadable.
func (r *trainDepthResolver) readProtection(ctx context.Context, req trainDepthRequest, in *mergequeue.DepthInputs) {
	owner, name, repoOK := splitRepoFullName(req.Base.Repo)
	if req.RunMismatch || r.protection == nil || req.Scope.IsZero() || !repoOK {
		in.ProtectionUnreadable = true
		return
	}
	key := trainProtectionCacheKey{base: req.Base, scope: req.Scope.Ref()}
	r.mu.Lock()
	e, ok := r.cache[key]
	if ok && r.now().Before(e.expires) {
		r.mu.Unlock()
		applyTrainProtection(e, in)
		return
	}
	r.fillSeq++
	started := r.fillSeq
	r.mu.Unlock()

	got, err := r.protection.ReadBaseUpToDateRequirement(ctx, req.Scope,
		forge.RepoRef{Owner: owner, Name: name}, req.Base.BaseRef)
	if err != nil {
		in.ProtectionUnreadable = true
		// The caller's own cancellation says nothing about the base: never
		// cache it.
		if ctx.Err() != nil {
			return
		}
		e = trainProtectionCacheEntry{unreadable: true, expires: r.now().Add(trainProtectionNegativeCacheTTL), started: started}
		if r.logger != nil {
			r.logger.Warn("merge train: base protection unreadable; depth clamps to 1",
				"repo", req.Base.Repo, "base_ref", req.Base.BaseRef, "error", err)
		}
	} else {
		e = trainProtectionCacheEntry{req: got, expires: r.now().Add(trainProtectionCacheTTL), started: started}
		applyTrainProtection(e, in)
	}
	r.store(key, e)
}

func applyTrainProtection(e trainProtectionCacheEntry, in *mergequeue.DepthInputs) {
	if e.unreadable {
		in.ProtectionUnreadable = true
		return
	}
	in.ClassicStrict = e.req.ClassicStrict
	in.RulesetStrict = e.req.RulesetStrict
	in.MergeQueueRule = e.req.MergeQueueRule
}

// store records e under key and prunes expired entries. Concurrent misses on
// one key may each read (no single-flight), and their reads can return out of
// order: an arriving entry whose read STARTED before the stored entry's read
// is dropped, so an older fill never overwrites a newer result (#5648). The
// comparison runs before pruning, so an older read also never revives a key
// whose newer entry has just expired; the next Resolve reads afresh. The
// caller still applies its own read to its own answer.
func (r *trainDepthResolver) store(key trainProtectionCacheKey, e trainProtectionCacheEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.cache[key]
	keep := ok && cur.started > e.started
	now := r.now()
	for k, old := range r.cache {
		if !now.Before(old.expires) {
			delete(r.cache, k)
		}
	}
	if keep {
		return
	}
	r.cache[key] = e
}

// readTrainState fills in's stop and capability clamps from the TrainStore.
// The store keeps only the newest capability outcome, so a newer present lifts
// an absent. Not found is not clamped; either read's error is
// train_state_unreadable.
func (r *trainDepthResolver) readTrainState(ctx context.Context, base mergequeue.Base, in *mergequeue.DepthInputs) {
	train, found, err := r.state.Train(ctx, base)
	if err != nil {
		in.TrainStateUnreadable = true
	} else if found && train.Stopped {
		in.Stopped = true
	}
	reading, found, err := r.state.CapabilityOutcome(ctx, base.AccountID, base.Repo)
	if err != nil {
		in.TrainStateUnreadable = true
	} else if found && reading.Outcome == mergequeue.CapabilityAbsent {
		in.CapabilityAbsent = true
	}
}
