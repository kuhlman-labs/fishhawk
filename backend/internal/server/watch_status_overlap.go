package server

// watch_status_overlap.go is the watch status read's cross_campaign_overlap
// section (E116.38, #6187, ADR-151 D3). It lists the repository's visible
// live runs whose effective scopes share paths across DIFFERENT campaigns or
// lineages, so a watch seat sees a cross-campaign collision before either run
// reaches the merge queue. It is read-only: it writes nothing and never
// reconciles (watch_status.go's NO-WRITE CONTRACT).
//
// Scope and key. Each scanned run is resolved by the UNCHANGED watch clearance
// resolver, clearanceResolveScope (the strict effective scope), and keyed by
// watchClearanceCampaignKey (its campaign, else its lineage root), both run on
// a composition-scoped reader (watchClearanceStatusReader). A run that does
// not resolve is in unknown[] with its evidence and is never in a pair: an
// unknown run is never clear.
//
// Bound. At most watchClearanceStatusResolveCap runs are resolved per read,
// the OLDEST of the LISTED live runs (listLiveRuns' 100-per-state list bound
// applies first, before the visibility filter). A listed run past the cap is
// in unknown[] with evidence scan_truncated and is never read. runs_truncated
// also sets scan_truncated: a live run displaced past the list bound is in
// neither runs[] nor the scan, so a truncated section reads as unknown, never
// as clear (coordinator D68 item 1).
//
// Rendered bound. Pairs grow quadratically with the scan (50 runs sharing a
// path are 1,225 pairs), so the sorted pairs are cut at
// watchClearanceStatusPairCap pairs or watchClearanceStatusPathBytesCap listed
// path bytes, whichever comes first. A cut sets pairs_truncated: the section
// is then INCOMPLETE and reads as unknown, never as clear.
//
// Visibility. Runs outside the seat's visibility are not assessed by this
// section: only listLiveRuns' visible rows are scanned, and the reader
// confines every link-following read (watchClearanceStatusRunReads).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// watchClearanceStatusResolveCap bounds the runs resolved per read and
// watchClearanceStatusPathCap the paths listed per pair (path_count is the
// total). watchClearanceStatusPairCap and watchClearanceStatusPathBytesCap
// bound the rendered pairs per composition: the pair count, and the summed
// bytes of every listed path (before containment envelopes them).
const (
	watchClearanceStatusResolveCap   = 50
	watchClearanceStatusPathCap      = 20
	watchClearanceStatusPairCap      = 100
	watchClearanceStatusPathBytesCap = 256 << 10
)

// watchClearanceStatusPairBound is the rendered bound the section applies. It
// is a test seam like watchClearanceStatusArtifactBudget: production uses the
// constants; a test lowers it only under a t.Cleanup restore in a
// non-parallel test.
var watchClearanceStatusPairBound = struct{ pairs, pathBytes int }{
	watchClearanceStatusPairCap, watchClearanceStatusPathBytesCap}

// The pair classes.
const (
	watchClearanceStatusClassCode     = "code"
	watchClearanceStatusClassDocsOnly = "docs_only"
)

// watchSourceCrossCampaignOverlap is the `unavailable` source naming a store
// the section needs but that is not wired (reason unconfigured). Every scanned
// run then reads unknown (scope_unresolved), never clear.
const watchSourceCrossCampaignOverlap = "cross_campaign_overlap"

// watchClearanceStatusArtifactBudget caps the plan-artifact bytes the reader
// retains per composition (8 MiB). It is a test seam: production passes it to
// watchClearanceStatusReader; a test sets it only under a t.Cleanup restore in
// a non-parallel test.
var watchClearanceStatusArtifactBudget = 8 << 20

// watchClearanceStatusObserve is a test seam (nil in production): it is
// called with true before the section's first resolver read and false after
// its last, so a test can count the reads INCREMENTAL to the section (C3).
var watchClearanceStatusObserve func(active bool)

// errWatchClearanceStatusArtifactBudget is the reader's budget refusal. It is
// NOT errClearanceScopeUnresolved, so a refused run reads scope_read_failed.
var errWatchClearanceStatusArtifactBudget = errors.New("watch status: plan artifact byte budget exceeded")

// watchClearanceStatusSection is the cross_campaign_overlap section. Pairs and
// Unknown are never nil. PairsTruncated reports the rendered bound cut pairs
// (the section is then incomplete: unknown, never clear).
type watchClearanceStatusSection struct {
	Pairs          []watchClearanceStatusPair    `json:"pairs"`
	Unknown        []watchClearanceStatusUnknown `json:"unknown"`
	ScannedRuns    int                           `json:"scanned_runs"`
	ScanTruncated  bool                          `json:"scan_truncated"`
	PairsTruncated bool                          `json:"pairs_truncated"`
}

// watchClearanceStatusPair is two runs in different campaigns or lineages
// whose effective scopes share paths. RunA < RunB by string. A campaign id is
// set only when that campaign is listed in the read's campaigns[]. Paths are
// the first watchClearanceStatusPathCap shared paths, sorted (enveloped by
// containment); PathCount is the total.
type watchClearanceStatusPair struct {
	RunA      uuid.UUID  `json:"run_a"`
	RunB      uuid.UUID  `json:"run_b"`
	CampaignA *uuid.UUID `json:"campaign_a,omitempty"`
	CampaignB *uuid.UUID `json:"campaign_b,omitempty"`
	Class     string     `json:"class"`
	PathCount int        `json:"path_count"`
	Paths     []string   `json:"paths"`
}

// watchClearanceStatusUnknown is one run the section could not assess.
type watchClearanceStatusUnknown struct {
	RunID    uuid.UUID `json:"run_id"`
	Evidence string    `json:"evidence"`
}

// watchClearanceStatusResolved is one scanned run that resolved.
type watchClearanceStatusResolved struct {
	run      *run.Run
	key      string
	campaign *uuid.UUID
	paths    map[string]struct{}
}

// watchClearanceStatusOverlap builds the section from listLiveRuns' visible
// rows (oldest first), the response's runs_truncated (NEVER listCampaigns'
// truncation) and the listed campaigns.
func (c *watchComposer) watchClearanceStatusOverlap(live []*run.Run, runsTruncated bool, camps []*campaign.Campaign) *watchClearanceStatusSection {
	sec := &watchClearanceStatusSection{Pairs: []watchClearanceStatusPair{}, Unknown: []watchClearanceStatusUnknown{}}
	unknown := func(id uuid.UUID, ev string) {
		sec.Unknown = append(sec.Unknown, watchClearanceStatusUnknown{RunID: id, Evidence: ev})
	}
	distinct := watchClearanceStatusDistinct(live)
	scan := distinct
	if len(scan) > watchClearanceStatusResolveCap {
		scan = distinct[:watchClearanceStatusResolveCap]
	}
	sec.ScannedRuns = len(scan)
	sec.ScanTruncated = len(distinct) > watchClearanceStatusResolveCap || runsTruncated
	for _, r := range distinct[len(scan):] {
		unknown(r.ID, watchClearanceEvidenceScanTruncated)
	}

	// Degrade (C6): an unwired store the resolver needs is named
	// unconfigured and every scanned run is unknown, with no read.
	degraded := false
	for _, miss := range []struct {
		nil    bool
		detail string
	}{
		{c.s.cfg.ArtifactRepo == nil, "the artifact repository is not configured; every scanned run is unknown"},
		{c.s.cfg.AuditRepo == nil, "the audit repository is not configured; every scanned run is unknown"},
		{c.s.cfg.ScopeAmendmentRepo == nil, "the scope amendment repository is not configured; every scanned run is unknown"},
	} {
		if miss.nil {
			degraded = true
			c.addUnavailable(watchUnavailable{Source: watchSourceCrossCampaignOverlap, Reason: watchReasonUnconfigured, Detail: miss.detail})
		}
	}
	if degraded {
		for _, r := range scan {
			unknown(r.ID, watchClearanceEvidenceScopeUnresolved)
		}
		watchClearanceStatusSort(sec)
		return sec
	}

	listed := make(map[uuid.UUID]bool, len(camps))
	for _, cp := range camps {
		listed[cp.ID] = true
	}
	rd, reads := c.watchClearanceStatusReader(watchClearanceStatusArtifactBudget)
	if watchClearanceStatusObserve != nil {
		watchClearanceStatusObserve(true)
		defer watchClearanceStatusObserve(false)
	}
	resolved := make([]watchClearanceStatusResolved, 0, len(scan))
	for _, r := range scan {
		reads.scan(r.ID)
		key, ev := rd.watchClearanceCampaignKey(c.ctx, r)
		if ev != "" {
			unknown(r.ID, ev)
			continue
		}
		paths, ev := rd.clearanceResolveScope(c.ctx, r)
		if ev != "" {
			unknown(r.ID, ev)
			continue
		}
		res := watchClearanceStatusResolved{run: r, key: key, paths: paths}
		if raw, ok := strings.CutPrefix(key, holdDelayKeyCampaignPrefix); ok {
			if id, err := uuid.Parse(raw); err == nil && listed[id] {
				res.campaign = &id
			}
		}
		resolved = append(resolved, res)
	}
	reads.scan(uuid.Nil)

	for i := range resolved {
		for j := i + 1; j < len(resolved); j++ {
			a, b := resolved[i], resolved[j]
			if a.key == b.key || isOverlapLineage(a.run, b.run) {
				continue
			}
			var shared []string
			for p := range a.paths {
				if _, ok := b.paths[p]; ok {
					shared = append(shared, p)
				}
			}
			if len(shared) == 0 {
				continue
			}
			sort.Strings(shared)
			class := watchClearanceStatusClassCode
			if mergeOverlapPathsDocsOnly(shared) {
				class = watchClearanceStatusClassDocsOnly
			}
			if b.run.ID.String() < a.run.ID.String() {
				a, b = b, a
			}
			listedPaths := shared
			if len(listedPaths) > watchClearanceStatusPathCap {
				listedPaths = listedPaths[:watchClearanceStatusPathCap]
			}
			sec.Pairs = append(sec.Pairs, watchClearanceStatusPair{RunA: a.run.ID, RunB: b.run.ID,
				CampaignA: a.campaign, CampaignB: b.campaign, Class: class, PathCount: len(shared),
				Paths: append([]string(nil), listedPaths...)})
		}
	}
	watchClearanceStatusSort(sec)
	watchClearanceStatusBoundPairs(sec)
	return sec
}

// watchClearanceStatusBoundPairs applies watchClearanceStatusPairBound to the
// SORTED pairs (so the cut is deterministic and keeps code pairs first): the
// first pair that would exceed the pair count or the summed listed-path bytes
// is dropped with every later pair, and pairs_truncated is set.
func watchClearanceStatusBoundPairs(sec *watchClearanceStatusSection) {
	listed := 0
	for i, p := range sec.Pairs {
		n := 0
		for _, path := range p.Paths {
			n += len(path)
		}
		if i >= watchClearanceStatusPairBound.pairs || listed+n > watchClearanceStatusPairBound.pathBytes {
			sec.Pairs = slices.Clip(sec.Pairs[:i])
			sec.PairsTruncated = true
			return
		}
		listed += n
	}
}

// watchClearanceStatusDistinct dedupes live by run id (C2): listLiveRuns reads
// pending and running in separate queries, so a run that starts between them
// is listed twice. The newest state wins (the later occurrence, read by the
// running query) at the first occurrence's position, so the cap, scanned_runs,
// pairs and unknown[] count distinct ids.
func watchClearanceStatusDistinct(live []*run.Run) []*run.Run {
	out := make([]*run.Run, 0, len(live))
	at := make(map[uuid.UUID]int, len(live))
	for _, r := range live {
		if i, ok := at[r.ID]; ok {
			out[i] = r
			continue
		}
		at[r.ID] = len(out)
		out = append(out, r)
	}
	return out
}

// watchClearanceStatusSort orders pairs by class (code first), run_a, run_b
// and unknown by run_id.
func watchClearanceStatusSort(sec *watchClearanceStatusSection) {
	sort.SliceStable(sec.Pairs, func(i, j int) bool {
		a, b := sec.Pairs[i], sec.Pairs[j]
		if a.Class != b.Class {
			return a.Class == watchClearanceStatusClassCode
		}
		if a.RunA != b.RunA {
			return a.RunA.String() < b.RunA.String()
		}
		return a.RunB.String() < b.RunB.String()
	})
	sort.SliceStable(sec.Unknown, func(i, j int) bool {
		return sec.Unknown[i].RunID.String() < sec.Unknown[j].RunID.String()
	})
}

// watchClearanceStatusReader returns a Server whose Config is a copy of the
// composer's with RunRepo and ArtifactRepo wrapped for this composition
// (Config holds no locks, so the copy is safe), and the run-read wrapper.
// clearanceResolveScope, watchClearanceCampaignKey, resolveCampaignAncestry
// and watchHoldLineageRoot touch only s.cfg, so they run UNCHANGED on it.
//
// ID PROVENANCE. Every id the resolver reads by comes from a confined source:
// AuditRepo.ListForRunByCategory receives the scanned run's own id
// (approval_submitted and stage_fixup_triggered, a visible row listLiveRuns
// admitted) and an inheriting parent's id (approval_submitted only, after the
// confined GetRun admitted it and clearanceInheritedRun accepted it);
// ScopeAmendmentRepo.ListByRun receives the scanned run's id and, for a
// scanned fan-out parent, each child's id only after the confined GetRun
// admitted it and clearanceInheritedRun accepted it; RunRepo.ListRuns (a
// pass-through) is called only with DecomposedFrom = the scanned run's id and
// only the listed ids are used, each re-read through the confined GetRun
// (which admits the child to the per-scan set; the resolver issues no
// GetStage for a child); ListCampaignItemsForRun is reached only for the
// scanned run or an ancestor the confined GetRun returned; every
// link-following read (GetRun, ListStagesForRun and ListForStage on a stage
// those listed) is confined to the caller's visibility (accountVisible and
// this repository) and refused with errClearanceScopeUnresolved otherwise;
// GetStage reads a stage id from the scanned run's or an admitted parent's
// approval row, its result is refused unless the stage belongs to the scanned
// run or a confined ancestor OF THAT RUN (the admitted set is per scanned run:
// scan empties it, so an ancestor an earlier run's walk reached never admits a
// later run's approval stage), and it yields only a plan/not-plan bit.
//
// MEMO. GetRun and ListStagesForRun are memoized per run id, ListForStage per
// stage id and ScopeAmendmentRepo.ListByRun per run id for the composition,
// SUCCESS AND FAILURE (a refusal, a store error and the budget error are all
// cached), so a failed read is issued at most once per composition and a
// fan-out child that is also scanned has its amendments read once. Nothing is
// cached across requests.
func (c *watchComposer) watchClearanceStatusReader(budget int) (*Server, *watchClearanceStatusRunReads) {
	reads := &watchClearanceStatusRunReads{Repository: c.s.cfg.RunRepo, c: c,
		runs: map[uuid.UUID]watchClearanceStatusRunMemo{}, stages: map[uuid.UUID]watchClearanceStatusStagesMemo{},
		ancestors: map[uuid.UUID]bool{}, stageRun: map[uuid.UUID]uuid.UUID{}}
	cfg := c.s.cfg
	cfg.RunRepo = reads
	if cfg.ScopeAmendmentRepo != nil {
		cfg.ScopeAmendmentRepo = &watchClearanceStatusAmendmentReads{Repository: cfg.ScopeAmendmentRepo,
			memo: map[uuid.UUID]watchClearanceStatusAmendmentMemo{}}
	}
	if cfg.ArtifactRepo != nil {
		cfg.ArtifactRepo = &watchClearanceStatusArtifactReads{Repository: cfg.ArtifactRepo, runs: reads,
			memo: map[uuid.UUID]watchClearanceStatusArtifactMemo{}, budget: budget}
	}
	return &Server{cfg: cfg}, reads
}

type watchClearanceStatusRunMemo struct {
	run *run.Run
	err error
}

type watchClearanceStatusStagesMemo struct {
	stages []*run.Stage
	err    error
}

type watchClearanceStatusArtifactMemo struct {
	arts []*artifact.Artifact
	err  error
}

type watchClearanceStatusAmendmentMemo struct {
	items []*scopeamendment.Amendment
	err   error
}

// watchClearanceStatusAmendmentReads memoizes ScopeAmendmentRepo.ListByRun per
// run id for the composition (#6192 condition 7): a scanned run and a scanned
// fan-out parent's read of the same child share one store read. Methods it
// does not override pass through; the resolver calls only ListByRun.
type watchClearanceStatusAmendmentReads struct {
	scopeamendment.Repository
	memo map[uuid.UUID]watchClearanceStatusAmendmentMemo
}

// ListByRun reads a run's amendments once per composition.
func (a *watchClearanceStatusAmendmentReads) ListByRun(ctx context.Context, runID uuid.UUID) ([]*scopeamendment.Amendment, error) {
	if m, ok := a.memo[runID]; ok {
		return m.items, m.err
	}
	items, err := a.Repository.ListByRun(ctx, runID)
	a.memo[runID] = watchClearanceStatusAmendmentMemo{items: items, err: err}
	return items, err
}

// watchClearanceStatusRunReads is the reader's confined, memoized run
// repository. Methods it does not override pass through.
type watchClearanceStatusRunReads struct {
	run.Repository
	c      *watchComposer
	runs   map[uuid.UUID]watchClearanceStatusRunMemo
	stages map[uuid.UUID]watchClearanceStatusStagesMemo
	// ancestors holds every run other than the scanned one that the confined
	// GetRun returned WHILE THIS RUN WAS SCANNED (its confined ancestors). scan
	// empties it; a memo hit re-admits.
	ancestors map[uuid.UUID]bool
	// stageRun maps a stage listed by a confined ListStagesForRun to its run.
	stageRun map[uuid.UUID]uuid.UUID
	// current is the scanned run being resolved (GetStage confinement).
	current uuid.UUID
}

// scan makes id the scanned run and empties the admitted-ancestor set (C7):
// GetStage admits only the scanned run and the ancestors ITS OWN walk reaches.
func (r *watchClearanceStatusRunReads) scan(id uuid.UUID) {
	r.current = id
	clear(r.ancestors)
}

func watchClearanceStatusRefused(id uuid.UUID) error {
	return fmt.Errorf("%w: run %s is outside the caller's visibility", errClearanceScopeUnresolved, id)
}

// GetRun reads through the composer's cache and refuses a run that is not
// the caller's (accountVisible) or not in this repository. A success, memo hit
// included, admits id as an ancestor of the scanned run.
func (r *watchClearanceStatusRunReads) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	m, ok := r.runs[id]
	if !ok {
		row, err := r.c.getRun(id)
		if err == nil && (row == nil || !r.c.accountVisible(row.AccountID) || row.Repo != r.c.repo) {
			row, err = nil, watchClearanceStatusRefused(id)
		}
		m = watchClearanceStatusRunMemo{run: row, err: err}
		r.runs[id] = m
	}
	if m.err == nil && id != r.current {
		r.ancestors[id] = true
	}
	return m.run, m.err
}

// ListStagesForRun lists a confined run's stages through the composer's
// cache (warm for every live run); a refused run's stages are never read.
// The memoized GetRun runs first even on a stages memo hit, so the scanned
// run's walk re-admits id as its ancestor.
func (r *watchClearanceStatusRunReads) ListStagesForRun(ctx context.Context, id uuid.UUID) ([]*run.Stage, error) {
	_, err := r.GetRun(ctx, id)
	if m, ok := r.stages[id]; ok {
		return m.stages, m.err
	}
	var st []*run.Stage
	if err == nil {
		st, err = r.c.listStages(id)
	}
	if err == nil {
		for _, s := range st {
			if s != nil {
				r.stageRun[s.ID] = id
			}
		}
	}
	r.stages[id] = watchClearanceStatusStagesMemo{stages: st, err: err}
	return st, err
}

// GetStage reads the stage and refuses it unless it belongs to the scanned
// run or a confined ancestor that run's own walk reached (C7, per scanned
// run); the caller maps the refusal to scope_unresolved.
func (r *watchClearanceStatusRunReads) GetStage(ctx context.Context, id uuid.UUID) (*run.Stage, error) {
	st, err := r.Repository.GetStage(ctx, id)
	if err != nil {
		return nil, err
	}
	if st == nil || (st.RunID != r.current && !r.ancestors[st.RunID]) {
		return nil, fmt.Errorf("%w: stage %s is not on a confined run", errClearanceScopeUnresolved, id)
	}
	return st, nil
}

// watchClearanceStatusArtifactReads is the reader's confined, memoized and
// byte-budgeted artifact repository.
type watchClearanceStatusArtifactReads struct {
	artifact.Repository
	runs     *watchClearanceStatusRunReads
	memo     map[uuid.UUID]watchClearanceStatusArtifactMemo
	budget   int
	retained int
	spent    bool
}

// ListForStage reads a stage a confined ListStagesForRun listed, once per
// composition. Once retained bytes would exceed the budget, the read that
// crossed it is dropped and it and every later uncached read return
// errWatchClearanceStatusArtifactBudget without reading the store.
func (a *watchClearanceStatusArtifactReads) ListForStage(ctx context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	if m, ok := a.memo[stageID]; ok {
		return m.arts, m.err
	}
	if _, ok := a.runs.stageRun[stageID]; !ok {
		err := fmt.Errorf("%w: stage %s is not on a confined run", errClearanceScopeUnresolved, stageID)
		a.memo[stageID] = watchClearanceStatusArtifactMemo{err: err}
		return nil, err
	}
	if a.spent {
		a.memo[stageID] = watchClearanceStatusArtifactMemo{err: errWatchClearanceStatusArtifactBudget}
		return nil, errWatchClearanceStatusArtifactBudget
	}
	arts, err := a.Repository.ListForStage(ctx, stageID)
	if err == nil {
		n := 0
		for _, art := range arts {
			if art != nil {
				n += len(art.Content)
			}
		}
		if a.retained+n > a.budget {
			a.spent = true
			arts, err = nil, errWatchClearanceStatusArtifactBudget
		} else {
			a.retained += n
		}
	}
	a.memo[stageID] = watchClearanceStatusArtifactMemo{arts: arts, err: err}
	return arts, err
}
