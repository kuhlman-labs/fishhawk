package server

// merge_queue_train_build_test.go pins the speculative train's candidate
// building and its production InvalidationHook (ADR-150 D2, D4, D6; #5648
// slice 2): R1+R2+R6 membership, the fork exclusion, the no-verify barrier,
// the build sequence and its exact-parent check, the own-run
// merge_queue_candidate_built payload (S7), the conflict hold, the window
// barrier, the hook's run-id lock order (R10) and its append-failure
// rollback (S6), and the depth-signal confirmation state machine (R7).
//
// K6: newTrainBuildFixture is THE hooked-store train fixture (the real
// PostgresStore with WithInvalidationHook plus the production hook); the
// sweep and pump slices reuse it from this package.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
)

// trainFakeForge is an in-process trainForge: refs, server-side merges that
// record their parents and produce distinct trees, commits, and PR reads,
// with conflict, 204 and wrong-parent injection.
type trainFakeForge struct {
	mu        sync.Mutex
	refs      map[string]string
	commits   map[string]*forge.GitCommit
	prs       map[int]*forge.PullRequest
	conflict  map[string]bool // head sha -> MergeBranch answers ErrMergeConflict
	noContent map[string]bool // head sha -> MergeBranch answers 204 ("")
	wrongPar  map[string]bool // head sha -> the merge commit's parents are swapped
	created   []string
	deleted   []string
	merges    int
}

func newTrainFakeForge() *trainFakeForge {
	return &trainFakeForge{refs: map[string]string{}, commits: map[string]*forge.GitCommit{}, prs: map[int]*forge.PullRequest{},
		conflict: map[string]bool{}, noContent: map[string]bool{}, wrongPar: map[string]bool{}}
}

func (g *trainFakeForge) CreateRef(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, branch, sha string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.refs[branch]; ok {
		return fmt.Errorf("ref %s exists", branch)
	}
	g.refs[branch] = sha
	g.created = append(g.created, branch)
	return nil
}

func (g *trainFakeForge) GetBranchSHA(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, branch string) (string, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	sha, ok := g.refs[branch]
	return sha, ok, nil
}

func (g *trainFakeForge) MergeBranch(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, base, head, _ string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.merges++
	if g.conflict[head] {
		return "", forge.ErrMergeConflict
	}
	if g.noContent[head] {
		return "", nil
	}
	pred := g.refs[base]
	sha := fmt.Sprintf("m-%d-%s", g.merges, head)
	parents := []string{pred, head}
	if g.wrongPar[head] {
		parents = []string{head, pred}
	}
	g.commits[sha] = &forge.GitCommit{SHA: sha, TreeSHA: "tree-" + sha, Parents: parents}
	g.refs[base] = sha
	return sha, nil
}

func (g *trainFakeForge) GetCommit(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, sha string) (*forge.GitCommit, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.commits[sha]; ok {
		cp := *c
		return &cp, nil
	}
	return nil, fmt.Errorf("commit %s not found", sha)
}

func (g *trainFakeForge) DeleteRef(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, branch string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.refs, branch)
	g.deleted = append(g.deleted, branch)
	return nil
}

func (g *trainFakeForge) GetPullRequest(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, number int) (*forge.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if pr, ok := g.prs[number]; ok {
		cp := *pr
		return &cp, nil
	}
	return nil, fmt.Errorf("pull %d not found", number)
}

// queueRefs lists the fishhawk-queue/** refs at the fake.
func (g *trainFakeForge) queueRefs() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for b := range g.refs {
		if strings.HasPrefix(b, trainCandidateBranchPrefix) {
			out = append(out, b)
		}
	}
	sort.Strings(out)
	return out
}

// trainBuildFixture is the hooked-store train fixture (K6).
type trainBuildFixture struct {
	*mcqFixture
	fg      *trainFakeForge
	hook    *trainInvalidationHook
	trainID uuid.UUID
}

// newTrainBuildFixture wires the mcq fixture's server to a PostgresStore
// carrying the production hook (publishing into the server's pending set),
// the fake train forge, and a train row on the base with base tip B.
func newTrainBuildFixture(t *testing.T) *trainBuildFixture {
	t.Helper()
	f := newMCQFixture(t)
	h := &trainInvalidationHook{pending: f.srv.train.pending}
	store := mergequeue.NewPostgresStore(f.pool, mergequeue.WithInvalidationHook(h.hook))
	f.store = store
	f.srv.cfg.MergeQueue = store
	fg := newTrainFakeForge()
	fg.refs[mcqBase] = "B"
	fg.commits["B"] = &forge.GitCommit{SHA: "B", TreeSHA: "tree-B"}
	f.srv.train.forge = fg
	tf := &trainBuildFixture{mcqFixture: f, fg: fg, hook: h}
	tf.trainID = f.mqtTrainRow(0)
	return tf
}

// member seeds a held, train-eligible entry for a fresh run at head whose
// PR is open on the base from the base repository.
func (f *trainBuildFixture) member(name, head string, ago time.Duration, spec []byte) (*mcqRun, uuid.UUID) {
	f.t.Helper()
	r := f.seed(name, head, spec)
	f.fg.prs[r.pr] = &forge.PullRequest{Number: r.pr, HeadSHA: head, BaseRef: mcqBase, HeadRepoFullName: "x/y"}
	return r, f.mqtEntry(r, "held", head, ago)
}

// three seeds members a, b, c at heads H1, H2, H3.
func (f *trainBuildFixture) three() (runs []*mcqRun, entries []uuid.UUID) {
	for i, ago := range []time.Duration{30 * time.Second, 20 * time.Second, 10 * time.Second} {
		r, e := f.member(fmt.Sprintf("t%d", i+1), fmt.Sprintf("H%d", i+1), ago, []byte(mcvUndelegatedSpecYAML))
		runs, entries = append(runs, r), append(entries, e)
	}
	return runs, entries
}

func (f *trainBuildFixture) build(depth int) trainBuildResult {
	f.t.Helper()
	return f.srv.buildTrainCandidates(context.Background(), mqtBase, depth)
}

func (f *trainBuildFixture) liveCandidates() []mergequeue.Candidate {
	f.t.Helper()
	cs, err := f.store.Candidates(context.Background(), mqtBase)
	if err != nil {
		f.t.Fatalf("Candidates: %v", err)
	}
	return cs
}

func (f *trainBuildFixture) payloads(r *mcqRun, category string) []map[string]any {
	f.t.Helper()
	var out []map[string]any
	for _, row := range f.rows(r, category) {
		var m map[string]any
		if err := json.Unmarshal(row.Payload, &m); err != nil {
			f.t.Fatalf("decode %s: %v", category, err)
		}
		out = append(out, m)
	}
	return out
}

// TestMergeTrainBuild_DepthThreeBuildsThreeCandidates: parents (B,H1),
// (C1,H2), (C2,H3), each verifying on its own branch, one built row each.
func TestMergeTrainBuild_DepthThreeBuildsThreeCandidates(t *testing.T) {
	f := newTrainBuildFixture(t)
	runs, _ := f.three()
	res := f.build(3)
	if len(res.Built) != 3 {
		t.Fatalf("built %d candidates (stopped %q), want 3", len(res.Built), res.Stopped)
	}
	pred := "B"
	for i, c := range res.Built {
		head := fmt.Sprintf("H%d", i+1)
		commit := f.fg.commits[c.CandidateSHA]
		if c.State != mergequeue.CandidateVerifying || commit == nil || !slices.Equal(commit.Parents, []string{pred, head}) {
			t.Fatalf("candidate %d = %+v (commit %+v), want verifying with parents [%s %s]", i+1, c, commit, pred, head)
		}
		if f.fg.refs[trainCandidateBranch(mqtBase, c.ID)] != c.CandidateSHA {
			t.Fatalf("candidate %d's branch is not at its commit", i+1)
		}
		if n := len(f.rows(runs[i], mergeQueueCandidateBuiltCategory)); n != 1 {
			t.Fatalf("run %d has %d candidate_built rows, want 1", i+1, n)
		}
		pred = c.CandidateSHA
	}
}

// TestMergeTrainBuild_CandidateBuiltPayloadOwnRunOnly (S7): each built row's
// key set is EXACTLY the own-run set, head_sha is its own H(k), and no value
// names another candidate's commit or another run.
func TestMergeTrainBuild_CandidateBuiltPayloadOwnRunOnly(t *testing.T) {
	f := newTrainBuildFixture(t)
	runs, _ := f.three()
	res := f.build(3)
	if len(res.Built) != 3 {
		t.Fatalf("built %d, want 3 (%s)", len(res.Built), res.Stopped)
	}
	want := []string{"base_ref", "candidate_id", "head_sha", "position", "run_id", "train_revision"}
	var foreign []string
	for _, c := range res.Built {
		foreign = append(foreign, c.CandidateSHA, c.PredecessorSHA)
	}
	for i, r := range runs {
		ps := f.payloads(r, mergeQueueCandidateBuiltCategory)
		if len(ps) != 1 {
			t.Fatalf("run %d: %d built rows", i+1, len(ps))
		}
		var keys []string
		for k := range ps[0] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !slices.Equal(keys, want) {
			t.Fatalf("run %d payload keys = %v, want exactly %v", i+1, keys, want)
		}
		if ps[0]["head_sha"] != fmt.Sprintf("H%d", i+1) || ps[0]["run_id"] != r.id.String() {
			t.Fatalf("run %d payload = %v, want its own head and run", i+1, ps[0])
		}
		for _, v := range ps[0] {
			s := fmt.Sprint(v)
			for j, o := range runs {
				if j != i && (s == o.id.String() || s == fmt.Sprintf("H%d", j+1)) {
					t.Fatalf("run %d payload names run %d: %v", i+1, j+1, ps[0])
				}
			}
			if slices.Contains(foreign, s) {
				t.Fatalf("run %d payload names a candidate commit %q", i+1, s)
			}
		}
	}
}

// TestMergeTrainBuild_ConflictHoldsWithoutEject: a 409 on entry 2 holds it
// (train_conflict_at set, not ejected) and entry 3 builds on C1.
func TestMergeTrainBuild_ConflictHoldsWithoutEject(t *testing.T) {
	f := newTrainBuildFixture(t)
	_, entries := f.three()
	f.fg.conflict["H2"] = true
	res := f.build(3)
	if len(res.Built) != 1 || res.Stopped != "merge conflict held" {
		t.Fatalf("first pump built %d (stopped %q), want C1 then the conflict hold", len(res.Built), res.Stopped)
	}
	e2 := f.readEntry(entries[1])
	if e2.TrainConflictAt == nil || e2.State != mergequeue.StateHeld {
		t.Fatalf("entry 2 = %s, conflict %v; want held with the train-conflict hold", e2.State, e2.TrainConflictAt)
	}
	res = f.build(3)
	if len(res.Built) != 1 || res.Built[0].EntryID != entries[2] || res.Built[0].PredecessorCandidateID == uuid.Nil {
		t.Fatalf("second pump built %+v (stopped %q), want entry 3 at position 2 on C1", res.Built, res.Stopped)
	}
}

// TestMergeTrainBuild_PositionOneConflictInvalidates: a position-1 conflict
// is invalidated merge_conflict and its branch queued for deletion.
func TestMergeTrainBuild_PositionOneConflictInvalidates(t *testing.T) {
	f := newTrainBuildFixture(t)
	f.three()
	f.fg.conflict["H1"] = true
	if res := f.build(3); len(res.Built) != 0 {
		t.Fatalf("built %d, want 0", len(res.Built))
	}
	if n := f.countCandidatesWhere(`state = 'invalidated' AND invalidation_cause = 'merge_conflict'`); n != 1 {
		t.Fatalf("merge_conflict invalidations = %d, want 1", n)
	}
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 1 {
		t.Fatalf("pending records = %+v, want 1", recs)
	}
}

// TestMergeTrainBuild_NoVerifyCommandTruncates: an entry with no resolved
// verify command takes the no_verify_command barrier; nothing behind builds.
func TestMergeTrainBuild_NoVerifyCommandTruncates(t *testing.T) {
	f := newTrainBuildFixture(t)
	f.member("a", "H1", 30*time.Second, []byte(mcvUndelegatedSpecYAML))
	_, eb := f.member("b", "H2", 20*time.Second, nil)
	f.member("c", "H3", 10*time.Second, []byte(mcvUndelegatedSpecYAML))
	res := f.build(3)
	if len(res.Built) != 1 || res.Stopped != "no_verify_command" {
		t.Fatalf("built %d (stopped %q), want C1 only and the barrier", len(res.Built), res.Stopped)
	}
	if got := f.readEntry(eb).TrainBarrier; got != string(mergequeue.BarrierNoVerifyCommand) {
		t.Fatalf("entry b barrier = %q, want no_verify_command", got)
	}
	if res := f.build(3); len(res.Built) != 0 {
		t.Fatalf("a later pump built %d behind the barrier", len(res.Built))
	}
}

// TestMergeTrainBuild_ForkHeadExcluded: a head repository other than the
// base repository (or an unreadable one) builds nothing and creates no ref.
func TestMergeTrainBuild_ForkHeadExcluded(t *testing.T) {
	for _, headRepo := range []string{"fork/y", ""} {
		t.Run("head_repo="+headRepo, func(t *testing.T) {
			f := newTrainBuildFixture(t)
			r, _ := f.member("a", "H1", 30*time.Second, []byte(mcvUndelegatedSpecYAML))
			f.fg.prs[r.pr].HeadRepoFullName = headRepo
			if res := f.build(3); len(res.Built) != 0 {
				t.Fatalf("built %d for a fork head", len(res.Built))
			}
			if n := len(f.liveCandidates()); n != 0 || len(f.fg.queueRefs()) != 0 {
				t.Fatalf("candidates %d, refs %v; want none", n, f.fg.queueRefs())
			}
		})
	}
}

// TestMergeTrainBuild_PRDriftExcluded: a PR whose head or base differs from
// the slot's builds nothing.
func TestMergeTrainBuild_PRDriftExcluded(t *testing.T) {
	f := newTrainBuildFixture(t)
	r, _ := f.member("a", "H1", 30*time.Second, []byte(mcvUndelegatedSpecYAML))
	f.fg.prs[r.pr].HeadSHA = "H1-moved"
	if res := f.build(3); len(res.Built) != 0 || len(f.fg.queueRefs()) != 0 {
		t.Fatalf("built %d on a drifted PR head", len(res.Built))
	}
	f.fg.prs[r.pr].HeadSHA, f.fg.prs[r.pr].BaseRef = "H1", "other"
	if res := f.build(3); len(res.Built) != 0 || len(f.fg.queueRefs()) != 0 {
		t.Fatalf("built %d on a drifted PR base", len(res.Built))
	}
}

// TestMergeTrainBuild_WrongParentsNeverBuilt: wrong parents or a 204 never
// mark built; the candidate is invalidated build_stale and its branch queued.
func TestMergeTrainBuild_WrongParentsNeverBuilt(t *testing.T) {
	for _, mode := range []string{"wrong_parents", "no_content"} {
		t.Run(mode, func(t *testing.T) {
			f := newTrainBuildFixture(t)
			f.member("a", "H1", 30*time.Second, []byte(mcvUndelegatedSpecYAML))
			if mode == "wrong_parents" {
				f.fg.wrongPar["H1"] = true
			} else {
				f.fg.noContent["H1"] = true
			}
			if res := f.build(3); len(res.Built) != 0 {
				t.Fatalf("built %d, want 0", len(res.Built))
			}
			if n := f.countCandidatesWhere(`state = 'verifying'`); n != 0 {
				t.Fatalf("%d candidates marked built", n)
			}
			if n := f.countCandidatesWhere(`state = 'invalidated' AND invalidation_cause = 'build_stale'`); n != 1 {
				t.Fatalf("build_stale invalidations = %d, want 1", n)
			}
			if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 1 {
				t.Fatalf("pending = %+v, want the branch queued", recs)
			}
		})
	}
}

// TestMergeTrainBuild_WindowStandingBuildsNothing: a standing ADR-156 window
// refuses CreateCandidate with no row and no CreateRef.
func TestMergeTrainBuild_WindowStandingBuildsNothing(t *testing.T) {
	f := newTrainBuildFixture(t)
	f.three()
	f.openWindow(mqtBase, 999)
	if res := f.build(3); len(res.Built) != 0 || !strings.Contains(res.Stopped, "create refused") {
		t.Fatalf("build under a window = %+v", res)
	}
	if n := f.countCandidatesWhere(`true`); n != 0 || len(f.fg.created) != 0 {
		t.Fatalf("candidates %d, refs created %v; want none", n, f.fg.created)
	}
}

// TestMergeTrainBuild_OccupiedBaseBuildsNothing (R0): another run's
// occupancy refuses the build in CreateCandidate.
func TestMergeTrainBuild_OccupiedBaseBuildsNothing(t *testing.T) {
	f := newTrainBuildFixture(t)
	f.three()
	other := f.seed("occ", "O1", nil)
	f.exec(`INSERT INTO merge_base_occupancies (run_id, account_id, repo, base_ref, path, head_sha, claimed_at)
SELECT id, account_id, 'x/y', $2, 'inline', 'O1', clock_timestamp() FROM runs WHERE id = $1`, other.id, mcqBase)
	if res := f.build(3); len(res.Built) != 0 || !strings.Contains(res.Stopped, "occupied") {
		t.Fatalf("build on an occupied base = %+v", res)
	}
	if len(f.fg.created) != 0 {
		t.Fatalf("refs created %v on an occupied base", f.fg.created)
	}
}

func (f *trainBuildFixture) readEntry(id uuid.UUID) mergequeue.Entry {
	f.t.Helper()
	for _, e := range f.listAll() {
		if e.ID == id {
			return e
		}
	}
	f.t.Fatalf("entry %s not found", id)
	return mergequeue.Entry{}
}

func (f *trainBuildFixture) listAll() []mergequeue.Entry {
	f.t.Helper()
	es, err := f.store.ListForBase(context.Background(), mqtBase)
	if err != nil {
		f.t.Fatalf("ListForBase: %v", err)
	}
	return es
}

func (f *trainBuildFixture) countCandidatesWhere(where string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM merge_queue_candidates WHERE `+where).Scan(&n); err != nil {
		f.t.Fatalf("count candidates: %v", err)
	}
	return n
}

// hookInvalidation is an Invalidation of candidate cand on run r.
func hookInvalidation(r *mcqRun, cand uuid.UUID) mergequeue.Invalidation {
	return mergequeue.Invalidation{CandidateID: cand, EntryID: uuid.New(), RunID: r.id, Position: 1,
		Cause: mergequeue.CauseBranchMissing, HeadSHA: "h"}
}

// TestTrainInvalidationHook_LockOrderNoDeadlock (R10): the production hook,
// called from two raw transactions over runs [A,B] and [B,A], each parked
// after its FIRST append until the other appended once. With the run-id sort
// both append the lower run first, so the second waits and both commit;
// without it, each holds one run row and waits on the other (40P01).
func TestTrainInvalidationHook_LockOrderNoDeadlock(t *testing.T) {
	f := newTrainBuildFixture(t)
	ra, rb := f.seed("la", "h", nil), f.seed("lb", "h", nil)
	var mu sync.Mutex
	first := map[string]bool{}
	h := &trainInvalidationHook{pending: NewTrainPendingSet(), afterAppend: func(ctx context.Context, _ uuid.UUID) {
		name, _ := ctx.Value(lockOrderTxKey{}).(string)
		mu.Lock()
		isFirst := !first[name]
		first[name] = true
		mu.Unlock()
		if !isFirst {
			return
		}
		select { // park (bounded) so the other transaction reaches its first append
		case <-time.After(1500 * time.Millisecond):
		case <-ctx.Done():
		}
	}}
	run := func(name string, invs []mergequeue.Invalidation) error {
		ctx := context.WithValue(context.Background(), lockOrderTxKey{}, name)
		return pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error { return h.hook(ctx, tx, mqtBase, 1, invs) })
	}
	errs := make(chan error, 2)
	go func() {
		errs <- run("tx1", []mergequeue.Invalidation{hookInvalidation(ra, uuid.New()), hookInvalidation(rb, uuid.New())})
	}()
	go func() {
		errs <- run("tx2", []mergequeue.Invalidation{hookInvalidation(rb, uuid.New()), hookInvalidation(ra, uuid.New())})
	}()
	for range 2 {
		if err := <-errs; err != nil {
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "40P01" {
				t.Fatalf("hook deadlocked (40P01): %v", err)
			}
			t.Fatalf("hook tx: %v", err)
		}
	}
	if na, nb := len(f.rows(ra, mergeQueueCandidateInvalidatedCategory)), len(f.rows(rb, mergeQueueCandidateInvalidatedCategory)); na != 2 || nb != 2 {
		t.Fatalf("invalidated rows = %d, %d; want 2 each", na, nb)
	}
}

type lockOrderTxKey struct{}

// TestTrainInvalidationHook_AppendErrorRollsBack (S6): a failed SECOND append
// is returned, so InvalidateCandidate rolls back: both candidates still
// verifying, the revision unchanged, zero invalidated rows on either chain,
// and nothing published to the pending set.
func TestTrainInvalidationHook_AppendErrorRollsBack(t *testing.T) {
	f := newTrainBuildFixture(t)
	runs, _ := f.three()
	res := f.build(2)
	if len(res.Built) != 2 {
		t.Fatalf("built %d, want 2 (%s)", len(res.Built), res.Stopped)
	}
	boom := errors.New("append fault")
	f.hook.appendFault = func(n int) error {
		if n == 2 {
			return boom
		}
		return nil
	}
	var rev0 int64
	if err := f.pool.QueryRow(context.Background(), `SELECT revision FROM merge_queue_trains WHERE id = $1`, f.trainID).Scan(&rev0); err != nil {
		t.Fatal(err)
	}
	_, err := f.store.InvalidateCandidate(context.Background(), res.Built[0].Ref(), mergequeue.CauseBranchMissing)
	if !errors.Is(err, boom) {
		t.Fatalf("InvalidateCandidate = %v, want the append fault", err)
	}
	if n := f.countCandidatesWhere(`state = 'verifying'`); n != 2 {
		t.Fatalf("verifying candidates = %d after the rollback, want 2", n)
	}
	var rev int64
	if err := f.pool.QueryRow(context.Background(), `SELECT revision FROM merge_queue_trains WHERE id = $1`, f.trainID).Scan(&rev); err != nil || rev != rev0 {
		t.Fatalf("train revision = %d (%v), want %d", rev, err, rev0)
	}
	for i, r := range runs[:2] {
		if n := len(f.rows(r, mergeQueueCandidateInvalidatedCategory)); n != 0 {
			t.Fatalf("run %d has %d invalidated rows after the rollback", i+1, n)
		}
	}
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 0 {
		t.Fatalf("pending = %+v after a rolled-back invalidation, want none", recs)
	}
	// Without the fault the same call commits, records both and queues both.
	f.hook.appendFault = nil
	if _, err := f.store.InvalidateCandidate(context.Background(), res.Built[0].Ref(), mergequeue.CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 2 || len(f.srv.train.pending.bases()) != 1 {
		t.Fatalf("pending = %+v, want both branches", recs)
	}
	f.srv.train.pending.remove(f.srv.train.pending.forBase(mqtBase)[0])
	if recs := f.srv.train.pending.forBase(mqtBase); len(recs) != 1 {
		t.Fatalf("pending after remove = %+v, want 1", recs)
	}
}

// TestTrainState_ObserveDepthSignal covers the R7 confirmation state machine.
func TestTrainState_ObserveDepthSignal(t *testing.T) {
	b := mqtBase
	d3 := mergequeue.DepthSignal{Depth: 3, Inputs: mergequeue.DepthInputs{Declared: 3}}
	unreadable := mergequeue.DepthSignal{Depth: 1, Inputs: mergequeue.DepthInputs{Declared: 3, ProtectionUnreadable: true}}
	absent := mergequeue.DepthSignal{Depth: 1, Inputs: mergequeue.DepthInputs{Declared: 3, CapabilityAbsent: true}}
	strictSame := mergequeue.DepthSignal{Depth: 3, Inputs: mergequeue.DepthInputs{Declared: 3, ClassicStrict: true}}
	type step struct {
		sig  mergequeue.DepthSignal
		want depthSignalDecision
	}
	cases := map[string][]step{
		"first read records":                {{d3, depthSignalDecision{}}, {d3, depthSignalDecision{}}},
		"one unreadable read holds":         {{d3, depthSignalDecision{}}, {unreadable, depthSignalDecision{HoldBuild: true}}},
		"two unreadable reads rebuild":      {{d3, depthSignalDecision{}}, {unreadable, depthSignalDecision{HoldBuild: true}}, {unreadable, depthSignalDecision{Rebuild: true}}, {unreadable, depthSignalDecision{}}},
		"recovery rebuilds nothing":         {{d3, depthSignalDecision{}}, {unreadable, depthSignalDecision{HoldBuild: true}}, {d3, depthSignalDecision{}}, {unreadable, depthSignalDecision{HoldBuild: true}}},
		"readable clamp rebuilds at once":   {{d3, depthSignalDecision{}}, {absent, depthSignalDecision{Rebuild: true}}, {absent, depthSignalDecision{}}},
		"input-only change needs two reads": {{d3, depthSignalDecision{}}, {strictSame, depthSignalDecision{HoldBuild: true}}, {strictSame, depthSignalDecision{Rebuild: true}}},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			st := newTrainState(nil)
			if st.tracked(b) {
				t.Fatal("a fresh state tracks the base")
			}
			for i, s := range steps {
				if got := st.observeDepthSignal(b, s.sig); got != s.want {
					t.Fatalf("step %d observe(%+v) = %+v, want %+v", i, s.sig, got, s.want)
				}
			}
			if !st.tracked(b) {
				t.Fatal("an observed base is not tracked")
			}
			st.forgetDepthSignal(b)
			if st.tracked(b) {
				t.Fatal("a forgotten base is still tracked")
			}
		})
	}
}

// TestMergeTrainBuild_UnapprovedHeadExcluded (R6): an intent-bearing entry
// whose head carries no approval while the review stage declares an approval
// gate builds nothing and creates no ref. The admission eligibility (R2 veto
// only, for an intent-bearing entry) passes this fixture, asserted, so the
// fold check is the only control in the path.
func TestMergeTrainBuild_UnapprovedHeadExcluded(t *testing.T) {
	f := newTrainBuildFixture(t)
	r, e := f.member("a", "H1", 30*time.Second, []byte(mqeSpecYAML))
	f.gh.setReviewSnapshot(r.pr, mcqReviewSnapshot{Author: mcqActor{Typename: "User", Login: "pr-opener", ID: 1}})
	f.exec(`UPDATE merge_candidate_queue_entries SET merge_intent_at = clock_timestamp(), merge_intent_sequence = 1 WHERE id = $1`, e)
	ctx := context.Background()
	if elig := f.srv.mergeQueueAdmissionEligibilityAt(ctx, f.runRow(r), "H1", mergeQueueAnchorFor(f.readEntry(e))); !elig.Eligible {
		t.Fatalf("fixture: admission eligibility = %+v, want eligible (only the fold may refuse)", elig)
	}
	d, err := f.srv.forgeApprovalFold(ctx, f.runRow(r), "H1")
	if err != nil || !d.Declared || d.Result == forgeApprovalApproved {
		t.Fatalf("fixture: fold = %+v, %v; want a declared, unapproved head", d, err)
	}
	if res := f.build(3); len(res.Built) != 0 || len(f.fg.created) != 0 {
		t.Fatalf("built %d (refs %v) for an unapproved head", len(res.Built), f.fg.created)
	}
}

// errCreateRefForge fails CreateRef.
type errCreateRefForge struct{ *trainFakeForge }

func (errCreateRefForge) CreateRef(context.Context, forge.CredentialScope, forge.RepoRef, string, string) error {
	return errors.New("create ref fault")
}

// TestMergeTrainBuild_MembershipRefusalsTruncate: every membership refusal
// stops the build at that slot with its reason and creates nothing.
func TestMergeTrainBuild_MembershipRefusalsTruncate(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(f *trainBuildFixture, runs []*mcqRun)
	}{
		{"no run repository", "no run repository is wired", func(f *trainBuildFixture, _ []*mcqRun) { f.srv.cfg.RunRepo = nil }},
		{"run unreadable", "is unreadable", func(f *trainBuildFixture, runs []*mcqRun) {
			rr := &faultRunRepo{Repository: f.srv.cfg.RunRepo, getRun: map[uuid.UUID]bool{runs[0].id: true}}
			rr.armed.Store(true)
			f.srv.cfg.RunRepo = rr
		}},
		{"eligibility undeterminable", "ineligible: undeterminable", func(f *trainBuildFixture, _ []*mcqRun) { f.srv.cfg.GitHub = nil }},
		{"pull request unreadable", "the pull request is unreadable", func(f *trainBuildFixture, runs []*mcqRun) { delete(f.fg.prs, runs[0].pr) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTrainBuildFixture(t)
			runs, _ := f.three()
			tc.setup(f, runs)
			res := f.build(3)
			if len(res.Built) != 0 || !strings.Contains(res.Stopped, tc.want) {
				t.Fatalf("build = %+v, want stopped naming %q", res, tc.want)
			}
			if n := f.countCandidatesWhere(`true`); n != 0 || len(f.fg.created) != 0 {
				t.Fatalf("%d candidates, refs %v; want none", n, f.fg.created)
			}
		})
	}
}

// TestMergeTrainBuild_FaultsStopTheBuild: an unreadable base tip or tree, a
// failed CreateRef (whose invalidation also fails), a refused conflict hold,
// a barrier write fault, depth 1 and a non-train store each stop the build
// with nothing built past the fault.
func TestMergeTrainBuild_FaultsStopTheBuild(t *testing.T) {
	t.Run("depth 1 or no train store", func(t *testing.T) {
		f := newTrainBuildFixture(t)
		f.three()
		if res := f.build(1); res.Stopped != "no train store" || len(res.Built) != 0 {
			t.Fatalf("depth-1 build = %+v", res)
		}
		f.srv.cfg.MergeQueue = plainQueueStore{f.store}
		if res := f.build(3); res.Stopped != "no train store" || len(res.Built) != 0 {
			t.Fatalf("plain-store build = %+v", res)
		}
	})
	t.Run("base tip unreadable", func(t *testing.T) {
		f := newTrainBuildFixture(t)
		f.three()
		delete(f.fg.refs, mcqBase)
		if res := f.build(3); res.Stopped != "the base tip is unreadable" || len(f.fg.created) != 0 {
			t.Fatalf("build = %+v, refs %v", res, f.fg.created)
		}
	})
	t.Run("base tip tree unreadable", func(t *testing.T) {
		f := newTrainBuildFixture(t)
		f.three()
		delete(f.fg.commits, "B")
		if res := f.build(3); res.Stopped != "the base tip's tree is unreadable" || len(f.fg.created) != 0 {
			t.Fatalf("build = %+v, refs %v", res, f.fg.created)
		}
	})
	t.Run("create ref fails and its invalidation fails", func(t *testing.T) {
		f := newTrainBuildFixture(t)
		f.three()
		f.srv.train.forge = errCreateRefForge{f.fg}
		fs := newFaultTrainStore(f, true, map[string]faultSpec{"InvalidateCandidate": {n: -1}})
		if res := f.build(3); res.Stopped != "create ref failed" || len(res.Built) != 0 || fs.hit("InvalidateCandidate") != 1 {
			t.Fatalf("build = %+v (%d invalidate faults)", res, fs.hit("InvalidateCandidate"))
		}
		if n := f.countCandidatesWhere(`state = 'building'`); n != 1 {
			t.Fatalf("%d building candidates, want the unbuilt one left for build_stale", n)
		}
	})
	t.Run("conflict hold refused", func(t *testing.T) {
		f := newTrainBuildFixture(t)
		f.three()
		f.fg.conflict["H2"] = true
		newFaultTrainStore(f, true, map[string]faultSpec{"HoldForConflict": {n: -1}})
		if res := f.build(3); res.Stopped != "merge conflict held" || len(res.Built) != 1 {
			t.Fatalf("build = %+v, want C1 built and the conflict stop", res)
		}
	})
	t.Run("no-verify barrier write fails", func(t *testing.T) {
		f := newTrainBuildFixture(t)
		f.member("nv", "H1", 30*time.Second, nil)
		fs := newFaultTrainStore(f, true, map[string]faultSpec{"SetTrainBarrier": {n: -1}})
		if res := f.build(3); res.Stopped != "no_verify_command" || fs.hit("SetTrainBarrier") != 1 {
			t.Fatalf("build = %+v (%d barrier faults), want the no-verify stop", res, fs.hit("SetTrainBarrier"))
		}
	})
}

// TestMergeTrainBuild_CandidateBuiltAppendBestEffort: an unwired audit
// repository or a failed append leaves the build itself standing.
func TestMergeTrainBuild_CandidateBuiltAppendBestEffort(t *testing.T) {
	f := newTrainBuildFixture(t)
	runs, _ := f.three()
	ar := &faultAuditRepo{Repository: f.srv.cfg.AuditRepo, append: map[string]bool{mergeQueueCandidateBuiltCategory: true}}
	ar.armed.Store(true)
	f.srv.cfg.AuditRepo = ar
	res := f.build(3)
	f.srv.cfg.AuditRepo = ar.Repository
	if len(res.Built) != 3 {
		t.Fatalf("build = %+v, want 3 built despite the append fault", res)
	}
	if n := len(f.rows(runs[0], mergeQueueCandidateBuiltCategory)); n != 0 {
		t.Fatalf("%d built rows, want none (the append failed)", n)
	}
	f.srv.cfg.AuditRepo = nil
	f.srv.appendTrainCandidateBuilt(context.Background(), mqtBase, res.Built[0])
	f.srv.cfg.AuditRepo = ar.Repository
	if n := len(f.rows(runs[0], mergeQueueCandidateBuiltCategory)); n != 0 {
		t.Fatalf("%d built rows with no audit repository, want none", n)
	}
}

// TestTrainForgeFor: the injected train forge wins, the GitHub client is the
// fallback, and a run with no installation or an unparseable repository has
// none.
func TestTrainForgeFor(t *testing.T) {
	f := newTrainBuildFixture(t)
	r := f.seed("tf", "H1", nil)
	runRow, err := f.repo.GetRun(context.Background(), r.id)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if fg, _, repo, ok := f.srv.trainForgeFor(runRow); !ok || fg != trainForge(f.fg) || repo.Name != "y" {
		t.Fatalf("injected forge: ok %v repo %+v", ok, repo)
	}
	f.srv.train.forge = nil
	if fg, _, _, ok := f.srv.trainForgeFor(runRow); !ok || fg == nil {
		t.Fatal("the GitHub client is not the fallback train forge")
	}
	if _, _, _, ok := f.srv.trainForgeFor(nil); ok {
		t.Fatal("a nil run resolved a forge")
	}
	bad := *runRow
	bad.Repo = "not-a-repo"
	if _, _, _, ok := f.srv.trainForgeFor(&bad); ok {
		t.Fatal("an unparseable repository resolved a forge")
	}
}

// TestNewTrainInvalidationHook: the exported constructor publishes an
// invalidated candidate's branch to the pending set.
func TestNewTrainInvalidationHook(t *testing.T) {
	f := newTrainBuildFixture(t)
	f.three()
	pending := &TrainPendingSet{}
	store := mergequeue.NewPostgresStore(f.pool, mergequeue.WithInvalidationHook(NewTrainInvalidationHook(pending)))
	f.store, f.srv.cfg.MergeQueue = store, store
	res := f.build(2)
	if len(res.Built) != 2 {
		t.Fatalf("build = %+v", res)
	}
	if _, err := store.InvalidateCandidate(context.Background(), res.Built[1].Ref(), mergequeue.CauseBranchMissing); err != nil {
		t.Fatalf("InvalidateCandidate: %v", err)
	}
	recs := pending.forBase(mqtBase)
	if len(recs) != 1 || recs[0].CandidateID != res.Built[1].ID || recs[0].Branch != trainCandidateBranch(mqtBase, res.Built[1].ID) {
		t.Fatalf("pending = %+v, want C2's record", recs)
	}
}
