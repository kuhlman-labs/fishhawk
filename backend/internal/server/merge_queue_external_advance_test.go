package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergeoutcome"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// --- fakes ---

const (
	extAdvTip  = "1111111111111111111111111111111111111111"
	extAdvHead = "h1"
)

var errExtAdvRead = errors.New("read failed")

type extAdvFakeStore struct {
	mu        sync.Mutex
	owned     []mergequeue.Base
	ownErr    error
	windows   []mergequeue.MergeWindow
	winErr    error
	recorded  map[mergequeue.Base]bool
	preErr    error
	recordErr error
	reqs      []mergequeue.ExternalAdvanceRequest
	// blockOwn / blockWin make that pre-scan read block until its context
	// is done; every pre-scan read honours its context.
	blockOwn, blockWin bool
	// winBudget is the deadline budget the window read saw at its start.
	winBudget time.Duration
	// dispatched names the bases carrying a Fishhawk dispatch claim within
	// the look-back; dispatchErr fails that read.
	dispatched  map[mergequeue.Base]bool
	dispatchErr error
	dispatchLag time.Duration
}

func (f *extAdvFakeStore) RecordExternalAdvance(_ context.Context, req mergequeue.ExternalAdvanceRequest) (mergequeue.ExternalAdvance, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return mergequeue.ExternalAdvance{}, false, f.recordErr
	}
	if f.recorded[req.Base] {
		return mergequeue.ExternalAdvance{}, false, nil
	}
	if f.recorded == nil {
		f.recorded = map[mergequeue.Base]bool{}
	}
	f.recorded[req.Base] = true
	f.reqs = append(f.reqs, req)
	return mergequeue.ExternalAdvance{}, true, nil
}

func (f *extAdvFakeStore) ExternalAdvanceRecorded(_ context.Context, b mergequeue.Base, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recorded[b], f.preErr
}

func (f *extAdvFakeStore) ExternalAdvancesForBase(context.Context, mergequeue.Base, int) ([]mergequeue.ExternalAdvance, error) {
	return []mergequeue.ExternalAdvance{}, nil
}

func (f *extAdvFakeStore) OwnedBasesForRef(ctx context.Context, _, _ string) ([]mergequeue.Base, error) {
	if f.blockOwn {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.owned, f.ownErr
}

func (f *extAdvFakeStore) MergeWindowsForAdvance(ctx context.Context, _, _, _ string) ([]mergequeue.MergeWindow, error) {
	if dl, ok := ctx.Deadline(); ok {
		f.winBudget = time.Until(dl)
	}
	if f.blockWin {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.windows, f.winErr
}

func (f *extAdvFakeStore) ExternalAdvanceDispatchWithin(_ context.Context, b mergequeue.Base, within time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dispatchLag = within
	return f.dispatched[b], f.dispatchErr
}

func (f *extAdvFakeStore) Pool() *pgxpool.Pool { return nil }

func (f *extAdvFakeStore) records() []mergequeue.ExternalAdvanceRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mergequeue.ExternalAdvanceRequest(nil), f.reqs...)
}

type extAdvFakeForge struct {
	refs    []forge.PullRequestRef
	listErr error
	prs     map[int]*forge.PullRequest
	getErr  map[int]error
	block   bool // every read blocks until ctx is done
	calls   atomic.Int32
}

func (f *extAdvFakeForge) ListPullRequestsForCommit(ctx context.Context, _ forge.CredentialScope, _ forge.RepoRef, _ string) ([]forge.PullRequestRef, error) {
	f.calls.Add(1)
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.refs, f.listErr
}

func (f *extAdvFakeForge) GetPullRequest(ctx context.Context, _ forge.CredentialScope, _ forge.RepoRef, n int) (*forge.PullRequest, error) {
	f.calls.Add(1)
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.getErr[n]; err != nil {
		return nil, err
	}
	if pr, ok := f.prs[n]; ok {
		return pr, nil
	}
	return nil, errors.New("not found")
}

// extAdvFakeRuns honours Limit/Offset and keeps rows whose account equals the
// filter's OR is empty, as run.ListRunsFilter.AccountID does.
type extAdvFakeRuns struct {
	runs  []*run.Run
	err   error
	pages int
}

func (f *extAdvFakeRuns) ListRuns(_ context.Context, flt run.ListRunsFilter) ([]*run.Run, error) {
	f.pages++
	if f.err != nil {
		return nil, f.err
	}
	var keep []*run.Run
	for _, r := range f.runs {
		if flt.AccountID == "" || r.AccountID == flt.AccountID || r.AccountID == "" {
			keep = append(keep, r)
		}
	}
	if flt.Offset >= len(keep) {
		return nil, nil
	}
	end := min(flt.Offset+flt.Limit, len(keep))
	return keep[flt.Offset:end], nil
}

type extAdvFakeClaims struct {
	claims map[uuid.UUID]mergequeue.DispatchClaim
	errs   map[uuid.UUID]error
}

func (f *extAdvFakeClaims) MergeDispatch(_ context.Context, id uuid.UUID) (mergequeue.DispatchClaim, bool, error) {
	if err := f.errs[id]; err != nil {
		return mergequeue.DispatchClaim{}, false, err
	}
	c, ok := f.claims[id]
	return c, ok, nil
}

type extAdvFakeSettled struct {
	rows map[uuid.UUID]int
	errs map[uuid.UUID]error
}

func (f *extAdvFakeSettled) ListForRunByCategory(_ context.Context, id uuid.UUID, cat string) ([]*audit.Entry, error) {
	if cat != categoryMergeDispatchSettled {
		return nil, errors.New("unexpected category " + cat)
	}
	if err := f.errs[id]; err != nil {
		return nil, err
	}
	return make([]*audit.Entry, f.rows[id]), nil
}

// extAdvLog is a goroutine-safe captured log.
type extAdvLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *extAdvLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *extAdvLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// requireWarn asserts a WARN line containing msg that names repo, ref and tip.
func (l *extAdvLog) requireWarn(t *testing.T, msg string) {
	t.Helper()
	for _, line := range strings.Split(l.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, msg) && strings.Contains(line, "repo=x/y") &&
			strings.Contains(line, "ref=main") && strings.Contains(line, "tip="+extAdvTip) {
			return
		}
	}
	t.Fatalf("no WARN %q naming repo, ref and tip in:\n%s", msg, l.String())
}

// --- fixture ---

type extAdvFixture struct {
	t       *testing.T
	store   *extAdvFakeStore
	forge   *extAdvFakeForge
	runs    *extAdvFakeRuns
	claims  *extAdvFakeClaims
	settled *extAdvFakeSettled
	log     *extAdvLog
	o       *externalAdvanceObserver
	push    *mergeoutcome.PushEvent
}

var extAdvAcctA = uuid.NewString()

func extAdvBaseIn(acct string) mergequeue.Base {
	return mergequeue.Base{AccountID: acct, Repo: "x/y", BaseRef: "main"}
}

// newExtAdvFixture: account A owns x/y main; the tip is PR 7 merged by alice
// at head h1, listed by the forge; the push sender is alice. No run.
func newExtAdvFixture(t *testing.T) *extAdvFixture {
	t.Helper()
	f := &extAdvFixture{t: t,
		store: &extAdvFakeStore{owned: []mergequeue.Base{extAdvBaseIn(extAdvAcctA)}},
		forge: &extAdvFakeForge{refs: []forge.PullRequestRef{{Number: 7}},
			prs: map[int]*forge.PullRequest{7: {Merged: true, MergeCommitSHA: extAdvTip, MergedBy: "alice", HeadSHA: extAdvHead}}},
		runs:    &extAdvFakeRuns{},
		claims:  &extAdvFakeClaims{claims: map[uuid.UUID]mergequeue.DispatchClaim{}, errs: map[uuid.UUID]error{}},
		settled: &extAdvFakeSettled{rows: map[uuid.UUID]int{}, errs: map[uuid.UUID]error{}},
		log:     &extAdvLog{},
		push: &mergeoutcome.PushEvent{Ref: "refs/heads/main", Before: "b0", After: extAdvTip, FullName: "x/y",
			HTMLURL: "https://github.com/x/y", InstallationID: 9, SenderLogin: "alice"},
	}
	f.o = &externalAdvanceObserver{store: f.store, forge: f.forge, runs: f.runs, claims: f.claims, settled: f.settled,
		logger: slog.New(slog.NewTextHandler(f.log, nil)), slots: make(chan struct{}, 4), evidenceBudget: 5 * time.Second}
	return f
}

// addRun seeds a run on PR 7 in acct.
func (f *extAdvFixture) addRun(acct string) uuid.UUID {
	id := uuid.New()
	f.runs.runs = append(f.runs.runs, &run.Run{ID: id, AccountID: acct})
	return id
}

func (f *extAdvFixture) claim(id uuid.UUID, path string, state mergequeue.DispatchState, head string) {
	f.claims.claims[id] = mergequeue.DispatchClaim{RunID: id, Path: path, State: state, HeadSHA: head}
}

// observe routes the push and waits for the detached observation.
func (f *extAdvFixture) observe() []mergequeue.ExternalAdvanceRequest {
	f.t.Helper()
	f.o.route(context.Background(), f.push, "d-1")
	pushObservers.Wait()
	return f.store.records()
}

// one asserts exactly one record with attribution and basis.
func (f *extAdvFixture) one(att mergequeue.Attribution, basis mergequeue.AttributionBasis) mergequeue.ExternalAdvanceRequest {
	f.t.Helper()
	recs := f.observe()
	if len(recs) != 1 {
		f.t.Fatalf("records = %d (%+v), want 1", len(recs), recs)
	}
	if recs[0].Attribution != att || recs[0].Basis != basis {
		f.t.Fatalf("record = %s/%s, want %s/%s", recs[0].Attribution, recs[0].Basis, att, basis)
	}
	return recs[0]
}

// --- attribution: one test per branch and failure mode ---

func TestAttributeBaseAdvance_ExternalByMergedBy(t *testing.T) {
	f := newExtAdvFixture(t)
	f.push.SenderLogin = "web-flow"
	r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy)
	if r.Actor != "alice" || r.PRNumber != 7 || r.PRURL != "https://github.com/x/y/pull/7" || r.PushedCommitSHA != "" ||
		r.AttributedRunID != nil || r.PriorTipSHA != "b0" || r.DeliveryID != "d-1" {
		t.Fatalf("record = %+v", r)
	}
}

func TestAttributeBaseAdvance_ExternalByPushSender(t *testing.T) {
	f := newExtAdvFixture(t)
	f.forge.refs, f.forge.prs = nil, nil // a direct push: no PR
	r := f.one(mergequeue.AttributionExternal, mergequeue.BasisPushSender)
	if r.Actor != "alice" || r.PRNumber != 0 || r.PushedCommitSHA != extAdvTip {
		t.Fatalf("record = %+v, want the direct push naming pushed_commit_sha", r)
	}
	// A confirmed PR without merged_by falls back to the sender too.
	g := newExtAdvFixture(t)
	g.forge.prs[7].MergedBy = ""
	if r := g.one(mergequeue.AttributionExternal, mergequeue.BasisPushSender); r.PRNumber != 7 {
		t.Fatalf("record = %+v", r)
	}
}

// TestAttributeBaseAdvance_LaggingAssociationAfterFishhawkDispatchIsUnknown
// (#5721 concern 7625408f): a Fishhawk queue landing on a rebase-merged tip
// whose commit->PR association lags (no listed PR, no subject pointer, the
// bot as sender) while a queue dispatch claim stands on the base is
// unknown/pr_association_missing, never external. A failed dispatch read is
// unknown/claim_unreadable. With no claim on the base the push stays
// external/push_sender (TestAttributeBaseAdvance_ExternalByPushSender).
func TestAttributeBaseAdvance_LaggingAssociationAfterFishhawkDispatchIsUnknown(t *testing.T) {
	f := newExtAdvFixture(t)
	f.forge.refs, f.forge.prs = nil, nil
	f.push.SenderLogin, f.push.HeadCommitMessage = "fishhawk-dev[bot]", "feat: widgets"
	f.store.dispatched = map[mergequeue.Base]bool{extAdvBaseIn(extAdvAcctA): true}
	r := f.one(mergequeue.AttributionUnknown, mergequeue.BasisPRAssociationMissing)
	if r.PRNumber != 0 || r.PushedCommitSHA != extAdvTip || r.AttributedRunID != nil || r.Actor != "fishhawk-dev[bot]" {
		t.Fatalf("record = %+v, want the pushed commit with no PR or run", r)
	}
	if f.store.dispatchLag != externalAdvanceAssociationLag {
		t.Fatalf("dispatch look-back = %v, want %v", f.store.dispatchLag, externalAdvanceAssociationLag)
	}
	g := newExtAdvFixture(t)
	g.forge.refs, g.forge.prs = nil, nil
	g.store.dispatchErr = errExtAdvRead
	g.one(mergequeue.AttributionUnknown, mergequeue.BasisClaimUnreadable)
}

func TestAttributeBaseAdvance_NoActorIsUnknown(t *testing.T) {
	f := newExtAdvFixture(t)
	f.forge.refs, f.forge.prs = nil, nil
	f.push.SenderLogin = ""
	f.one(mergequeue.AttributionUnknown, mergequeue.BasisNoActor)
}

func TestAttributeBaseAdvance_PREvidenceUnreadableIsUnknown(t *testing.T) {
	f := newExtAdvFixture(t)
	f.forge.refs, f.forge.listErr = nil, errExtAdvRead // no message fallback either
	f.one(mergequeue.AttributionUnknown, mergequeue.BasisPREvidenceUnreadable)
	g := newExtAdvFixture(t)
	g.o.forge = nil
	g.one(mergequeue.AttributionUnknown, mergequeue.BasisPREvidenceUnreadable)
}

func TestAttributeBaseAdvance_RunsUnreadableIsUnknown(t *testing.T) {
	f := newExtAdvFixture(t)
	f.runs.err = errExtAdvRead
	f.one(mergequeue.AttributionUnknown, mergequeue.BasisRunsUnreadable)
}

func TestAttributeBaseAdvance_ClaimUnreadableIsUnknown(t *testing.T) {
	f := newExtAdvFixture(t)
	f.claims.errs[f.addRun(extAdvAcctA)] = errExtAdvRead
	f.one(mergequeue.AttributionUnknown, mergequeue.BasisClaimUnreadable)
}

func TestAttributeBaseAdvance_SettledUnreadableIsUnknown(t *testing.T) {
	f := newExtAdvFixture(t)
	f.settled.errs[f.addRun(extAdvAcctA)] = errExtAdvRead
	f.one(mergequeue.AttributionUnknown, mergequeue.BasisSettledUnreadable)
}

// TestAttributeBaseAdvance_EvidenceTimeoutIsUnknown: a forge that outlives
// the evidence deadline still records, as unknown/evidence_timeout.
func TestAttributeBaseAdvance_EvidenceTimeoutIsUnknown(t *testing.T) {
	f := newExtAdvFixture(t)
	f.forge.block = true
	f.o.evidenceBudget = 50 * time.Millisecond
	f.one(mergequeue.AttributionUnknown, mergequeue.BasisEvidenceTimeout)
}

func TestAttributeBaseAdvance_QueueLandingWritesNothing(t *testing.T) {
	f := newExtAdvFixture(t)
	f.claim(f.addRun(extAdvAcctA), mergequeue.DispatchPathQueue, mergequeue.DispatchDispatched, extAdvHead)
	if recs := f.observe(); len(recs) != 0 {
		t.Fatalf("queue landing recorded %+v, want nothing", recs)
	}
}

func TestAttributeBaseAdvance_QueueClaimOtherHeadStillDispatchedIsRecorded(t *testing.T) {
	f := newExtAdvFixture(t)
	id := f.addRun(extAdvAcctA)
	f.claim(id, mergequeue.DispatchPathQueue, mergequeue.DispatchDispatched, "h0")
	r := f.one(mergequeue.AttributionFishhawk, mergequeue.BasisQueueClaimOtherHead)
	if r.AttributedRunID == nil || *r.AttributedRunID != id || r.Actor != "alice" {
		t.Fatalf("record = %+v, want run %s and the forge merger", r, id)
	}
}

func TestAttributeBaseAdvance_DispatchFailedQueueClaimBreakGlassIsRecorded(t *testing.T) {
	f := newExtAdvFixture(t)
	f.claim(f.addRun(extAdvAcctA), mergequeue.DispatchPathQueue, mergequeue.DispatchFailed, extAdvHead)
	f.one(mergequeue.AttributionFishhawk, mergequeue.BasisQueueClaimDispatchFailed)
}

func TestAttributeBaseAdvance_OtherPathClaimIsFishhawk(t *testing.T) {
	f := newExtAdvFixture(t)
	f.claim(f.addRun(extAdvAcctA), mergequeue.DispatchPathInline, mergequeue.DispatchDispatched, extAdvHead)
	f.one(mergequeue.AttributionFishhawk, mergequeue.BasisDispatchClaim)
}

// TestAttributeBaseAdvance_LateLandingAfterReleaseIsFishhawk (CF1): run R has
// NO current claim (released), only merge_dispatch_settled history; merged_by
// and the sender are alice, so matching current claims alone falls through to
// external.
func TestAttributeBaseAdvance_LateLandingAfterReleaseIsFishhawk(t *testing.T) {
	f := newExtAdvFixture(t)
	id := f.addRun(extAdvAcctA)
	f.settled.rows[id] = 1
	r := f.one(mergequeue.AttributionFishhawk, mergequeue.BasisDispatchSettled)
	if r.AttributedRunID == nil || *r.AttributedRunID != id {
		t.Fatalf("record = %+v, want run %s", r, id)
	}
}

func TestAttributeBaseAdvance_FishhawkEvidenceOutranksUnreadableSibling(t *testing.T) {
	f := newExtAdvFixture(t)
	f.claims.errs[f.addRun(extAdvAcctA)] = errExtAdvRead
	f.claim(f.addRun(extAdvAcctA), mergequeue.DispatchPathInline, mergequeue.DispatchDispatched, extAdvHead)
	f.one(mergequeue.AttributionFishhawk, mergequeue.BasisDispatchClaim)
}

func TestAttributeBaseAdvance_MessageFallbackConfirmed(t *testing.T) {
	f := newExtAdvFixture(t)
	f.forge.refs = nil // association lag
	f.push.HeadCommitMessage = "Merge pull request #7 from x/feature\n\nbody"
	if r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy); r.PRNumber != 7 {
		t.Fatalf("record = %+v, want pr 7", r)
	}
	g := newExtAdvFixture(t)
	g.forge.refs = nil
	g.push.HeadCommitMessage = "feat: widgets (#7)"
	if r := g.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy); r.PRNumber != 7 {
		t.Fatalf("squash record = %+v, want pr 7", r)
	}
}

// TestAttributeBaseAdvance_UnconfirmedMessageSignalIgnored (CF7): PR 7 merged
// at another commit, so the message pointer is not this advance.
func TestAttributeBaseAdvance_UnconfirmedMessageSignalIgnored(t *testing.T) {
	f := newExtAdvFixture(t)
	f.forge.refs = nil
	f.forge.prs[7].MergeCommitSHA = "other"
	f.push.HeadCommitMessage = "Merge pull request #7 from x/feature"
	r := f.one(mergequeue.AttributionExternal, mergequeue.BasisPushSender)
	if r.PRNumber != 0 || r.PushedCommitSHA != extAdvTip {
		t.Fatalf("record = %+v, want pr_number unset and pushed_commit_sha the tip", r)
	}
}

// TestExternalAdvance_RunLookupPagesUntilExhausted (approval condition K3):
// the Fishhawk evidence run sits beyond the first page, behind newer
// untenanted rows the account post-filter drops.
func TestExternalAdvance_RunLookupPagesUntilExhausted(t *testing.T) {
	old := externalAdvanceRunsPageSize
	externalAdvanceRunsPageSize = 2
	t.Cleanup(func() { externalAdvanceRunsPageSize = old })
	f := newExtAdvFixture(t)
	for range 5 {
		f.claim(f.addRun(""), mergequeue.DispatchPathInline, mergequeue.DispatchDispatched, extAdvHead)
	}
	id := f.addRun(extAdvAcctA)
	f.claim(id, mergequeue.DispatchPathInline, mergequeue.DispatchDispatched, extAdvHead)
	r := f.one(mergequeue.AttributionFishhawk, mergequeue.BasisDispatchClaim)
	if *r.AttributedRunID != id || f.runs.pages < 3 {
		t.Fatalf("record run %s after %d pages, want %s beyond page 1", *r.AttributedRunID, f.runs.pages, id)
	}
}

// --- eligibility and windows (ADR-156 D5) ---

func extAdvWindow(acct string, pr int64, closed bool) mergequeue.MergeWindow {
	now := time.Now()
	w := mergequeue.MergeWindow{ID: uuid.New(), AccountID: acct, Repo: "x/y", BaseRef: "main", PRNumber: pr, EffectiveAt: &now}
	if closed {
		w.ClosedAt, w.CloseReason, w.MergeCommitSHA = &now, "pr_merged", extAdvTip
	}
	return w
}

func TestExternalAdvance_UnnamedMergeDuringWindowRecorded(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned = nil
	f.store.windows = []mergequeue.MergeWindow{extAdvWindow(extAdvAcctA, 9, false)}
	f.forge.refs = []forge.PullRequestRef{{Number: 11}}
	f.forge.prs = map[int]*forge.PullRequest{11: {Merged: true, MergeCommitSHA: extAdvTip, MergedBy: "bob", HeadSHA: "h11"}}
	r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy)
	if r.PRNumber != 11 || r.WindowID != nil || r.Actor != "bob" {
		t.Fatalf("record = %+v, want pr 11 by bob with no window id", r)
	}
}

func TestExternalAdvance_WindowNamedPRRecordedWithWindowID(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned = nil
	w := extAdvWindow(extAdvAcctA, 7, false)
	f.store.windows = []mergequeue.MergeWindow{w}
	if r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy); r.WindowID == nil || *r.WindowID != w.ID {
		t.Fatalf("record = %+v, want window %s", r, w.ID)
	}
}

func TestExternalAdvance_ClosedWindowNamedPRRecorded(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned = nil
	w := extAdvWindow(extAdvAcctA, 7, true)
	f.store.windows = []mergequeue.MergeWindow{w}
	if r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy); r.WindowID == nil || *r.WindowID != w.ID {
		t.Fatalf("record = %+v, want window %s", r, w.ID)
	}
}

// TestExternalAdvance_WaitingWindowIsOrdinaryOutsideMerge: the store returns
// no waiting window, so an unowned base writes nothing and an owned base
// records without a window id.
func TestExternalAdvance_WaitingWindowIsOrdinaryOutsideMerge(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned = nil
	if recs := f.observe(); len(recs) != 0 || f.forge.calls.Load() != 0 {
		t.Fatalf("unowned base: records %+v, forge calls %d; want none", recs, f.forge.calls.Load())
	}
	g := newExtAdvFixture(t)
	if r := g.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy); r.WindowID != nil {
		t.Fatalf("owned base record = %+v, want no window id", r)
	}
}

// TestExternalAdvance_UnownedBaseWritesNothing and _PreScanSkipsUnownedRef:
// no in-scope base returns before any slot or forge call.
func TestExternalAdvance_UnownedBaseWritesNothing(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned = []mergequeue.Base{}
	if recs := f.observe(); len(recs) != 0 {
		t.Fatalf("records = %+v, want none", recs)
	}
}

// The replay pre-check runs before any forge call (K5), so a detached
// observation with no base would make no forge call either; the saturated
// slot is what makes a wrongly started observation observable (CF4b).
func TestExternalAdvance_PreScanSkipsUnownedRef(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned = nil
	f.o.slots = make(chan struct{}, 1)
	f.o.slots <- struct{}{}
	f.o.route(context.Background(), f.push, "d-1")
	pushObservers.Wait()
	if n := f.forge.calls.Load(); n != 0 || strings.Contains(f.log.String(), "saturated") {
		t.Fatalf("forge calls %d, log %q; want no forge call and no slot attempt", n, f.log.String())
	}
}

// --- tenant scope ---

// TestExternalAdvance_TwoAccountsSameBaseIsolated (CF-R3a): A and B own x/y
// main; PR 7's run is B's with an inline claim. A's record is external with
// no run; B's is fishhawk naming B's run.
func TestExternalAdvance_TwoAccountsSameBaseIsolated(t *testing.T) {
	f := newExtAdvFixture(t)
	acctB := uuid.NewString()
	f.store.owned = []mergequeue.Base{extAdvBaseIn(extAdvAcctA), extAdvBaseIn(acctB)}
	idB := f.addRun(acctB)
	f.claim(idB, mergequeue.DispatchPathInline, mergequeue.DispatchDispatched, extAdvHead)
	recs := f.observe()
	got := map[string]mergequeue.ExternalAdvanceRequest{}
	for _, r := range recs {
		got[r.Base.AccountID] = r
	}
	a, b := got[extAdvAcctA], got[acctB]
	if len(recs) != 2 || a.Attribution != mergequeue.AttributionExternal || a.AttributedRunID != nil ||
		b.Attribution != mergequeue.AttributionFishhawk || b.AttributedRunID == nil || *b.AttributedRunID != idB {
		t.Fatalf("records = %+v, want A external with no run and B fishhawk naming %s", recs, idB)
	}
}

// TestExternalAdvance_UntenantedRunNotAttributedToTenantBase (CF-R3b): the
// run lookup keeps untenanted rows for an account filter; the exact
// post-filter drops them.
func TestExternalAdvance_UntenantedRunNotAttributedToTenantBase(t *testing.T) {
	f := newExtAdvFixture(t)
	f.claim(f.addRun(""), mergequeue.DispatchPathInline, mergequeue.DispatchDispatched, extAdvHead)
	if r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy); r.AttributedRunID != nil {
		t.Fatalf("record = %+v, want no run", r)
	}
}

// --- pre-scan read errors and drop paths (each WARN names repo, ref, tip) ---

// TestExternalAdvance_OwnershipReadErrorWarnsAndRecordsWindowBase (K6): the
// window read establishes the base, so attribution proceeds normally and the
// failed read is an evidence field.
func TestExternalAdvance_OwnershipReadErrorWarnsAndRecordsWindowBase(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned, f.store.ownErr = nil, errExtAdvRead
	w := extAdvWindow(extAdvAcctA, 7, false)
	f.store.windows = []mergequeue.MergeWindow{w}
	r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy)
	if r.PrescanReadFailed != mergequeue.PrescanOwnershipReadFailed || r.WindowID == nil || *r.WindowID != w.ID {
		t.Fatalf("record = %+v, want prescan_read_failed ownership and window %s", r, w.ID)
	}
	f.log.requireWarn(t, "queue ownership read failed")
}

// TestExternalAdvance_OwnershipReadErrorNoKnownBaseWarns (CF-R4c): no base is
// known, so the WARN is the only trace.
func TestExternalAdvance_OwnershipReadErrorNoKnownBaseWarns(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.owned, f.store.ownErr = nil, errExtAdvRead
	if recs := f.observe(); len(recs) != 0 || f.forge.calls.Load() != 0 {
		t.Fatalf("records %+v, forge calls %d; want none", recs, f.forge.calls.Load())
	}
	f.log.requireWarn(t, "pre-scan read failed and no base is known")
}

// TestExternalAdvance_WindowReadErrorRecordsOwnedBase (K6, CF-R4a): the owned
// base proceeds to normal attribution with no window id and the failed read
// named.
func TestExternalAdvance_WindowReadErrorRecordsOwnedBase(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.winErr = errExtAdvRead
	r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy)
	if r.PrescanReadFailed != mergequeue.PrescanMergeWindowsReadFailed || r.WindowID != nil {
		t.Fatalf("record = %+v, want prescan_read_failed merge_windows and no window id", r)
	}
	f.log.requireWarn(t, "merge window read failed")
}

// TestExternalAdvance_SlowPrescanReadKeepsOtherReadFullBudget (#5721 concern
// c02a2b5d): each pre-scan read has its OWN deadline. An ownership read that
// blocks past its deadline still lets the window read run with its full
// budget, so the window base is recorded with prescan_read_failed ownership;
// the reverse order records the owned base with merge_windows.
func TestExternalAdvance_SlowPrescanReadKeepsOtherReadFullBudget(t *testing.T) {
	old := externalAdvancePrescanTimeout
	externalAdvancePrescanTimeout = 200 * time.Millisecond
	t.Cleanup(func() { externalAdvancePrescanTimeout = old })

	f := newExtAdvFixture(t)
	f.store.owned, f.store.blockOwn = nil, true
	w := extAdvWindow(extAdvAcctA, 7, false)
	f.store.windows = []mergequeue.MergeWindow{w}
	r := f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy)
	if r.PrescanReadFailed != mergequeue.PrescanOwnershipReadFailed || r.WindowID == nil || *r.WindowID != w.ID {
		t.Fatalf("record = %+v, want the window base with prescan_read_failed ownership", r)
	}
	if f.store.winBudget < externalAdvancePrescanTimeout/2 {
		t.Fatalf("window read started with %v of budget, want its own %v", f.store.winBudget, externalAdvancePrescanTimeout)
	}
	f.log.requireWarn(t, "queue ownership read failed")

	g := newExtAdvFixture(t)
	g.store.blockWin = true
	if r := g.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy); r.PrescanReadFailed != mergequeue.PrescanMergeWindowsReadFailed {
		t.Fatalf("record = %+v, want the owned base with prescan_read_failed merge_windows", r)
	}
}

// TestExternalAdvance_ReplayPrecheckErrorStillRecords (CF-R4d).
func TestExternalAdvance_ReplayPrecheckErrorStillRecords(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.preErr = errExtAdvRead
	f.one(mergequeue.AttributionExternal, mergequeue.BasisMergedBy)
	f.log.requireWarn(t, "replay pre-check failed")
}

// TestExternalAdvance_ReplayPrecheckSkipsBeforeForge (K5): a recorded base
// makes zero forge calls.
func TestExternalAdvance_ReplayPrecheckSkipsBeforeForge(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.recorded = map[mergequeue.Base]bool{extAdvBaseIn(extAdvAcctA): true}
	if recs := f.observe(); len(recs) != 0 || f.forge.calls.Load() != 0 {
		t.Fatalf("records %+v, forge calls %d; want none", recs, f.forge.calls.Load())
	}
}

func TestExternalAdvance_SaturationWarnsWithTip(t *testing.T) {
	f := newExtAdvFixture(t)
	f.o.slots = make(chan struct{}, 1)
	f.o.slots <- struct{}{}
	if recs := f.observe(); len(recs) != 0 {
		t.Fatalf("records = %+v, want none", recs)
	}
	f.log.requireWarn(t, "concurrent observations saturated, advance not recorded")
}

func TestExternalAdvance_RecordFailureWarnsWithTip(t *testing.T) {
	f := newExtAdvFixture(t)
	f.store.recordErr = errExtAdvRead
	f.observe()
	f.log.requireWarn(t, "record failed; advance not recorded")
}

// extAdvPushEvent is a signed-webhook-shaped push event for the route.
func extAdvPushEvent() webhook.Event {
	return webhook.Event{Type: "push", DeliveryID: "d-1", RawBody: []byte(`{"ref":"refs/heads/main","before":"b0","after":"` + extAdvTip + `",
"repository":{"full_name":"x/y","html_url":"https://github.com/x/y"},"installation":{"id":9},"sender":{"login":"alice"}}`)}
}

func resetExternalAdvanceWarnOnce(t *testing.T) {
	t.Helper()
	clear := func() {
		externalAdvanceWarned.Range(func(k, _ any) bool { externalAdvanceWarned.Delete(k); return true })
	}
	clear()
	t.Cleanup(clear)
}

func extAdvCountWarns(log *extAdvLog, msg string) int {
	return strings.Count(log.String(), msg)
}

func TestExternalAdvance_MissingStoreWarnsOnce(t *testing.T) {
	resetExternalAdvanceWarnOnce(t)
	log := &extAdvLog{}
	s := New(Config{Addr: "127.0.0.1:0", MergeQueue: &headOfLineAdmitQueue{}, Logger: slog.New(slog.NewTextHandler(log, nil))})
	s.observeExternalAdvancePush(context.Background(), extAdvPushEvent())
	s.observeExternalAdvancePush(context.Background(), extAdvPushEvent())
	if n := extAdvCountWarns(log, "keeps no external-advance record"); n != 1 {
		t.Fatalf("store-missing WARNs = %d, want exactly 1:\n%s", n, log.String())
	}
}

func TestExternalAdvance_UnresolvedWindowCapabilityWarnsOnce(t *testing.T) {
	resetExternalAdvanceWarnOnce(t)
	log := &extAdvLog{}
	s := New(Config{Addr: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(log, nil))})
	s.cfg.MergeQueue = &extAdvQueueStore{extAdvFakeStore: &extAdvFakeStore{owned: []mergequeue.Base{extAdvBaseIn("")}}}
	s.observeExternalAdvancePush(context.Background(), extAdvPushEvent())
	s.observeExternalAdvancePush(context.Background(), extAdvPushEvent())
	pushObservers.Wait()
	if n := extAdvCountWarns(log, "merge-window capability is unresolved"); n != 1 {
		t.Fatalf("capability WARNs = %d, want exactly 1:\n%s", n, log.String())
	}
}

// extAdvQueueStore is a merge-queue store that keeps external advances but
// whose window capability was never resolved.
type extAdvQueueStore struct {
	mergequeue.Store
	*extAdvFakeStore
}

func (q *extAdvQueueStore) Pool() *pgxpool.Pool { return nil }

// --- lifecycle ---

// TestExternalAdvanceObserver_StartThenImmediateDrain (R7; run under -race):
// Wait cannot return before the observation's Add, so the row is present.
func TestExternalAdvanceObserver_StartThenImmediateDrain(t *testing.T) {
	f := newExtAdvFixture(t)
	f.o.route(context.Background(), f.push, "d-1")
	pushObservers.Wait()
	if recs := f.store.records(); len(recs) != 1 {
		t.Fatalf("records after drain = %d, want 1", len(recs))
	}
}

// --- withhold (CF10, K7) ---

// TestMergeQueueExternalAdvanceAudit_WithheldFromRunBound: the row is withheld
// from a run-bound and a watch-seat subject and visible to an operator.
func TestMergeQueueExternalAdvanceAudit_WithheldFromRunBound(t *testing.T) {
	in := []*audit.Entry{{Category: CategoryMergeQueueExternalAdvance}, {Category: "run_started"}}
	for _, subject := range []string{"mcp:run:" + uuid.NewString(), watchseat.SubjectPrefix + "x/y"} {
		out := withholdScopeOverlapFromRunBound(in, subject)
		if len(out) != 1 || out[0].Category != "run_started" {
			t.Fatalf("%s reads %d rows, want only run_started (merge_queue_external_advance withheld)", subject, len(out))
		}
	}
	if out := withholdScopeOverlapFromRunBound(in, "github:ops"); len(out) != len(in) {
		t.Fatalf("operator reads %d rows, want %d", len(out), len(in))
	}
}

func TestExternalAdvancePushUsable(t *testing.T) {
	base := func() *mergeoutcome.PushEvent {
		return &mergeoutcome.PushEvent{Ref: "refs/heads/main", After: extAdvTip, FullName: "x/y", HTMLURL: "https://github.com/x/y", InstallationID: 9}
	}
	if !externalAdvancePushUsable(base()) {
		t.Fatal("a branch advance is usable")
	}
	for name, mut := range map[string]func(*mergeoutcome.PushEvent){
		"tag":          func(p *mergeoutcome.PushEvent) { p.Ref = "refs/tags/v1" },
		"delete":       func(p *mergeoutcome.PushEvent) { p.Deleted = true },
		"create":       func(p *mergeoutcome.PushEvent) { p.Created = true },
		"zero tip":     func(p *mergeoutcome.PushEvent) { p.After = strings.Repeat("0", 40) },
		"no install":   func(p *mergeoutcome.PushEvent) { p.InstallationID = 0 },
		"no html url":  func(p *mergeoutcome.PushEvent) { p.HTMLURL = "" },
		"bad repo":     func(p *mergeoutcome.PushEvent) { p.FullName = "x" },
		"nested repo":  func(p *mergeoutcome.PushEvent) { p.FullName = "x/y/z" },
		"empty after":  func(p *mergeoutcome.PushEvent) { p.After = "" },
		"empty branch": func(p *mergeoutcome.PushEvent) { p.Ref = "refs/heads/" },
	} {
		p := base()
		mut(p)
		if externalAdvancePushUsable(p) {
			t.Errorf("%s: usable, want a silent return", name)
		}
	}
	if externalAdvancePushUsable(nil) {
		t.Error("nil push is usable")
	}
}
