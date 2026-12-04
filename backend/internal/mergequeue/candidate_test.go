package mergequeue

// candidate_test.go pins the speculative train's candidate store (ADR-150
// D6, D7; #5646): CreateCandidate's refusals and at-most-d cap, the D7 fence
// on every candidate result (identity, from-state, caller epoch, candidate
// epoch = entry epoch), verdict reuse on the three-part key, the test-merge
// wait start, the landing reservation and the train-conflict hold. Bad state
// is seeded BY CONSTRUCTION (direct SQL, reorder_test.go's fixtures); every
// refusal re-reads committed state after the call returns.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const testVerifyConfig = "scripts/test verify"

// trainFix is a hooked store over a train row and held entries [A, B, C]
// (enqueued 30s, 20s, 10s ago) holding no candidates.
type trainFix struct {
	*fixture
	s       *PostgresStore
	h       *hookCapture
	trainID uuid.UUID
	a, b, c uuid.UUID
}

func newTrainFix(t *testing.T) *trainFix {
	t.Helper()
	f := newFixture(t)
	s, h := f.hooked()
	tf := &trainFix{fixture: f, s: s, h: h, trainID: f.seedTrainRow(mainBase())}
	tf.a = f.seedTrainEntry(StateHeld, 30*time.Second)
	tf.b = f.seedTrainEntry(StateHeld, 20*time.Second)
	tf.c = f.seedTrainEntry(StateHeld, 10*time.Second)
	return tf
}

// req is a valid CreateCandidateRequest for entry at position on pred (nil:
// the base tip) at the train's current revision, depth 3.
func (f *trainFix) req(entry uuid.UUID, position int, pred *Candidate) CreateCandidateRequest {
	f.t.Helper()
	r := CreateCandidateRequest{Base: mainBase(), EntryID: entry, Position: position,
		PredecessorSHA: "base-tip", PredecessorTreeSHA: "base-tree", HeadSHA: f.entry(entry).AnchoredHeadSHA,
		VerifyConfig: testVerifyConfig, Depth: 3, TrainRevision: f.trainRevision(f.trainID)}
	if pred != nil {
		r.PredecessorCandidateID, r.PredecessorSHA, r.PredecessorTreeSHA = pred.ID, pred.CandidateSHA, pred.CandidateTreeSHA
	}
	return r
}

func (f *trainFix) create(r CreateCandidateRequest) Candidate {
	f.t.Helper()
	c, err := f.s.CreateCandidate(context.Background(), r)
	if err != nil {
		f.t.Fatalf("CreateCandidate(%+v): %v", r, err)
	}
	return c
}

// built creates entry's candidate at position on pred and builds it (tree
// "t-<entry>").
func (f *trainFix) built(entry uuid.UUID, position int, pred *Candidate) Candidate {
	f.t.Helper()
	c := f.create(f.req(entry, position, pred))
	got, err := f.s.MarkBuilt(context.Background(), c.Ref(), "c-"+entry.String(), "t-"+entry.String())
	if err != nil {
		f.t.Fatalf("MarkBuilt(%s): %v", c.ID, err)
	}
	return got
}

// passed is built plus a passing verdict.
func (f *trainFix) passed(entry uuid.UUID, position int, pred *Candidate) Candidate {
	f.t.Helper()
	c := f.built(entry, position, pred)
	got, err := f.s.RecordVerdict(context.Background(), c.Ref(), VerdictPassed)
	if err != nil {
		f.t.Fatalf("RecordVerdict(%s): %v", c.ID, err)
	}
	return got
}

func (f *fixture) countWhere(table, where string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table+` WHERE `+where, args...).Scan(&n); err != nil {
		f.t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (f *fixture) countCandidates() int { return f.countWhere("merge_queue_candidates", "true") }
func (f *fixture) countVerdicts() int   { return f.countWhere("merge_queue_verdicts", "true") }

// readCandidate reads a candidate row directly, bypassing the store's paths.
func (f *fixture) readCandidate(id uuid.UUID) Candidate {
	f.t.Helper()
	c, err := scanCandidate(f.pool.QueryRow(context.Background(), `SELECT `+candidateCols+candidateFrom+` WHERE c.id = $1`, id))
	if err != nil {
		f.t.Fatalf("read candidate %s: %v", id, err)
	}
	return c
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

// ---- CreateCandidate ----

// TestCreateCandidate_ChainAndReads: position 1 builds on the base tip,
// position 2 on C₁; rows carry the creation revision and the entry's epoch,
// a base with no train row gets one, and Candidates lists slot order.
func TestCreateCandidate_ChainAndReads(t *testing.T) {
	f := newTrainFix(t)
	f.exec(`UPDATE merge_queue_trains SET revision = 4 WHERE id = $1`, f.trainID)
	f.exec(`UPDATE merge_candidate_queue_entries SET admission_epoch = 3 WHERE id = $1`, f.a)
	a := f.built(f.a, 1, nil)
	b := f.create(f.req(f.b, 2, &a))
	if a.TrainRevision != 4 || a.AdmissionEpoch != 3 || a.PredecessorCandidateID != uuid.Nil || a.State != CandidateVerifying ||
		a.CandidateSHA != "c-"+f.a.String() || a.Base != mainBase() || a.TrainID != f.trainID {
		t.Fatalf("A = %+v", a)
	}
	if b.State != CandidateBuilding || b.Position != 2 || b.PredecessorCandidateID != a.ID || b.PredecessorSHA != a.CandidateSHA ||
		b.PredecessorTreeSHA != a.CandidateTreeSHA || b.CandidateSHA != "" || b.AdmissionEpoch != 0 {
		t.Fatalf("B = %+v", b)
	}
	list, err := f.s.Candidates(context.Background(), mainBase())
	if err != nil || len(list) != 2 || list[0].ID != a.ID || list[1].ID != b.ID {
		t.Fatalf("Candidates = %+v, %v; want [A, B]", list, err)
	}
	if other, err := f.s.Candidates(context.Background(), Base{AccountID: uuid.NewString(), Repo: testRepo, BaseRef: "main"}); err != nil || len(other) != 0 {
		t.Fatalf("another account's Candidates = %+v, %v; want none", other, err)
	}
	if rev := f.trainRevision(f.trainID); rev != 4 {
		t.Fatalf("revision = %d, want 4 (a create changes no slot)", rev)
	}
	f.expectHook(f.h, nil, CauseEntryJoined)

	// A base with no train row: the create inserts it at revision 0.
	release := f.seedTrainEntry(StateHeld, time.Second)
	f.exec(`UPDATE merge_candidate_queue_entries SET base_ref = 'release' WHERE id = $1`, release)
	r := f.req(release, 1, nil)
	r.Base.BaseRef, r.TrainRevision = "release", 0
	c := f.create(r)
	if tr, ok, err := f.s.Train(context.Background(), r.Base); err != nil || !ok || tr.ID != c.TrainID || tr.Revision != 0 {
		t.Fatalf("Train(release) = %+v, %v, %v; want the created row", tr, ok, err)
	}
}

// TestCreateCandidate_Refusals: one arm per refusal, each asserting the
// refusal's identity and an unchanged committed candidate count.
func TestCreateCandidate_Refusals(t *testing.T) {
	type arm struct {
		name string
		// setup seeds the bad state and returns the request.
		setup func(f *trainFix) CreateCandidateRequest
		store func(f *trainFix) *PostgresStore
		want  error
	}
	arms := []arm{
		{name: "invalid request", want: ErrInvalidRequest, setup: func(f *trainFix) CreateCandidateRequest {
			r := f.req(f.a, 1, nil)
			r.Position = 0
			return r
		}},
		{name: "position 1 naming a predecessor", want: ErrInvalidRequest, setup: func(f *trainFix) CreateCandidateRequest {
			r := f.req(f.a, 1, nil)
			r.PredecessorCandidateID = uuid.New()
			return r
		}},
		{name: "no hook", want: ErrNoInvalidationHook, store: func(f *trainFix) *PostgresStore { return f.store },
			setup: func(f *trainFix) CreateCandidateRequest { return f.req(f.a, 1, nil) }},
		{name: "stopped", want: ErrTrainStopped, setup: func(f *trainFix) CreateCandidateRequest {
			f.exec(`UPDATE merge_queue_trains SET stopped = true, stopped_at = clock_timestamp(), stop_reason = 'post_check_mismatch' WHERE id = $1`, f.trainID)
			return f.req(f.a, 1, nil)
		}},
		{name: "stale revision", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			r := f.req(f.a, 1, nil)
			f.exec(`UPDATE merge_queue_trains SET revision = revision + 1 WHERE id = $1`, f.trainID)
			return r
		}},
		{name: "inactive", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			f.exec(`UPDATE merge_candidate_queue_entries SET state = 'merged', settled_at = clock_timestamp() WHERE id = $1`, f.a)
			return f.req(f.a, 1, nil)
		}},
		{name: "yielded", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			f.markYielded(f.a, "awaiting_approval", time.Second)
			return f.req(f.a, 1, nil)
		}},
		{name: "conflict-held", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			f.exec(`UPDATE merge_candidate_queue_entries SET train_conflict_at = clock_timestamp() WHERE id = $1`, f.a)
			return f.req(f.a, 1, nil)
		}},
		{name: "other account", want: ErrNotFound, setup: func(f *trainFix) CreateCandidateRequest {
			acct := uuid.New()
			f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "mq-"+acct.String())
			f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, f.runOf(f.a))
			return f.req(f.a, 1, nil)
		}},
		{name: "head mismatch", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			r := f.req(f.a, 1, nil)
			r.HeadSHA = "not-the-anchor"
			return r
		}},
		{name: "wrong position", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			return f.req(f.b, 1, nil)
		}},
		{name: "behind a barrier", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			a := f.built(f.a, 1, nil)
			f.exec(`UPDATE merge_candidate_queue_entries SET train_barrier = 'no_verify_command' WHERE id = $1`, f.b)
			return f.req(f.c, 2, &a)
		}},
		{name: "predecessor wrong id", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			a := f.built(f.a, 1, nil)
			a.ID = uuid.New()
			return f.req(f.b, 2, &a)
		}},
		{name: "predecessor unbuilt", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			a := f.create(f.req(f.a, 1, nil))
			a.CandidateSHA, a.CandidateTreeSHA = "guess", "guess-tree"
			return f.req(f.b, 2, &a)
		}},
		{name: "predecessor sha", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			a := f.built(f.a, 1, nil)
			a.CandidateSHA = "other-sha"
			return f.req(f.b, 2, &a)
		}},
		{name: "predecessor tree", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			a := f.built(f.a, 1, nil)
			a.CandidateTreeSHA = "other-tree"
			return f.req(f.b, 2, &a)
		}},
		{name: "existing live candidate", want: ErrStaleCandidate, setup: func(f *trainFix) CreateCandidateRequest {
			f.create(f.req(f.a, 1, nil))
			return f.req(f.a, 1, nil)
		}},
		{name: "at-most-d cap", want: ErrTrainFull, setup: func(f *trainFix) CreateCandidateRequest {
			a := f.built(f.a, 1, nil)
			b := f.built(f.b, 2, &a)
			r := f.req(f.c, 3, &b) // valid in every other respect
			r.Depth = 2
			return r
		}},
	}
	for _, tc := range arms {
		t.Run(tc.name, func(t *testing.T) {
			f := newTrainFix(t)
			r := tc.setup(f)
			before := f.countCandidates()
			s := f.s
			if tc.store != nil {
				s = tc.store(f)
			}
			_, err := s.CreateCandidate(context.Background(), r)
			wantErr(t, err, tc.want)
			if after := f.countCandidates(); after != before {
				t.Fatalf("candidate count %d -> %d, want unchanged", before, after)
			}
		})
	}
}

// TestCreateCandidate_ConcurrentCreatesOneLive: two concurrent creates for
// one entry serialize on the base lock; exactly one commits.
func TestCreateCandidate_ConcurrentCreatesOneLive(t *testing.T) {
	f := newTrainFix(t)
	r := f.req(f.a, 1, nil)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); _, errs[i] = f.s.CreateCandidate(context.Background(), r) }()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, ErrStaleCandidate):
			t.Fatalf("losing create err = %v, want ErrStaleCandidate", err)
		}
	}
	if ok != 1 || f.countCandidates() != 1 {
		t.Fatalf("%d creates succeeded, %d rows; want exactly one", ok, f.countCandidates())
	}
}

// ---- the D7 fence ----

// TestMarkBuilt_AndRecordVerdict_CAS: each fence term refuses on its own,
// writing nothing: the state is unchanged and no verdict row exists.
func TestMarkBuilt_AndRecordVerdict_CAS(t *testing.T) {
	arms := []struct {
		name string
		// mutate seeds the staleness and returns the ref the commit carries.
		mutate func(f *trainFix, c Candidate) CandidateRef
		want   CandidateState
	}{
		{name: "stale identity (invalidated after build)", want: CandidateInvalidated, mutate: func(f *trainFix, c Candidate) CandidateRef {
			f.exec(`UPDATE merge_queue_candidates SET state = 'invalidated', invalidation_cause = 'head_changed', invalidated_at = clock_timestamp() WHERE id = $1`, c.ID)
			return c.Ref()
		}},
		{name: "stale creation revision", want: CandidateVerifying, mutate: func(_ *trainFix, c Candidate) CandidateRef {
			ref := c.Ref()
			ref.TrainRevision++
			return ref
		}},
		{name: "stale caller epoch", want: CandidateVerifying, mutate: func(_ *trainFix, c Candidate) CandidateRef {
			ref := c.Ref()
			ref.AdmissionEpoch++
			return ref
		}},
		{name: "candidate epoch behind entry epoch", want: CandidateVerifying, mutate: func(f *trainFix, c Candidate) CandidateRef {
			f.exec(`UPDATE merge_candidate_queue_entries SET admission_epoch = admission_epoch + 1 WHERE id = $1`, c.EntryID)
			return c.Ref()
		}},
	}
	for _, tc := range arms {
		t.Run(tc.name, func(t *testing.T) {
			f := newTrainFix(t)
			c := f.built(f.a, 1, nil)
			ref := tc.mutate(f, c)
			_, err := f.s.RecordVerdict(context.Background(), ref, VerdictPassed)
			wantErr(t, err, ErrStaleCandidate)
			if got := f.readCandidate(c.ID); got.State != tc.want {
				t.Fatalf("state = %s, want %s", got.State, tc.want)
			}
			if n := f.countVerdicts(); n != 0 {
				t.Fatalf("verdict rows = %d, want 0", n)
			}
		})
	}
	t.Run("MarkBuilt from verifying", func(t *testing.T) {
		f := newTrainFix(t)
		c := f.built(f.a, 1, nil)
		_, err := f.s.MarkBuilt(context.Background(), c.Ref(), "rebuilt", "rebuilt-tree")
		wantErr(t, err, ErrStaleCandidate)
		if got := f.readCandidate(c.ID); got.CandidateSHA != c.CandidateSHA || got.State != CandidateVerifying {
			t.Fatalf("candidate = %+v, want unchanged", got)
		}
	})
	t.Run("MarkBuilt stale caller epoch", func(t *testing.T) {
		f := newTrainFix(t)
		c := f.create(f.req(f.a, 1, nil))
		ref := c.Ref()
		ref.AdmissionEpoch++
		_, err := f.s.MarkBuilt(context.Background(), ref, "c", "t")
		wantErr(t, err, ErrStaleCandidate)
		if got := f.readCandidate(c.ID); got.CandidateSHA != "" || got.State != CandidateBuilding {
			t.Fatalf("candidate = %+v, want unbuilt", got)
		}
	})
}

// TestRecordVerdict_HeldBuiltCandidateCommitsAfterAdmission (approval
// condition 2): a candidate built while its entry was held commits after
// admission at the epoch admission handed out, while a commit carrying the
// pre-bump epoch, and one after a stale re-claim, change nothing.
func TestRecordVerdict_HeldBuiltCandidateCommitsAfterAdmission(t *testing.T) {
	f := newTrainFix(t)
	c := f.built(f.a, 1, nil)
	held := c.Ref()
	adm, err := f.s.AdmitNext(context.Background(), mainBase())
	if err != nil || !adm.Admitted || adm.Entry.ID != f.a || adm.Entry.AdmissionEpoch != held.AdmissionEpoch+1 {
		t.Fatalf("AdmitNext = %+v, %v; want A admitted with its epoch bumped", adm, err)
	}
	_, err = f.s.RecordVerdict(context.Background(), held, VerdictPassed)
	wantErr(t, err, ErrStaleCandidate)
	if got := f.readCandidate(c.ID); got.State != CandidateVerifying || f.countVerdicts() != 0 {
		t.Fatalf("pre-bump commit wrote: %+v", got)
	}
	admitted := CandidateRef{ID: c.ID, TrainRevision: c.TrainRevision, AdmissionEpoch: adm.Entry.AdmissionEpoch}
	got, err := f.s.RecordVerdict(context.Background(), admitted, VerdictPassed)
	if err != nil || got.State != CandidatePassed {
		t.Fatalf("RecordVerdict after admission = %+v, %v; want passed", got, err)
	}

	f.backdateStale(f.a)
	re, err := f.s.AdmitNext(context.Background(), mainBase())
	if err != nil || !re.Readmitted || re.Entry.AdmissionEpoch != admitted.AdmissionEpoch+1 {
		t.Fatalf("re-claim = %+v, %v; want a stale re-claim", re, err)
	}
	_, err = f.s.StartTestMergeWait(context.Background(), admitted, time.Hour)
	wantErr(t, err, ErrStaleCandidate)
	if got := f.readCandidate(c.ID); got.TestMergeWaitStartedAt != nil {
		t.Fatalf("stale-epoch commit stamped the wait: %+v", got)
	}
	reclaimed := admitted
	reclaimed.AdmissionEpoch = re.Entry.AdmissionEpoch
	if w, err := f.s.StartTestMergeWait(context.Background(), reclaimed, time.Hour); err != nil || !w.Started {
		t.Fatalf("StartTestMergeWait after re-claim = %+v, %v; want started", w, err)
	}
}

func TestRecordVerdict_RefusesNotRequired(t *testing.T) {
	f := newTrainFix(t)
	c := f.built(f.a, 1, nil)
	_, err := f.s.RecordVerdict(context.Background(), c.Ref(), VerdictOutcome("not_required"))
	wantErr(t, err, ErrInvalidRequest)
	if got := f.readCandidate(c.ID); got.State != CandidateVerifying || f.countVerdicts() != 0 {
		t.Fatalf("not_required wrote: %+v, %d verdicts", got, f.countVerdicts())
	}
}

// ---- verdict reuse ----

// seedVerdict inserts a verdict row by construction.
func (f *fixture) seedVerdict(k VerdictKey, outcome VerdictOutcome) {
	f.t.Helper()
	f.exec(`INSERT INTO merge_queue_verdicts (account_id, repo, verify_config, predecessor_tree_sha, candidate_tree_sha, outcome)
VALUES ($1, $2, $3, $4, $5, $6)`, acctArg(k.AccountID), k.Repo, k.VerifyConfig, k.PredecessorTreeSHA, k.CandidateTreeSHA, string(outcome))
}

// TestReusableVerdict_HitAndMissPerKeyTerm: an exact hit, then one miss arm
// per WHERE term, each differing from the recorded verdict in that term only.
func TestReusableVerdict_HitAndMissPerKeyTerm(t *testing.T) {
	f := newFixture(t)
	acct := uuid.NewString()
	key := VerdictKey{AccountID: acct, Repo: testRepo, VerifyConfig: testVerifyConfig, PredecessorTreeSHA: "p", CandidateTreeSHA: "c"}
	f.seedVerdict(key, VerdictFailed)
	v, ok, err := f.store.ReusableVerdict(context.Background(), key)
	if err != nil || !ok || v.Outcome != VerdictFailed || v.Key != key {
		t.Fatalf("exact key = %+v, %v, %v; want the failed verdict", v, ok, err)
	}
	for name, mutate := range map[string]func(*VerdictKey){
		"account":          func(k *VerdictKey) { k.AccountID = uuid.NewString() },
		"untenanted":       func(k *VerdictKey) { k.AccountID = "" },
		"repo":             func(k *VerdictKey) { k.Repo = "kuhlman-labs/other" },
		"verify config":    func(k *VerdictKey) { k.VerifyConfig = "make check" },
		"predecessor tree": func(k *VerdictKey) { k.PredecessorTreeSHA = "p2" },
		"candidate tree":   func(k *VerdictKey) { k.CandidateTreeSHA = "c2" },
	} {
		k := key
		mutate(&k)
		if v, ok, err := f.store.ReusableVerdict(context.Background(), k); err != nil || ok {
			t.Fatalf("%s miss = %+v, %v, %v; want no verdict", name, v, ok, err)
		}
	}
	if _, _, err := f.store.ReusableVerdict(context.Background(), VerdictKey{Repo: testRepo}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("partial key err = %v, want ErrInvalidRequest", err)
	}
}

// TestReusableVerdict_UntenantedPersistsAndIsReused: an untenanted verdict
// recorded twice on one key is ONE row with the latest outcome (the
// expression-index ON CONFLICT inference), reused by an untenanted lookup
// only; a tenanted verdict on the same key is its own row and scope.
func TestReusableVerdict_UntenantedPersistsAndIsReused(t *testing.T) {
	f := newTrainFix(t)
	first := f.passed(f.a, 1, nil)
	f.exec(`UPDATE merge_queue_candidates SET state = 'invalidated', invalidation_cause = 'head_changed', invalidated_at = clock_timestamp() WHERE id = $1`, first.ID)
	second := f.built(f.a, 1, nil) // same verify config and both trees
	if _, err := f.s.RecordVerdict(context.Background(), second.Ref(), VerdictFailed); err != nil {
		t.Fatalf("RecordVerdict(second): %v", err)
	}
	key := verdictKeyOf(second)
	if key != verdictKeyOf(first) || key.AccountID != "" {
		t.Fatalf("keys differ or tenanted: %+v vs %+v", key, verdictKeyOf(first))
	}
	if n := f.countVerdicts(); n != 1 {
		t.Fatalf("verdict rows = %d, want 1 (one key, latest wins)", n)
	}
	v, ok, err := f.s.ReusableVerdict(context.Background(), key)
	if err != nil || !ok || v.Outcome != VerdictFailed || v.SourceCandidateID != second.ID {
		t.Fatalf("untenanted lookup = %+v, %v, %v; want the latest (failed) from the second candidate", v, ok, err)
	}
	tenanted := key
	tenanted.AccountID = uuid.NewString()
	if _, ok, _ := f.s.ReusableVerdict(context.Background(), tenanted); ok {
		t.Fatalf("a tenanted lookup reused the untenanted verdict")
	}
	f.seedVerdict(tenanted, VerdictPassed)
	if n := f.countVerdicts(); n != 2 {
		t.Fatalf("verdict rows = %d, want 2 (tenanted is distinct)", n)
	}
	if v, ok, _ := f.s.ReusableVerdict(context.Background(), tenanted); !ok || v.Outcome != VerdictPassed {
		t.Fatalf("tenanted lookup = %+v, %v; want its own passed verdict", v, ok)
	}
	if v, _, _ := f.s.ReusableVerdict(context.Background(), key); v.Outcome != VerdictFailed {
		t.Fatalf("untenanted lookup after a tenanted row = %+v, want failed", v)
	}
}

func TestAdoptVerdict_ExactKeyOnly(t *testing.T) {
	f := newTrainFix(t)
	c := f.built(f.a, 1, nil)
	near := verdictKeyOf(c)
	near.CandidateTreeSHA = "another-tree"
	f.seedVerdict(near, VerdictPassed)
	_, err := f.s.AdoptVerdict(context.Background(), c.Ref())
	wantErr(t, err, ErrNoReusableVerdict)
	if got := f.readCandidate(c.ID); got.State != CandidateVerifying || got.VerdictReused {
		t.Fatalf("near-key adopt wrote: %+v", got)
	}
	f.seedVerdict(verdictKeyOf(c), VerdictFailed)
	got, err := f.s.AdoptVerdict(context.Background(), c.Ref())
	if err != nil || got.State != CandidateFailed || !got.VerdictReused {
		t.Fatalf("exact-key adopt = %+v, %v; want failed, verdict_reused", got, err)
	}
	ref := got.Ref()
	if _, err := f.s.AdoptVerdict(context.Background(), ref); !errors.Is(err, ErrStaleCandidate) {
		t.Fatalf("adopt from failed err = %v, want ErrStaleCandidate", err)
	}
}

// ---- test-merge wait ----

// TestStartTestMergeWait_PersistsStartOnce (binding assertion): the start is
// stamped ONCE, on the database clock, survives a re-read through a fresh
// store, and expiry is judged against it on the database clock.
func TestStartTestMergeWait_PersistsStartOnce(t *testing.T) {
	f := newTrainFix(t)
	c := f.passed(f.a, 1, nil)
	before, err := f.store.DatabaseNow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w1, err := f.s.StartTestMergeWait(context.Background(), c.Ref(), time.Hour)
	if err != nil || !w1.Started || w1.Expired || w1.Remaining <= 0 || w1.Candidate.TestMergeWaitStartedAt == nil {
		t.Fatalf("first StartTestMergeWait = %+v, %v; want started, not expired", w1, err)
	}
	after, err := f.store.DatabaseNow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	start := *w1.Candidate.TestMergeWaitStartedAt
	if start.Before(before) || start.After(after) {
		t.Fatalf("start %s outside the database clock window [%s, %s]", start, before, after)
	}
	w2, err := NewPostgresStore(f.pool, WithInvalidationHook(f.h.hook)).StartTestMergeWait(context.Background(), c.Ref(), time.Hour)
	if err != nil || w2.Started || !w2.Candidate.TestMergeWaitStartedAt.Equal(start) {
		t.Fatalf("second StartTestMergeWait = %+v, %v; want the first start kept", w2, err)
	}
	if got := f.readCandidate(c.ID); got.TestMergeWaitStartedAt == nil || !got.TestMergeWaitStartedAt.Equal(start) {
		t.Fatalf("re-read start = %v, want %s", got.TestMergeWaitStartedAt, start)
	}
	f.exec(`UPDATE merge_queue_candidates SET test_merge_wait_started_at = clock_timestamp() - interval '2 hours' WHERE id = $1`, c.ID)
	backdated := f.readCandidate(c.ID).TestMergeWaitStartedAt
	w3, err := f.s.StartTestMergeWait(context.Background(), c.Ref(), time.Hour)
	if err != nil || w3.Started || !w3.Expired || w3.Remaining != 0 || !w3.Candidate.TestMergeWaitStartedAt.Equal(*backdated) {
		t.Fatalf("expired StartTestMergeWait = %+v, %v; want expired against the kept start", w3, err)
	}
	if _, err := f.s.StartTestMergeWait(context.Background(), c.Ref(), 0); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero window err = %v, want ErrInvalidRequest", err)
	}
	v := f.built(f.b, 2, &c)
	_, err = f.s.StartTestMergeWait(context.Background(), v.Ref(), time.Hour)
	wantErr(t, err, ErrStaleCandidate)
	if got := f.readCandidate(v.ID); got.TestMergeWaitStartedAt != nil {
		t.Fatalf("a verifying candidate's wait was stamped")
	}
}

// ---- landing reservation ----

// TestReserveLanding_ReservesTheHead: a passed head candidate at the current
// revision reserves; UnresolvedReservation reads it, account-scoped.
func TestReserveLanding_ReservesTheHead(t *testing.T) {
	f := newTrainFix(t)
	a := f.passed(f.a, 1, nil)
	r, err := f.s.ReserveLanding(context.Background(), a.Ref(), f.trainRevision(f.trainID))
	if err != nil || r.CandidateID != a.ID || r.EntryID != f.a || r.HeadSHA != a.HeadSHA || r.CandidateSHA != a.CandidateSHA ||
		r.TrainID != f.trainID || r.ResolvedAt != nil || r.Base != mainBase() {
		t.Fatalf("ReserveLanding = %+v, %v", r, err)
	}
	got, ok, err := f.s.UnresolvedReservation(context.Background(), mainBase())
	if err != nil || !ok || got.ID != r.ID {
		t.Fatalf("UnresolvedReservation = %+v, %v, %v; want %s", got, ok, err, r.ID)
	}
	if _, ok, err := f.s.UnresolvedReservation(context.Background(), Base{AccountID: uuid.NewString(), Repo: testRepo, BaseRef: "main"}); err != nil || ok {
		t.Fatalf("another account's UnresolvedReservation found=%v, %v; want none", ok, err)
	}
}

// TestReserveLanding_Refusals: one arm per refusal, each re-reading the
// committed reservation count.
func TestReserveLanding_Refusals(t *testing.T) {
	arms := []struct {
		name string
		// setup returns the ref and the revision the caller observed.
		setup func(f *trainFix) (CandidateRef, int64)
		want  error
		count int
	}{
		{name: "second reservation", want: ErrReservationHeld, count: 1, setup: func(f *trainFix) (CandidateRef, int64) {
			a := f.passed(f.a, 1, nil)
			b := f.passed(f.b, 2, &a)
			f.seedReservation(b.ID) // the base's one unresolved reservation, on another candidate
			return a.Ref(), f.trainRevision(f.trainID)
		}},
		{name: "stopped", want: ErrTrainStopped, setup: func(f *trainFix) (CandidateRef, int64) {
			a := f.passed(f.a, 1, nil)
			f.exec(`UPDATE merge_queue_trains SET stopped = true, stopped_at = clock_timestamp(), stop_reason = 'post_check_mismatch' WHERE id = $1`, f.trainID)
			return a.Ref(), f.trainRevision(f.trainID)
		}},
		{name: "not passed", want: ErrStaleCandidate, setup: func(f *trainFix) (CandidateRef, int64) {
			return f.built(f.a, 1, nil).Ref(), f.trainRevision(f.trainID)
		}},
		{name: "stale identity", want: ErrStaleCandidate, setup: func(f *trainFix) (CandidateRef, int64) {
			ref := f.passed(f.a, 1, nil).Ref()
			ref.TrainRevision++
			return ref, f.trainRevision(f.trainID)
		}},
		{name: "stale epoch", want: ErrStaleCandidate, setup: func(f *trainFix) (CandidateRef, int64) {
			ref := f.passed(f.a, 1, nil).Ref()
			ref.AdmissionEpoch++
			return ref, f.trainRevision(f.trainID)
		}},
		{name: "head mismatch", want: ErrStaleCandidate, setup: func(f *trainFix) (CandidateRef, int64) {
			a := f.passed(f.a, 1, nil)
			f.exec(`UPDATE merge_candidate_queue_entries SET anchored_head_sha = 'moved' WHERE id = $1`, f.a)
			return a.Ref(), f.trainRevision(f.trainID)
		}},
		{name: "revision moved since read", want: ErrStaleCandidate, setup: func(f *trainFix) (CandidateRef, int64) {
			a := f.passed(f.a, 1, nil)
			rev := f.trainRevision(f.trainID)
			f.exec(`UPDATE merge_queue_trains SET revision = revision + 1 WHERE id = $1`, f.trainID)
			return a.Ref(), rev
		}},
		{name: "not position 1", want: ErrStaleCandidate, setup: func(f *trainFix) (CandidateRef, int64) {
			a := f.built(f.a, 1, nil)
			return f.passed(f.b, 2, &a).Ref(), f.trainRevision(f.trainID)
		}},
	}
	for _, tc := range arms {
		t.Run(tc.name, func(t *testing.T) {
			f := newTrainFix(t)
			ref, rev := tc.setup(f)
			_, err := f.s.ReserveLanding(context.Background(), ref, rev)
			wantErr(t, err, tc.want)
			if n := f.countWhere("merge_queue_landing_reservations", "true"); n != tc.count {
				t.Fatalf("reservations = %d, want %d", n, tc.count)
			}
		})
	}
}

// TestReserveLanding_InvalidationLeavesReservation: with A's candidate
// reserved, Promote, Settle, Reanchor and an invalidate-all never touch the
// reservation or A's candidate, while B and C are invalidated.
func TestReserveLanding_InvalidationLeavesReservation(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "passed")
	s, _ := f.hooked()
	f.seedReservation(tr.candA)
	snapshot := func() string {
		var j string
		if err := f.pool.QueryRow(context.Background(), `SELECT to_jsonb(r)::text FROM merge_queue_landing_reservations r`).Scan(&j); err != nil {
			t.Fatalf("read reservation: %v", err)
		}
		return j
	}
	before := snapshot()
	f.promote(s, tr.c)
	if _, err := s.Settle(context.Background(), tr.b, StateDropped, "test"); err != nil {
		t.Fatalf("Settle(B): %v", err)
	}
	if _, err := s.Reanchor(context.Background(), tr.a, "h-moved", "b-moved"); err != nil {
		t.Fatalf("Reanchor(A): %v", err)
	}
	if err := f.inTx(func(tx pgx.Tx) error {
		_, err := invalidateAllTx(context.Background(), tx, mainBase(), CauseTrainStopped)
		return err
	}); err != nil {
		t.Fatalf("invalidateAllTx: %v", err)
	}
	if after := snapshot(); after != before {
		t.Fatalf("reservation changed:\n before %s\n after  %s", before, after)
	}
	f.assertStates(map[uuid.UUID][2]string{tr.candA: {"passed", ""}})
	for _, id := range []uuid.UUID{tr.candB, tr.candC} {
		if st, _ := f.candidateState(id); st != "invalidated" {
			t.Fatalf("candidate %s = %s, want invalidated", id, st)
		}
	}
}

// ---- conflict hold and branch-missing ----

// TestHoldForConflict_HoldsKeepsPositionAndLetsBehindBuildPast: B's conflict
// sets the hold, invalidates B and C (merge_conflict) and keeps B's queue
// position; C then builds at position 2 on A, and settling A clears B's
// hold. A position-1 candidate is refused.
func TestHoldForConflict_HoldsKeepsPositionAndLetsBehindBuildPast(t *testing.T) {
	f := newTrainFix(t)
	a := f.built(f.a, 1, nil)
	b := f.built(f.b, 2, &a)
	c := f.create(f.req(f.c, 3, &b))

	_, err := f.s.HoldForConflict(context.Background(), a.Ref())
	wantErr(t, err, ErrStaleCandidate)
	if f.entry(f.a).TrainConflictAt != nil || len(f.h.all()) != 0 {
		t.Fatalf("a position-1 conflict held A or invalidated")
	}
	stale := b.Ref()
	stale.AdmissionEpoch++
	_, err = f.s.HoldForConflict(context.Background(), stale)
	wantErr(t, err, ErrStaleCandidate)
	if f.entry(f.b).TrainConflictAt != nil {
		t.Fatalf("a stale-epoch conflict held B")
	}

	invs, err := f.s.HoldForConflict(context.Background(), b.Ref())
	if err != nil {
		t.Fatalf("HoldForConflict(B): %v", err)
	}
	f.expectHook(f.h, invs, CauseMergeConflict, b.ID, c.ID)
	f.expectLive(a.ID)
	if f.entry(f.b).TrainConflictAt == nil {
		t.Fatalf("B's train-conflict hold not set")
	}
	if order := f.heldOrder(); len(order) != 3 || order[0] != f.a || order[1] != f.b || order[2] != f.c {
		t.Fatalf("queue order = %v, want [A, B, C] (B keeps its position)", order)
	}
	c2 := f.create(f.req(f.c, 2, &a))
	if c2.PredecessorCandidateID != a.ID {
		t.Fatalf("C's new candidate = %+v, want built on A", c2)
	}
	if _, err := f.s.Settle(context.Background(), f.a, StateMerged, ""); err != nil {
		t.Fatalf("Settle(A): %v", err)
	}
	if f.entry(f.b).TrainConflictAt != nil {
		t.Fatalf("settling A left B's hold")
	}
}

func TestInvalidateCandidate_BranchMissing(t *testing.T) {
	f := newFixture(t)
	tr := f.abc(StateHeld, "passed")
	s, h := f.hooked()
	ref := func(id uuid.UUID) CandidateRef { return f.readCandidate(id).Ref() }

	if _, err := s.InvalidateCandidate(context.Background(), ref(tr.candB), CauseEntryUnadmitted); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("entry_unadmitted err = %v, want ErrInvalidRequest", err)
	}
	stale := ref(tr.candB)
	stale.TrainRevision++
	if _, err := s.InvalidateCandidate(context.Background(), stale, CauseBranchMissing); !errors.Is(err, ErrStaleCandidate) {
		t.Fatalf("stale ref err = %v, want ErrStaleCandidate", err)
	}
	f.expectLive(tr.candidates...)

	invs, err := s.InvalidateCandidate(context.Background(), ref(tr.candB), CauseBranchMissing)
	if err != nil {
		t.Fatalf("InvalidateCandidate(B): %v", err)
	}
	f.expectHook(h, invs, CauseBranchMissing, tr.candB, tr.candC)
	f.expectLive(tr.candA)
	if rev := f.trainRevision(tr.trainID); rev != 1 {
		t.Fatalf("revision = %d, want 1", rev)
	}
}

// TestCandidateStore_InvalidateCandidateCauses (#5648 S1): every accepted
// candidate-scoped cause, at position 2 of a three-candidate train, leaves C2
// and C3 invalidated with that cause and C1 live (states READ after the
// call), with one hook call naming both; merge_conflict is accepted at
// position 1 only. entry_unadmitted, train_stopped and an unknown cause are
// refused and write nothing. Every accepted cause is a rule-(b) cause: a
// non-(b) cause would commit an EMPTY invalidation (trainStep changes no
// order), leaving C2 verifying.
func TestCandidateStore_InvalidateCandidateCauses(t *testing.T) {
	for _, cause := range invalidateCandidateCauses {
		if !cause.invalidatesMutated() {
			t.Fatalf("accepted cause %q is not a rule-(b) cause", cause)
		}
		t.Run(string(cause), func(t *testing.T) {
			f := newFixture(t)
			tr := f.abc(StateHeld, "verifying")
			s, h := f.hooked()
			target, want := tr.candB, []uuid.UUID{tr.candB, tr.candC}
			if cause == CauseMergeConflict {
				// Past position 1 a conflict is HoldForConflict's: refused.
				if _, err := s.InvalidateCandidate(context.Background(), f.readCandidate(tr.candB).Ref(), cause); !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("merge_conflict at position 2 err = %v, want ErrInvalidRequest", err)
				}
				f.expectLive(tr.candidates...)
				target, want = tr.candA, tr.candidates
			}
			invs, err := s.InvalidateCandidate(context.Background(), f.readCandidate(target).Ref(), cause)
			if err != nil {
				t.Fatalf("InvalidateCandidate(%s): %v", cause, err)
			}
			f.expectHook(h, invs, cause, want...)
			states := map[uuid.UUID][2]string{}
			for _, id := range want {
				states[id] = [2]string{"invalidated", string(cause)}
			}
			if cause != CauseMergeConflict {
				states[tr.candA] = [2]string{"verifying", ""}
			}
			f.assertStates(states)
		})
	}
	t.Run("refused", func(t *testing.T) {
		f := newFixture(t)
		tr := f.abc(StateHeld, "verifying")
		s, h := f.hooked()
		for _, bad := range []InvalidationCause{CauseEntryUnadmitted, CauseTrainStopped, "no_such_cause"} {
			if _, err := s.InvalidateCandidate(context.Background(), f.readCandidate(tr.candB).Ref(), bad); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("%q err = %v, want ErrInvalidRequest", bad, err)
			}
		}
		f.expectLive(tr.candidates...)
		if len(h.all()) != 0 || f.trainRevision(tr.trainID) != 0 {
			t.Fatalf("a refused cause called the hook or moved the revision")
		}
	})
}

// TestCandidateStore_MarkBuiltCauses: a MarkBuilt arriving after
// InvalidateCandidate(build_stale) or (pass_not_executed) is refused
// ErrStaleCandidate and leaves the candidate invalidated with that cause
// (operator_window's MarkBuilt path is TestMergeWindowBarrier_LateMarkBuiltInvalidated).
func TestCandidateStore_MarkBuiltCauses(t *testing.T) {
	for _, cause := range []InvalidationCause{CauseBuildStale, CausePassNotExecuted} {
		t.Run(string(cause), func(t *testing.T) {
			f := newTrainFix(t)
			ca := f.built(f.a, 1, nil)
			cb := f.create(f.req(f.b, 2, &ca))
			if _, err := f.s.InvalidateCandidate(context.Background(), cb.Ref(), cause); err != nil {
				t.Fatalf("InvalidateCandidate(%s): %v", cause, err)
			}
			_, err := f.s.MarkBuilt(context.Background(), cb.Ref(), "c-late", "t-late")
			wantErr(t, err, ErrStaleCandidate)
			f.assertStates(map[uuid.UUID][2]string{cb.ID: {"invalidated", string(cause)}, ca.ID: {"verifying", ""}})
			if got := f.readCandidate(cb.ID); got.CandidateSHA != "" {
				t.Fatalf("late MarkBuilt recorded %q", got.CandidateSHA)
			}
		})
	}
}

// TestCandidateStore_StartCandidatePassFences (#5648 S2, R5, R0): each
// refusal leaves Record uncalled and pass_started_at NULL, read after the
// call. Bad state is seeded by construction.
func TestCandidateStore_StartCandidatePassFences(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T, f *trainFix, id uuid.UUID, want error) {
		t.Helper()
		rec := &sentinelRecord{}
		_, err := f.s.StartCandidatePass(ctx, StartCandidatePassRequest{CandidateID: id, Record: rec.record})
		wantErr(t, err, want)
		if rec.calls != 0 || f.readCandidate(id).PassStartedAt != nil || f.sentinels() != 0 {
			t.Fatalf("refused start: Record calls %d, pass_started_at %v", rec.calls, f.readCandidate(id).PassStartedAt)
		}
	}
	t.Run("live entry", func(t *testing.T) {
		f := newTrainFix(t)
		ca := f.built(f.a, 1, nil)
		// The entry goes LIVE while its candidate stays verifying (admission
		// keeps the live entry's slot and rebinds the epoch).
		f.exec(`UPDATE merge_candidate_queue_entries SET state = 'live', admitted_at = clock_timestamp() WHERE id = $1`, f.a)
		start(t, f, ca.ID, ErrStaleCandidate)
		if got := f.readCandidate(ca.ID); got.State != CandidateVerifying {
			t.Fatalf("candidate = %s, want verifying (the fence is the entry state alone)", got.State)
		}
	})
	t.Run("epoch moved", func(t *testing.T) {
		f := newTrainFix(t)
		ca := f.built(f.a, 1, nil)
		f.exec(`UPDATE merge_candidate_queue_entries SET admission_epoch = admission_epoch + 1 WHERE id = $1`, f.a)
		start(t, f, ca.ID, ErrStaleCandidate)
	})
	t.Run("occupied by another run", func(t *testing.T) {
		f := newTrainFix(t)
		ca := f.built(f.a, 1, nil)
		f.baseOwnSeedOccupancy(f.runOf(f.b), mainBase().BaseRef, false)
		start(t, f, ca.ID, ErrBaseOccupied)
		// The candidate's own run occupying the base is not a refusal.
		f.exec(`DELETE FROM merge_base_occupancies`)
		f.baseOwnSeedOccupancy(f.runOf(f.a), mainBase().BaseRef, false)
		rec := &sentinelRecord{}
		if _, err := f.s.StartCandidatePass(ctx, StartCandidatePassRequest{CandidateID: ca.ID, Record: rec.record}); err != nil || rec.calls != 1 {
			t.Fatalf("own-occupancy start = %v, calls %d; want started", err, rec.calls)
		}
	})
	t.Run("invalidated candidate", func(t *testing.T) {
		f := newTrainFix(t)
		ca := f.built(f.a, 1, nil)
		if _, err := f.s.InvalidateCandidate(ctx, ca.Ref(), CauseBranchMissing); err != nil {
			t.Fatalf("invalidate: %v", err)
		}
		start(t, f, ca.ID, ErrStaleCandidate)
	})
}

// TestCandidateStore_OccupiedBaseRefusesCreate (R0, K5): another run's
// occupancy refuses CreateCandidate with ErrBaseOccupied and no row; the
// entry's own run's occupancy does not.
func TestCandidateStore_OccupiedBaseRefusesCreate(t *testing.T) {
	f := newTrainFix(t)
	f.baseOwnSeedOccupancy(f.runOf(f.c), mainBase().BaseRef, false)
	_, err := f.s.CreateCandidate(context.Background(), f.req(f.a, 1, nil))
	wantErr(t, err, ErrBaseOccupied)
	if n := f.countCandidates(); n != 0 {
		t.Fatalf("candidates = %d after an occupied refusal, want 0", n)
	}
	f.exec(`DELETE FROM merge_base_occupancies`)
	f.baseOwnSeedOccupancy(f.runOf(f.a), mainBase().BaseRef, false)
	f.create(f.req(f.a, 1, nil))
}

// failed records a failing verdict on c.
func (f *trainFix) failed(c Candidate) Candidate {
	f.t.Helper()
	got, err := f.s.RecordVerdict(context.Background(), c.Ref(), VerdictFailed)
	if err != nil {
		f.t.Fatalf("RecordVerdict(failed %s): %v", c.ID, err)
	}
	return got
}

// TestCandidateStore_EjectOnTrainRed (#5648 R3): the entry settles ejected
// only when every slot ahead is passed and the candidate is current; each
// failed check settles nothing (entry state read after the call).
func TestCandidateStore_EjectOnTrainRed(t *testing.T) {
	ctx := context.Background()
	req := func(f *trainFix, c Candidate) EjectOnTrainRedRequest {
		return EjectOnTrainRedRequest{Ref: f.readCandidate(c.ID).Ref(), EntryEpoch: f.entry(c.EntryID).AdmissionEpoch, Reason: ReentryReason}
	}
	notSettled := func(t *testing.T, f *trainFix, entry uuid.UUID, got TrainRedEjection, err error) {
		t.Helper()
		if err != nil || got.Settled || got.Refusal == "" {
			t.Fatalf("EjectOnTrainRed = %+v, %v; want Settled=false with a refusal", got, err)
		}
		if st := f.entry(entry).State; st != StateHeld {
			t.Fatalf("entry %s = %s after a refused ejection, want held", entry, st)
		}
	}
	t.Run("settles when every slot ahead passed", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.passed(f.b, 2, &a)
		c := f.failed(f.built(f.c, 3, &b))
		got, err := f.s.EjectOnTrainRed(ctx, req(f, c))
		if err != nil || !got.Settled {
			t.Fatalf("EjectOnTrainRed = %+v, %v; want settled", got, err)
		}
		if e := f.entry(f.c); e.State != StateEjected || e.EjectReason != ReentryReason {
			t.Fatalf("entry C = %s/%s, want ejected/%s", e.State, e.EjectReason, ReentryReason)
		}
		f.assertStates(map[uuid.UUID][2]string{c.ID: {"invalidated", string(CauseEntryEjected)}, a.ID: {"passed", ""}, b.ID: {"passed", ""}})
	})
	t.Run("slot ahead not passed", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.built(f.b, 2, &a) // verifying, no verdict
		c := f.failed(f.built(f.c, 3, &b))
		got, err := f.s.EjectOnTrainRed(ctx, req(f, c))
		notSettled(t, f, f.c, got, err)
		f.assertStates(map[uuid.UUID][2]string{c.ID: {"failed", ""}})
	})
	t.Run("stale candidate id", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.failed(f.built(f.b, 2, &a))
		r := req(f, b)
		r.Ref.TrainRevision++
		got, err := f.s.EjectOnTrainRed(ctx, r)
		notSettled(t, f, f.b, got, err)
	})
	t.Run("moved epoch", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.failed(f.built(f.b, 2, &a))
		r := req(f, b)
		r.EntryEpoch++
		got, err := f.s.EjectOnTrainRed(ctx, r)
		notSettled(t, f, f.b, got, err)
	})
	t.Run("live position 1 tree", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.built(f.a, 1, nil) // the LIVE head's C1 stays verifying
		b := f.failed(f.built(f.b, 2, &a))
		f.exec(`UPDATE merge_candidate_queue_entries SET state = 'live', admitted_at = clock_timestamp() WHERE id = $1`, f.a)
		r := req(f, b)
		r.LiveHeadVerifiedTreeSHA = "some-other-tree"
		got, err := f.s.EjectOnTrainRed(ctx, r)
		notSettled(t, f, f.b, got, err)
		r.LiveHeadVerifiedTreeSHA = ""
		got, err = f.s.EjectOnTrainRed(ctx, r)
		notSettled(t, f, f.b, got, err)
		r.LiveHeadVerifiedTreeSHA = a.CandidateTreeSHA
		if got, err := f.s.EjectOnTrainRed(ctx, r); err != nil || !got.Settled {
			t.Fatalf("EjectOnTrainRed with the live head verified at C1's tree = %+v, %v; want settled", got, err)
		}
	})
	t.Run("empty reason", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.failed(f.built(f.b, 2, &a))
		r := req(f, b)
		r.Reason = ""
		got, err := f.s.EjectOnTrainRed(ctx, r)
		wantErr(t, err, ErrInvalidRequest)
		if got.Settled {
			t.Fatalf("EjectOnTrainRed with no reason = %+v, want unsettled", got)
		}
		if st := f.entry(f.b).State; st != StateHeld {
			t.Fatalf("entry B = %s after a refused ejection, want held", st)
		}
	})
	// invalidateRaw invalidates one candidate by direct SQL, bypassing the
	// store's cascade, so the derived train holds exactly the seeded state.
	invalidateRaw := func(f *trainFix, id uuid.UUID) {
		f.exec(`UPDATE merge_queue_candidates SET state = 'invalidated', invalidation_cause = 'branch_missing',
  invalidated_at = clock_timestamp() WHERE id = $1`, id)
	}
	t.Run("entry not in the derived train", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.passed(f.b, 2, &a)
		c := f.failed(f.built(f.c, 3, &b))
		f.exec(`UPDATE merge_candidate_queue_entries SET train_barrier = 'no_verify_command' WHERE id = $1`, f.b)
		got, err := f.s.EjectOnTrainRed(ctx, req(f, c))
		notSettled(t, f, f.c, got, err)
		if !strings.Contains(got.Refusal, "derived-train slot") {
			t.Fatalf("refusal = %q, want the slot-currency check", got.Refusal)
		}
		f.assertStates(map[uuid.UUID][2]string{c.ID: {"failed", ""}})
	})
	t.Run("predecessor no longer the slot ahead", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.passed(f.b, 2, &a)
		c := f.failed(f.built(f.c, 3, &b))
		invalidateRaw(f, b.ID)
		got, err := f.s.EjectOnTrainRed(ctx, req(f, c))
		notSettled(t, f, f.c, got, err)
		if !strings.Contains(got.Refusal, "was built on") {
			t.Fatalf("refusal = %q, want the predecessor-currency check", got.Refusal)
		}
		f.assertStates(map[uuid.UUID][2]string{c.ID: {"failed", ""}})
	})
	t.Run("slot ahead holds no live candidate", func(t *testing.T) {
		f := newTrainFix(t)
		a := f.passed(f.a, 1, nil)
		b := f.passed(f.b, 2, &a)
		c := f.failed(f.built(f.c, 3, &b))
		invalidateRaw(f, a.ID)
		got, err := f.s.EjectOnTrainRed(ctx, req(f, c))
		notSettled(t, f, f.c, got, err)
		if !strings.Contains(got.Refusal, "position 1 holds no live candidate") {
			t.Fatalf("refusal = %q, want the empty-slot-ahead check", got.Refusal)
		}
		f.assertStates(map[uuid.UUID][2]string{c.ID: {"failed", ""}})
	})
}

// TestCandidateStore_CandidateLiveUnderBaseLock (#5648 K2, the lock half):
// while an invalidating transaction holds the base lock uncommitted, the
// read blocks instead of answering the pre-commit "live"; after COMMIT it
// answers not live. An unknown candidate is not live.
func TestCandidateStore_CandidateLiveUnderBaseLock(t *testing.T) {
	f := newTrainFix(t)
	ctx := context.Background()
	ca := f.built(f.a, 1, nil)
	if live, err := f.s.CandidateLiveUnderBaseLock(ctx, mainBase(), ca.ID); err != nil || !live {
		t.Fatalf("live candidate = %v, %v; want live", live, err)
	}
	if live, err := f.s.CandidateLiveUnderBaseLock(ctx, mainBase(), uuid.New()); err != nil || live {
		t.Fatalf("unknown candidate = %v, %v; want not live", live, err)
	}
	if live, err := f.s.CandidateLiveUnderBaseLock(ctx, Base{Repo: mainBase().Repo}, ca.ID); !errors.Is(err, ErrInvalidRequest) || live {
		t.Fatalf("base without a ref = %v, %v; want %v", live, err, ErrInvalidRequest)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTx(ctx, tx, lockKey("", mainBase().Repo, mainBase().BaseRef)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates SET state = 'invalidated', invalidation_cause = 'branch_missing',
  invalidated_at = clock_timestamp() WHERE id = $1`, ca.ID); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		live bool
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		live, err := f.s.CandidateLiveUnderBaseLock(ctx, mainBase(), ca.ID)
		done <- answer{live, err}
	}()
	select {
	case a := <-done:
		t.Fatalf("read answered %+v while the invalidation was uncommitted; want it to wait for the base lock", a)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-done:
		if a.err != nil || a.live {
			t.Fatalf("read after COMMIT = %+v, want not live", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("read never returned after COMMIT")
	}
}
