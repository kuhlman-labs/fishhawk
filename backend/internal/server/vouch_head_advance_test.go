package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// --- #4856: a server-verified fast-forward vouch advances the recorded head ---

const (
	vouchProbeHead   = "a1a1a1a100000000000000000000000000000000" // the recorded head H
	vouchProbeTip    = "b2b2b2b200000000000000000000000000000000" // the vouched tip V
	vouchProbeMid    = "c3c3c3c300000000000000000000000000000000" // an intermediate commit A
	vouchProbeOther  = "d4d4d4d400000000000000000000000000000000" // a commit on H but not on V
	vouchProbeFanIn  = "e5e5e5e500000000000000000000000000000000" // a decomposed parent's integration merge F
	vouchProbeOlder  = "f6f6f6f600000000000000000000000000000000" // an older recorded head
	vouchProbeReason = "operator remediation commit on the run branch"
)

// vouchProbeForge is the in-process GitHub the probe compares against. compares
// maps "base...head" to the commit list the compare answers; statuses maps the
// same key to a non-200 status. An unstubbed compare answers 404.
//
// The PR read answers the run's live head: prHeads[i] on the (i+1)th read and
// the last entry after that (vouchProbeTip when empty), or prStatus when it is
// non-zero. blockCompares holds every compare until the client gives up, a
// forge that hangs rather than failing fast.
type vouchProbeForge struct {
	mu            sync.Mutex
	compares      map[string][]string
	statuses      map[string]int
	compareCalls  int
	prHeads       []string
	prStatus      int
	prCalls       int
	blockCompares bool
}

// setPRHead sets the live pull-request head every PR read answers.
func (f *vouchProbeForge) setPRHead(heads ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prHeads = heads
	f.prCalls = 0
}

func (f *vouchProbeForge) prReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prCalls
}

func (f *vouchProbeForge) set(base, head string, commits ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if commits == nil {
		commits = []string{}
	}
	f.compares[base+"..."+head] = commits
}

func (f *vouchProbeForge) fail(base, head string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[base+"..."+head] = status
}

func (f *vouchProbeForge) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.compareCalls
}

// newVouchProbeGitHubClient serves the compare route and a PR read (base ref
// main, head = the vouched tip) so resolveLastRunAuthoredHead can anchor.
func newVouchProbeGitHubClient(t *testing.T, f *vouchProbeForge) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{basehead}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("basehead")
		f.mu.Lock()
		f.compareCalls++
		status, failed := f.statuses[key]
		commits, ok := f.compares[key]
		block := f.blockCompares
		f.mu.Unlock()
		if block {
			<-r.Context().Done()
			return
		}
		if failed {
			w.WriteHeader(status)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		type c struct {
			SHA string `json:"sha"`
		}
		body := struct {
			Commits []c `json:"commits"`
		}{Commits: []c{}}
		for _, sha := range commits {
			body.Commits = append(body.Commits, c{SHA: sha})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/commits/{sha}", func(w http.ResponseWriter, r *http.Request) {
		graphJSON(w, 200, map[string]any{"sha": r.PathValue("sha"), "tree": map[string]string{"sha": proofT}, "parents": []map[string]string{{"sha": vouchProbeMid}}})
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.prCalls++
		head := vouchProbeTip
		if n := len(f.prHeads); n > 0 {
			head = f.prHeads[min(f.prCalls, n)-1]
		}
		status := f.prStatus
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"node_id":"PR_x","state":"open","head":{"sha":%q,"ref":"run/branch"},"base":{"ref":"main"}}`, head)
	})
	return &githubclient.Client{
		BaseURL: stub.GitHubBaseURL,
		Tokens:  &fakeTokenProvider{tok: "test"},
		HTTP:    &http.Client{Transport: stub.Transport(mux)},
	}
}

// vouchProbeOpts reach each cannot-probe rung BY CONSTRUCTION.
type vouchProbeOpts struct {
	noGitHubClient bool
	noInstallation bool
	repoOverride   string
}

type vouchProbeFixture struct {
	s       *Server
	au      *auditFake
	rr      *promptRunRepo
	forge   *vouchProbeForge
	runRow  *run.Run
	stageID uuid.UUID
	clock   time.Time
}

func newVouchProbeFixture(t *testing.T, opts vouchProbeOpts) *vouchProbeFixture {
	t.Helper()
	f := &vouchProbeFixture{
		forge: &vouchProbeForge{compares: map[string][]string{}, statuses: map[string]int{}},
		clock: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC),
	}
	var gh *githubclient.Client
	if !opts.noGitHubClient {
		gh = newVouchProbeGitHubClient(t, f.forge)
	}
	repo := "x/y"
	if opts.repoOverride != "" {
		repo = opts.repoOverride
	}
	prURL := "https://github.com/x/y/pull/7"
	f.runRow = &run.Run{ID: uuid.New(), Repo: repo, State: run.StateRunning, InstallationID: instID(99), PullRequestURL: &prURL}
	if opts.noInstallation {
		f.runRow.InstallationID = nil
	}
	f.stageID = uuid.New()
	stage := &run.Stage{ID: f.stageID, RunID: f.runRow.ID, Type: run.StageTypeImplement}
	f.s, _, f.au, f.rr = newLineageServer(t, gh, f.runRow, stage)
	f.au.stampSequence = true
	return f
}

// appendRow seeds a chain row BY CONSTRUCTION (never through the control under
// test), one minute after the previous row, so timestamp and sequence agree.
func (f *vouchProbeFixture) appendRow(category string, fields map[string]any) {
	f.clock = f.clock.Add(time.Minute)
	payload, _ := json.Marshal(fields)
	f.au.mu.Lock()
	f.au.appended = append(f.au.appended, audit.ChainAppendParams{
		RunID: f.runRow.ID, Timestamp: f.clock, Category: category, Payload: payload,
	})
	f.au.mu.Unlock()
}

func (f *vouchProbeFixture) seedHead(category, sha string) {
	f.appendRow(category, map[string]any{"head_sha": sha})
}

// seedVerifiedVouch seeds a server-verified vouch row in the writer's shape.
func (f *vouchProbeFixture) seedVerifiedVouch(prior, vouched string) {
	f.appendRow(CategoryOperatorCommitVouched, map[string]any{
		"run_id": f.runRow.ID.String(), auditcomplete.VouchedSHAField: vouched, "reason": vouchProbeReason,
		auditcomplete.VouchPriorHeadSHAField: prior, auditcomplete.VouchHeadAdvanceVerifiedField: true,
	})
}

// vouch drives the REAL handler and decodes the response.
func (f *vouchProbeFixture) vouch(t *testing.T, sha string) vouchCommitResponse {
	t.Helper()
	w := postVouchCommit(t, f.s, f.runRow.ID, vouchCommitRequest{SHA: sha, Reason: vouchProbeReason}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("vouch %s: status = %d, want 200:\n%s", sha, w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal vouch response: %v", err)
	}
	return resp
}

// lastVouchPayload decodes the newest operator_commit_vouched row as a raw map.
func (f *vouchProbeFixture) lastVouchPayload(t *testing.T) map[string]any {
	t.Helper()
	f.au.mu.Lock()
	defer f.au.mu.Unlock()
	for i := len(f.au.appended) - 1; i >= 0; i-- {
		if f.au.appended[i].Category == CategoryOperatorCommitVouched {
			var m map[string]any
			if err := json.Unmarshal(f.au.appended[i].Payload, &m); err != nil {
				t.Fatalf("decode vouch payload: %v", err)
			}
			return m
		}
	}
	t.Fatal("no operator_commit_vouched row recorded")
	return nil
}

// assertNoAdvance asserts the row was recorded with today's key set, the
// response says the head did not advance, and the note names the rung.
func assertNoAdvance(t *testing.T, f *vouchProbeFixture, resp vouchCommitResponse, phrase string) {
	t.Helper()
	for _, unsafe := range []string{"fishhawk_reset_run_branch", "fishhawk_rebase_run_branch", "move the branch back", "fresh push", "naming the live head", "then re-vouch"} {
		if strings.Contains(resp.RecordedHeadAdvanceNote, unsafe) {
			t.Errorf("unsafe advice %q: %s", unsafe, resp.RecordedHeadAdvanceNote)
		}
	}
	if !strings.Contains(resp.RecordedHeadAdvanceNote, "Neither the fix-up nor the acceptance head advanced") {
		t.Errorf("missing readers: %s", resp.RecordedHeadAdvanceNote)
	}
	if !strings.Contains(resp.RecordedHeadAdvanceNote, "already the run's recorded head") && !strings.Contains(resp.RecordedHeadAdvanceNote, "Hold dispatch, approval and merge") {
		t.Errorf("missing hold advice: %s", resp.RecordedHeadAdvanceNote)
	}
	p := f.lastVouchPayload(t)
	if _, ok := p[auditcomplete.VouchPriorHeadSHAField]; ok {
		t.Errorf("non-advance payload carries %s: %v", auditcomplete.VouchPriorHeadSHAField, p)
	}
	if _, ok := p[auditcomplete.VouchHeadAdvanceVerifiedField]; ok {
		t.Errorf("non-advance payload carries %s: %v", auditcomplete.VouchHeadAdvanceVerifiedField, p)
	}
	if len(p) != 3 {
		t.Errorf("non-advance payload keys = %v, want exactly {run_id, vouched_sha, reason}", p)
	}
	if resp.RecordedHeadAdvanced {
		t.Error("recorded_head_advanced = true, want false")
	}
	if !strings.Contains(resp.RecordedHeadAdvanceNote, phrase) {
		t.Errorf("recorded_head_advance_note = %q, want it to contain %q", resp.RecordedHeadAdvanceNote, phrase)
	}
}

func assertAdvanced(t *testing.T, f *vouchProbeFixture, resp vouchCommitResponse, prior string) {
	t.Helper()
	if !resp.RecordedHeadAdvanced {
		t.Fatalf("recorded_head_advanced = false, want true (note %q)", resp.RecordedHeadAdvanceNote)
	}
	if resp.RecordedHeadAdvanceNote != "" {
		t.Errorf("recorded_head_advance_note = %q, want empty on an advance", resp.RecordedHeadAdvanceNote)
	}
	p := f.lastVouchPayload(t)
	if p[auditcomplete.VouchPriorHeadSHAField] != prior {
		t.Errorf("payload prior_head_sha = %v, want %s", p[auditcomplete.VouchPriorHeadSHAField], prior)
	}
	if p[auditcomplete.VouchHeadAdvanceVerifiedField] != true {
		t.Errorf("payload head_advance_verified = %v, want true", p[auditcomplete.VouchHeadAdvanceVerifiedField])
	}
}

// TestVouchHeadAdvance_FastForward_Advances: V fast-forwards the recorded head
// H and adds only itself, so the row carries both advance keys.
func TestVouchHeadAdvance_FastForward_Advances(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("acceptance_scenarios_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	assertAdvanced(t, f, f.vouch(t, vouchProbeTip), vouchProbeHead)
}

// TestVouchHeadAdvance_NotFastForward_NoAdvance: H carries a commit V lacks.
// ahead=[V] would pass every later rung, so the behind check is the only
// thing refusing the advance.
func TestVouchHeadAdvance_NotFastForward_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead, vouchProbeOther)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), "is not a fast-forward of the recorded head")
}

// TestVouchHeadAdvance_UnattributedIntermediateCommit_NoAdvance: A sits between
// H and V and is in no ledger category; the ledger is complete.
func TestVouchHeadAdvance_UnattributedIntermediateCommit_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeMid, vouchProbeTip)
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "is not run lineage")
	if !strings.Contains(resp.RecordedHeadAdvanceNote, vouchProbeMid) {
		t.Errorf("note %q does not name the offending commit %s", resp.RecordedHeadAdvanceNote, vouchProbeMid)
	}
}

// TestVouchHeadAdvance_IntermediateCommitVouchedFirst_Advances: A was the
// subject of an EARLIER verified vouch (recorded before the current seed, so
// the walk ignores it), so A is a closure-ledger member and V verifies.
func TestVouchHeadAdvance_IntermediateCommitVouchedFirst_Advances(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("pull_request_opened", vouchProbeOlder)
	f.seedVerifiedVouch(vouchProbeOlder, vouchProbeMid)
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeMid, vouchProbeTip)
	assertAdvanced(t, f, f.vouch(t, vouchProbeTip), vouchProbeHead)
}

// TestVouchHeadAdvance_UnverifiedIntermediateVouch_NoAdvance (approval
// condition C5): a foreign A vouched UNVERIFIED (not a fast-forward) is a
// lineage-ledger member, but NOT a closure member, so V over A stays
// unverified. Transitive trust runs only through verified edges.
func TestVouchHeadAdvance_UnverifiedIntermediateVouch_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeMid, vouchProbeHead, vouchProbeOther)
	f.forge.set(vouchProbeHead, vouchProbeMid, vouchProbeMid)
	f.forge.setPRHead(vouchProbeMid)
	assertNoAdvance(t, f, f.vouch(t, vouchProbeMid), "is not a fast-forward")

	f.forge.setPRHead(vouchProbeTip)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeMid, vouchProbeTip)
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the commit "+vouchProbeMid+" between the recorded head")
}

// TestVouchHeadAdvance_IntermediateWhileTipLive_NoteNamesRealExit (#5280,
// approval condition D3): H -> A -> V with the live pull-request head at V.
// Following the OLD remedy ("vouch A first, then re-vouch V") dead-ends: A is
// not the live head, so its vouch is recorded unverified and never joins the
// closure ledger, and the re-vouch of V stays unverified. The rung (j) note
// must explain when a future intermediate can be verified.
func TestVouchHeadAdvance_IntermediateWhileTipLive_NoteNamesRealExit(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.setPRHead(vouchProbeTip)
	f.forge.set(vouchProbeMid, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeMid, vouchProbeMid)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeMid, vouchProbeTip)

	// The old remedy, step 1: vouch A while V is live. Recorded unverified.
	assertNoAdvance(t, f, f.vouch(t, vouchProbeMid), "is not the run's live pull-request head "+vouchProbeTip)
	// Step 2: re-vouch V. Still unverified, and the note names the real exit.
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the commit "+vouchProbeMid+" between the recorded head")
	for _, phrase := range []string{
		"An intermediate commit can only be verified while it is the run's live pull-request head",
		"vouch each commit as it is pushed",
		"does not have exactly two parents",
	} {
		if !strings.Contains(resp.RecordedHeadAdvanceNote, phrase) {
			t.Errorf("recorded_head_advance_note = %q, want it to contain %q", resp.RecordedHeadAdvanceNote, phrase)
		}
	}
	if strings.Contains(resp.RecordedHeadAdvanceNote, "first, then re-vouch") {
		t.Errorf("recorded_head_advance_note = %q still names the dead-end remedy", resp.RecordedHeadAdvanceNote)
	}

	// In a fresh history, vouch each edit while it is live.
	f = newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeMid, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeMid, vouchProbeMid)
	f.forge.setPRHead(vouchProbeMid)
	assertAdvanced(t, f, f.vouch(t, vouchProbeMid), vouchProbeHead)
	f.forge.setPRHead(vouchProbeTip)
	f.forge.set(vouchProbeTip, vouchProbeMid)
	f.forge.set(vouchProbeMid, vouchProbeTip, vouchProbeTip)
	assertAdvanced(t, f, f.vouch(t, vouchProbeTip), vouchProbeMid)
}

// TestVouchHeadAdvance_NoRecordedHead_NoForgeCall: a vouch never invents a
// head, and the probe returns before any compare.
func TestVouchHeadAdvance_NoRecordedHead_NoForgeCall(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), "no recorded head")
	if n := f.forge.calls(); n != 0 {
		t.Errorf("compare calls = %d, want 0", n)
	}
}

// TestVouchHeadAdvance_AlreadyRecordedHead_NoAdvance: vouching the recorded
// head itself moves nothing.
func TestVouchHeadAdvance_AlreadyRecordedHead_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	assertNoAdvance(t, f, f.vouch(t, vouchProbeHead), "is already the run's recorded head")
	if n := f.forge.calls(); n != 0 {
		t.Errorf("compare calls = %d, want 0", n)
	}
}

// TestVouchHeadAdvance_CompareError_NoAdvance: each compare failing answers
// its own note.
func TestVouchHeadAdvance_CompareError_NoAdvance(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(*vouchProbeForge)
		phrase string
	}{
		{"behind compare 500", func(g *vouchProbeForge) {
			g.fail(vouchProbeTip, vouchProbeHead, http.StatusInternalServerError)
			g.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
		}, "comparing the vouched commit " + vouchProbeTip + " against the recorded head"},
		{"ahead compare 500", func(g *vouchProbeForge) {
			g.set(vouchProbeTip, vouchProbeHead)
			g.fail(vouchProbeHead, vouchProbeTip, http.StatusInternalServerError)
		}, "comparing the recorded head " + vouchProbeHead + " against the vouched commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newVouchProbeFixture(t, vouchProbeOpts{})
			f.seedHead("fixup_pushed", vouchProbeHead)
			tt.setup(f.forge)
			assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), tt.phrase)
		})
	}
}

// TestVouchHeadAdvance_EmptyAhead_NoAdvance: an empty ahead list is not ahead.
func TestVouchHeadAdvance_EmptyAhead_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip)
	assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), "is not ahead of the recorded head")
}

// TestVouchHeadAdvance_AheadAtCap_NoAdvance: a compare at the 250-commit cap
// may be truncated, so the probe fails closed. Every listed commit is a
// recorded head, so the closure check alone would pass.
func TestVouchHeadAdvance_AheadAtCap_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	ahead := make([]string, 0, vouchProbeCompareCap)
	for i := 0; i < vouchProbeCompareCap-1; i++ {
		sha := fmt.Sprintf("%040x", i+1)
		f.seedHead("child_pushed", sha)
		ahead = append(ahead, sha)
	}
	f.seedHead("fixup_pushed", vouchProbeHead)
	ahead = append(ahead, vouchProbeTip)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, ahead...)
	assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), "too many commits to prove")
}

// TestVouchHeadAdvance_LedgerIncomplete_NoAdvance: the closure ledger's
// slices_integrated read fails (a category the prior-head read never touches).
// ahead=[V] would pass the closure check on the partial ledger, so the
// completeness check is the only thing refusing the advance.
func TestVouchHeadAdvance_LedgerIncomplete_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	f.au.listByCategoryErrCategory = lineageIntegrationLedgerCategory
	assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), "the run lineage ledger could not be read completely")
}

// TestVouchHeadAdvance_RecordedHeadReadError_NoAdvance: a reported-head read
// error never stamps a prior from a partial read.
func TestVouchHeadAdvance_RecordedHeadReadError_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	f.au.listByCategoryErrCategory = "acceptance_scenarios_pushed"
	assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), "the recorded head could not be read")
}

// TestVouchHeadAdvance_CannotProbe_PayloadUnchanged: with no forge to ask, the
// vouch records today's key set. The forge stub would verify the advance, so
// each cannot-probe guard is the only thing refusing it.
func TestVouchHeadAdvance_CannotProbe_PayloadUnchanged(t *testing.T) {
	tests := []struct {
		name   string
		opts   vouchProbeOpts
		phrase string
	}{
		{"no GitHub client", vouchProbeOpts{noGitHubClient: true}, "no GitHub client is wired"},
		{"no installation", vouchProbeOpts{noInstallation: true}, "the run has no installation"},
		{"unparseable repo", vouchProbeOpts{repoOverride: "not-a-slug"}, "the run repo is unparseable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newVouchProbeFixture(t, tt.opts)
			f.seedHead("fixup_pushed", vouchProbeHead)
			f.forge.set(vouchProbeTip, vouchProbeHead)
			f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
			assertNoAdvance(t, f, f.vouch(t, vouchProbeTip), tt.phrase)
		})
	}
}

// TestVouchHeadAdvance_DecomposedParent_IntegrationSeed_Advances (approval
// condition C4): a decomposed parent's only head is its fan-in integration
// merge F. The acceptance-seeded walk resolves F, the fix-up walk has no seed,
// so F is the ONE prior and the vouch F→W verifies.
//
// The readers pin what the stamp moves: the acceptance-seeded walk (the one
// #4874 runs) reaches W, while the fix-up resolvers still answer "" because
// the fix-up seed has no integration category, so no fix-up expectation exists
// and the runner keeps its checkout-only path. The response and the docs say
// exactly that.
func TestVouchHeadAdvance_DecomposedParent_IntegrationSeed_Advances(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.appendRow(lineageIntegrationCommitCategory, map[string]any{"merge_sha": vouchProbeFanIn})
	f.forge.set(vouchProbeTip, vouchProbeFanIn)
	f.forge.set(vouchProbeFanIn, vouchProbeTip, vouchProbeTip)
	assertAdvanced(t, f, f.vouch(t, vouchProbeTip), vouchProbeFanIn)

	ctx := context.Background()
	if got := f.s.resolveFixupExpectedHeadSHA(ctx, f.runRow.ID, f.stageID); got != "" {
		t.Errorf("resolveFixupExpectedHeadSHA = %q, want \"\" (no fix-up seed on an integration-only parent)", got)
	}
	if got, err := f.s.recordedFixupHead(ctx, f.runRow.ID); got != "" || err != nil {
		t.Errorf("recordedFixupHead = (%q, %v), want (\"\", nil)", got, err)
	}
	var d vouchProofDiagnostics
	if decision := f.s.vouchPriorHead(ctx, f.runRow.ID, &d); decision != "" || d.Prior != vouchProbeTip {
		t.Errorf("vouchPriorHead = %q, %s, want %s", d.Prior, decision, vouchProbeTip)
	}
}

// TestVouchHeadAdvance_WalksDisagree_NoAdvance (approval condition C4): the
// fix-up walk resolves the reported head H while the acceptance-seeded walk
// resolves the newer integration merge F. No single prior exists, so the vouch
// is recorded unverified, even though the forge would verify V over H.
func TestVouchHeadAdvance_WalksDisagree_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("pull_request_opened", vouchProbeHead)
	f.appendRow(lineageIntegrationCommitCategory, map[string]any{"merge_sha": vouchProbeFanIn})
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the fix-up walk resolves the recorded head "+vouchProbeHead+" but the acceptance-seeded walk resolves "+vouchProbeFanIn)
}

// TestVouchHeadAdvance_ChainedVerifiedVouches_Advance: a second verified vouch
// stamps the head the first one advanced to (both walks agree on it).
func TestVouchHeadAdvance_ChainedVerifiedVouches_Advance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeMid, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeMid, vouchProbeMid)
	f.forge.setPRHead(vouchProbeMid)
	assertAdvanced(t, f, f.vouch(t, vouchProbeMid), vouchProbeHead)
	f.forge.setPRHead(vouchProbeTip)
	f.forge.set(vouchProbeTip, vouchProbeMid)
	f.forge.set(vouchProbeMid, vouchProbeTip, vouchProbeTip)
	assertAdvanced(t, f, f.vouch(t, vouchProbeTip), vouchProbeMid)
}

// TestVouchCommit_RunBoundToken_RefusedBeforeProbe (approval condition C8): a
// run-bound mcp:run:* token is still refused on POST vouch-commit, before the
// probe runs, on a fixture where the probe would verify an advance.
func TestVouchCommit_RunBoundToken_RefusedBeforeProbe(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	runBound := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject: "mcp:run:" + f.runRow.ID.String(), TokenID: "tok-run", Scopes: []string{"write:stages"},
		}))
	}
	w := postVouchCommit(t, f.s, f.runRow.ID, vouchCommitRequest{SHA: vouchProbeTip, Reason: vouchProbeReason}, runBound)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "run_token_forbidden") {
		t.Fatalf("status = %d body = %s, want 403 run_token_forbidden", w.Code, w.Body.String())
	}
	if vouchAudit(f.au) != nil {
		t.Error("a run-bound token appended an operator_commit_vouched row")
	}
	if n := f.forge.calls(); n != 0 {
		t.Errorf("compare calls = %d, want 0 (the probe ran before the refusal)", n)
	}
}

// vouchProbeAuditRepo wraps the fixture's auditFake so a test can fail ONE
// run's read of a category, or only the Nth read of it, which the
// category-wide listByCategoryErrCategory injection cannot express. nilRows
// prepends a nil entry to every successful read.
type vouchProbeAuditRepo struct {
	*auditFake
	mu      sync.Mutex
	calls   map[string]int
	failRun uuid.UUID // uuid.Nil matches every run
	failCat string
	failNth int // 0 fails every matching read
	nilRows bool
}

func (r *vouchProbeAuditRepo) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	r.mu.Lock()
	if r.calls == nil {
		r.calls = map[string]int{}
	}
	r.calls[category]++
	n := r.calls[category]
	r.mu.Unlock()
	if category == r.failCat && (r.failRun == uuid.Nil || r.failRun == runID) && (r.failNth == 0 || r.failNth == n) {
		return nil, errors.New("vouchProbeAuditRepo: injected read error for " + category)
	}
	entries, err := r.auditFake.ListForRunByCategory(ctx, runID, category)
	if err != nil || !r.nilRows {
		return entries, err
	}
	return append([]*audit.Entry{nil}, entries...), nil
}

// wrapAudit installs a vouchProbeAuditRepo over the fixture's auditFake.
func (f *vouchProbeFixture) wrapAudit() *vouchProbeAuditRepo {
	w := &vouchProbeAuditRepo{auditFake: f.au}
	f.s.cfg.AuditRepo = w
	return w
}

// addChild registers a decomposition child of the fixture run.
func (f *vouchProbeFixture) addChild() *run.Run {
	parent := f.runRow.ID
	child := &run.Run{ID: uuid.New(), Repo: f.runRow.Repo, State: run.StateRunning, DecomposedFrom: &parent}
	f.rr.getRuns[child.ID] = child
	return child
}

// appendChildRow seeds a chain row on a child run BY CONSTRUCTION.
func (f *vouchProbeFixture) appendChildRow(childID uuid.UUID, category string, fields map[string]any) {
	f.clock = f.clock.Add(time.Minute)
	payload, _ := json.Marshal(fields)
	f.au.mu.Lock()
	f.au.appended = append(f.au.appended, audit.ChainAppendParams{
		RunID: childID, Timestamp: f.clock, Category: category, Payload: payload,
	})
	f.au.mu.Unlock()
}

// TestVouchClosureLedger_Members: the closure ledger holds the run's and its
// children's reported heads, clean recorded merges, fan-in merges and EARLIER
// verified vouches (lowercased), and excludes a non-clean rebase, an
// unverified vouch and undecodable rows. A nil entry in a read is skipped.
func TestVouchClosureLedger_Members(t *testing.T) {
	const (
		parentHead   = "1111111100000000000000000000000000000000"
		cleanMerge   = "2222222200000000000000000000000000000000"
		dirtyMerge   = "3333333300000000000000000000000000000000"
		sliceMerge   = "4444444400000000000000000000000000000000"
		fanInMerge   = "5555555500000000000000000000000000000000"
		verified     = "6666666600000000000000000000000000000000"
		unverified   = "7777777700000000000000000000000000000000"
		childHeadMix = "ABCDEF0000000000000000000000000000000000"
		childVouch   = "8888888800000000000000000000000000000000"
	)
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.wrapAudit().nilRows = true
	f.seedHead("pull_request_opened", parentHead)
	f.appendRow(CategoryBranchRebased, map[string]any{
		"merge_commit_sha": cleanMerge, "new_head_sha": cleanMerge, "clean_verified": true,
	})
	f.appendRow(CategoryBranchRebased, map[string]any{
		"merge_commit_sha": dirtyMerge, "new_head_sha": "9999999900000000000000000000000000000000", "clean_verified": true,
	})
	f.appendRow(lineageIntegrationLedgerCategory, map[string]any{"integration_commit_shas": []string{sliceMerge}})
	f.appendRow(lineageIntegrationCommitCategory, map[string]any{"merge_sha": fanInMerge})
	f.seedVerifiedVouch(parentHead, verified)
	f.appendRow(CategoryOperatorCommitVouched, map[string]any{auditcomplete.VouchedSHAField: unverified, "reason": vouchProbeReason})
	f.au.mu.Lock()
	for _, cat := range []string{"fixup_pushed", CategoryBranchRebased, lineageIntegrationLedgerCategory, lineageIntegrationCommitCategory, CategoryOperatorCommitVouched} {
		f.au.appended = append(f.au.appended, audit.ChainAppendParams{RunID: f.runRow.ID, Category: cat, Payload: json.RawMessage(`not json`)})
	}
	f.au.mu.Unlock()
	child := f.addChild()
	f.appendChildRow(child.ID, "child_pushed", map[string]any{"head_sha": childHeadMix})
	f.appendChildRow(child.ID, CategoryOperatorCommitVouched, map[string]any{
		auditcomplete.VouchedSHAField: childVouch, auditcomplete.VouchPriorHeadSHAField: childHeadMix,
		auditcomplete.VouchHeadAdvanceVerifiedField: true,
	})

	ledger, complete := f.s.vouchClosureLedger(context.Background(), f.runRow)
	if !complete {
		t.Fatal("complete = false, want true")
	}
	for _, sha := range []string{parentHead, cleanMerge, sliceMerge, fanInMerge, verified, strings.ToLower(childHeadMix), childVouch} {
		if _, ok := ledger[sha]; !ok {
			t.Errorf("ledger lacks %s: %v", sha, ledger)
		}
	}
	for _, sha := range []string{dirtyMerge, unverified, childHeadMix} {
		if _, ok := ledger[sha]; ok {
			t.Errorf("ledger carries %s, want it excluded", sha)
		}
	}
	if len(ledger) != 7 {
		t.Errorf("ledger = %v, want exactly 7 members", ledger)
	}
}

// TestVouchClosureLedger_ReadFailure_Incomplete: every read the closure
// ledger performs failing, on the run or on a child, answers complete=false.
func TestVouchClosureLedger_ReadFailure_Incomplete(t *testing.T) {
	tests := []struct {
		name  string
		child bool
		cat   string
	}{
		{"parent reported head", false, "pull_request_opened"},
		{"parent branch_rebased", false, CategoryBranchRebased},
		{"parent slices_integrated", false, lineageIntegrationLedgerCategory},
		{"parent integration_commit_recorded", false, lineageIntegrationCommitCategory},
		{"parent vouches", false, CategoryOperatorCommitVouched},
		{"child reported head", true, "child_pushed"},
		{"child vouches", true, CategoryOperatorCommitVouched},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newVouchProbeFixture(t, vouchProbeOpts{})
			child := f.addChild()
			w := f.wrapAudit()
			w.failCat = tt.cat
			if tt.child {
				w.failRun = child.ID
			} else {
				w.failRun = f.runRow.ID
			}
			if _, complete := f.s.vouchClosureLedger(context.Background(), f.runRow); complete {
				t.Errorf("complete = true with the %s read failing, want false", tt.cat)
			}
		})
	}
}

// TestVouchClosureLedger_ChildEnumeration_Incomplete: the children cannot be
// listed (no run repository, or a list error), so the ledger is incomplete.
func TestVouchClosureLedger_ChildEnumeration_Incomplete(t *testing.T) {
	t.Run("no run repository", func(t *testing.T) {
		f := newVouchProbeFixture(t, vouchProbeOpts{})
		f.s.cfg.RunRepo = nil
		if _, complete := f.s.vouchClosureLedger(context.Background(), f.runRow); complete {
			t.Error("complete = true with no run repository, want false")
		}
	})
	t.Run("list error", func(t *testing.T) {
		f := newVouchProbeFixture(t, vouchProbeOpts{})
		f.rr.listRunsErr = errors.New("runs unreadable")
		if _, complete := f.s.vouchClosureLedger(context.Background(), f.runRow); complete {
			t.Error("complete = true with the child list failing, want false")
		}
	})
}

// TestVouchPriorHead_Edges: no audit repository answers no prior; the
// acceptance-seeded walk's seed or walk read failing is returned, never a
// prior from a partial read.
func TestVouchPriorHead_Edges(t *testing.T) {
	t.Run("no audit repository", func(t *testing.T) {
		f := newVouchProbeFixture(t, vouchProbeOpts{})
		f.s.cfg.AuditRepo = nil
		var d vouchProofDiagnostics
		if decision := f.s.vouchPriorHead(t.Context(), f.runRow.ID, &d); decision != "" || d.Prior != "" {
			t.Errorf("vouchPriorHead = %q, %s, want no prior", d.Prior, decision)
		}
	})
	t.Run("acceptance seed read error", func(t *testing.T) {
		f := newVouchProbeFixture(t, vouchProbeOpts{})
		f.seedHead("fixup_pushed", vouchProbeHead)
		f.au.listByCategoryErrCategory = lineageIntegrationCommitCategory
		var d vouchProofDiagnostics
		if decision := f.s.vouchPriorHead(t.Context(), f.runRow.ID, &d); decision != vouchPriorFailed || d.Prior != "" {
			t.Errorf("vouchPriorHead = %q, %s, want prior read failure", d.Prior, decision)
		}
	})
	t.Run("acceptance walk read error", func(t *testing.T) {
		f := newVouchProbeFixture(t, vouchProbeOpts{})
		f.seedHead("fixup_pushed", vouchProbeHead)
		w := f.wrapAudit()
		w.failCat = CategoryBranchRebased
		w.failNth = 2 // the fix-up walk's read passes; the acceptance-seeded walk's fails
		var d vouchProofDiagnostics
		if decision := f.s.vouchPriorHead(t.Context(), f.runRow.ID, &d); decision != vouchPriorFailed || d.Prior != "" {
			t.Errorf("vouchPriorHead = %q, %s, want prior read failure", d.Prior, decision)
		}
	})
}

// TestVouchClosureLedger_FieldDecoders: an undecodable payload contributes no
// member from any decoder.
func TestVouchClosureLedger_FieldDecoders(t *testing.T) {
	bad := json.RawMessage(`not json`)
	for name, field := range map[string]func(json.RawMessage) []string{
		"headSHAField":               headSHAField,
		"cleanMergeCommitField":      cleanMergeCommitField,
		"integrationCommitSHAsField": integrationCommitSHAsField,
		"integrationMergeSHAField":   integrationMergeSHAField,
		"verifiedVouchField":         verifiedVouchField,
	} {
		if got := field(bad); got != nil {
			t.Errorf("%s(undecodable) = %v, want nil", name, got)
		}
	}
}

// --- #4856 fix-up pass: the live-head rung, the probe deadline, the recorded
// head's shape and the reset-before-re-vouch walk ---

// TestVouchHeadAdvance_NotLiveHead_NoAdvance: V fast-forwards H and adds only
// itself, so every later rung would verify, but the run's live pull-request
// head is another commit. Only the live head may advance the recorded head, and
// the probe refuses before any compare (so the post-compare re-read cannot be
// what refuses it).
func TestVouchHeadAdvance_NotLiveHead_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	f.forge.setPRHead(vouchProbeOther)
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the vouched commit "+vouchProbeTip+" is not the run's live pull-request head "+vouchProbeOther)
	if n := f.forge.calls(); n != 0 {
		t.Errorf("compare calls = %d, want 0 (the live-head rung runs before the compares)", n)
	}
}

// TestVouchHeadAdvance_LiveHeadUnresolved_NoAdvance: the pull request cannot
// be read, so the vouched commit cannot be verified as the live head; the
// probe fails closed before any compare.
func TestVouchHeadAdvance_LiveHeadUnresolved_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	f.forge.prStatus = http.StatusInternalServerError
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the run's live pull-request head could not be resolved")
	if !strings.Contains(resp.RecordedHeadAdvanceNote, "Retry only after a transient failure") {
		t.Errorf("note %q does not name the remedy", resp.RecordedHeadAdvanceNote)
	}
	if n := f.forge.calls(); n != 0 {
		t.Errorf("compare calls = %d, want 0", n)
	}
}

// TestVouchHeadAdvance_LiveHeadMovedDuringProbe_NoAdvance: the live head is V
// when the probe starts and the compares verify V, but a push lands during the
// compares; the post-compare re-read sees the new head and refuses the stamp.
func TestVouchHeadAdvance_LiveHeadMovedDuringProbe_NoAdvance(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	f.forge.setPRHead(vouchProbeTip, vouchProbeOther)
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the run's live pull-request head moved from "+vouchProbeTip+" to "+vouchProbeOther+" while the vouch was being verified")
	if n := f.forge.calls(); n != 2 {
		t.Errorf("compare calls = %d, want 2 (both compares ran before the re-read)", n)
	}
	if n := f.forge.prReads(); n != 2 {
		t.Errorf("pull-request reads = %d, want 2 (the pre-compare read and the re-read)", n)
	}
}

// TestVouchHeadAdvance_ProbeDeadline_RecordsThreeKeyRow: a forge that hangs
// rather than failing fast cannot keep the vouch from being recorded. The
// compare blocks past the probe's own deadline; the vouch still answers 200,
// records the three-key row and names the expired deadline.
func TestVouchHeadAdvance_ProbeDeadline_RecordsThreeKeyRow(t *testing.T) {
	prev := vouchHeadAdvanceProbeTimeout
	vouchHeadAdvanceProbeTimeout = timescale.D(200 * time.Millisecond)
	t.Cleanup(func() { vouchHeadAdvanceProbeTimeout = prev })
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.forge.blockCompares = true
	start := time.Now()
	resp := f.vouch(t, vouchProbeTip)
	if elapsed := time.Since(start); elapsed > timescale.D(3*time.Second) {
		t.Errorf("vouch took %s, want it bounded near the %s probe deadline", elapsed, vouchHeadAdvanceProbeTimeout)
	}
	assertNoAdvance(t, f, resp, "the head-advance probe's "+vouchHeadAdvanceProbeTimeout.String()+" deadline expired")
}

// TestVouchHeadAdvance_NonHexRecordedHead_NoForgeCall: a reported head_sha is
// only required to be non-empty, so a ref name can be the recorded head. It
// never reaches the forge as a compare operand (where it would be movable) and
// is never echoed raw into the note.
func TestVouchHeadAdvance_NonHexRecordedHead_NoForgeCall(t *testing.T) {
	const refHead = "feature/movable-ref"
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("pull_request_opened", refHead)
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the run's recorded head is not a full commit id")
	if strings.Contains(resp.RecordedHeadAdvanceNote, refHead) {
		t.Errorf("note %q echoes the raw recorded head", resp.RecordedHeadAdvanceNote)
	}
	if n := f.forge.calls(); n != 0 {
		t.Errorf("compare calls = %d, want 0", n)
	}
}

// TestVouchHeadAdvance_ResetBeforeReVouch_AdvanceMatchesWalk (concern
// e32e07e1): reported head H; a legacy vouch of V; a foreign push X; a reset
// X→V (reset selects the legacy-vouched V as the last run-authored HEAD); then
// a verified re-vouch of V. The reset is off the walked chain, so it re-seeds
// the walk at H rather than ending it, the probe stamps H→V, and every reader
// then answers V. The regression assertion: the response's
// recorded_head_advanced agrees with what the walk resolves.
func TestVouchHeadAdvance_ResetBeforeReVouch_AdvanceMatchesWalk(t *testing.T) {
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("fixup_pushed", vouchProbeHead)
	f.appendRow(CategoryOperatorCommitVouched, map[string]any{
		"run_id": f.runRow.ID.String(), auditcomplete.VouchedSHAField: vouchProbeTip, "reason": vouchProbeReason,
	})
	f.appendRow(CategoryBranchReset, map[string]any{
		"prior_head_sha": vouchProbeOther, "reset_to_sha": vouchProbeTip, "dropped_offending_sha": vouchProbeOther,
	})
	f.forge.set(vouchProbeTip, vouchProbeHead)
	f.forge.set(vouchProbeHead, vouchProbeTip, vouchProbeTip)
	ctx := context.Background()
	if got, err := f.s.recordedFixupHead(ctx, f.runRow.ID); got != vouchProbeHead || err != nil {
		t.Fatalf("precondition: recordedFixupHead = (%q, %v), want the re-seeded %s", got, err, vouchProbeHead)
	}

	resp := f.vouch(t, vouchProbeTip)
	assertAdvanced(t, f, resp, vouchProbeHead)

	resolved := f.s.resolveFixupExpectedHeadSHA(ctx, f.runRow.ID, f.stageID)
	strict, err := f.s.recordedFixupHead(ctx, f.runRow.ID)
	if err != nil {
		t.Fatalf("recordedFixupHead: %v", err)
	}
	var d vouchProofDiagnostics
	if decision := f.s.vouchPriorHead(ctx, f.runRow.ID, &d); decision != "" {
		t.Fatalf("vouchPriorHead = %q, %s", d.Prior, decision)
	}
	prior := d.Prior
	for name, got := range map[string]string{"resolveFixupExpectedHeadSHA": resolved, "recordedFixupHead": strict, "vouchPriorHead": prior} {
		if got != vouchProbeTip {
			t.Errorf("%s = %q, want the re-vouched tip %s", name, got, vouchProbeTip)
		}
	}
	if resp.RecordedHeadAdvanced != (resolved == vouchProbeTip) {
		t.Errorf("recorded_head_advanced = %v but the walk resolves %q: the response reports an advance the walk does not reach", resp.RecordedHeadAdvanced, resolved)
	}
}

// Exercise the initial publish and #5217 settlement independently.
func TestVouchCommit_TrackedRepoCase(t *testing.T) {
	setURL := func(f *acceptanceRepublishFixture) {
		f.repo.mu.Lock()
		defer f.repo.mu.Unlock()
		*f.repo.runs[f.runID].PullRequestURL = "https://github.com/X/Y/pull/7"
	}
	t.Run("vouch", func(t *testing.T) {
		f := newAcceptanceRepublishFixture(t)
		setURL(f)
		f.vouchWhileAcceptanceRunning(t)
	})
	t.Run("settlement", func(t *testing.T) {
		f := newAcceptanceRepublishFixture(t)
		f.vouchWhileAcceptanceRunning(t)
		f.settleAcceptance(t)
		setURL(f)
		before := len(vouchCreatorCalls(f.creator))
		w := f.ship(t, validAcceptanceBytes(t))
		calls := f.callsSince(before)
		if w.Code != http.StatusCreated || len(calls) != 1 || calls[0].HeadSHA != vouchedSHA || calls[0].Conclusion != forge.CheckRunConclusionSuccess {
			t.Fatalf("ship status %d, checks %+v, want 201 and one success at %s", w.Code, calls, vouchedSHA)
		}
	})
}

// TestVouchCommit_PublishBoundReusesProbeLiveHead: on a verified advance the
// probe read the live head twice (before and after the compares) and the
// audit-check publish bound reuses that read, so the vouch makes no third
// pull-request read; the check is still stamped at the vouched head.
func TestVouchCommit_PublishBoundReusesProbeLiveHead(t *testing.T) {
	creator := &vouchCheckCreator{}
	s, au, runID := newVouchRepublishServer(t, creator)
	probe := &vouchProbeForge{compares: map[string][]string{}, statuses: map[string]int{}}
	s.cfg.GitHub = newVouchProbeGitHubClient(t, probe)
	probe.setPRHead(vouchedSHA)
	au.stampSequence = true
	payload, _ := json.Marshal(map[string]any{"head_sha": vouchProbeHead})
	au.mu.Lock()
	au.appended = append(au.appended, audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC), Category: "fixup_pushed", Payload: payload,
	})
	au.mu.Unlock()
	probe.set(vouchedSHA, vouchProbeHead)
	probe.set(vouchProbeHead, vouchedSHA, vouchedSHA)

	w := postVouchCommit(t, s, runID, vouchCommitRequest{SHA: vouchedSHA, Reason: vouchProbeReason}, withVouchOperator)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp vouchCommitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.RecordedHeadAdvanced {
		t.Fatalf("precondition: recorded_head_advanced = false (note %q)", resp.RecordedHeadAdvanceNote)
	}
	if !resp.AuditCheckRepublished || resp.AuditCheckRepublishWarning != "" {
		t.Errorf("audit_check_republished = %v, warning %q; want a clean re-post", resp.AuditCheckRepublished, resp.AuditCheckRepublishWarning)
	}
	if n := probe.prReads(); n != 2 {
		t.Errorf("pull-request reads = %d, want 2 (the publish bound reuses the probe's re-read)", n)
	}
}

// TestVouchHeadAdvance_WalksDisagree_NonHexHeadFormatted: the disagreement
// rung runs before the recorded head's shape check, so a ref-name reported
// head can reach its note; it is rendered through formatReportedHeadObjectID,
// never raw.
func TestVouchHeadAdvance_WalksDisagree_NonHexHeadFormatted(t *testing.T) {
	const refHead = "feature/movable-ref"
	f := newVouchProbeFixture(t, vouchProbeOpts{})
	f.seedHead("pull_request_opened", refHead)
	f.appendRow(lineageIntegrationCommitCategory, map[string]any{"merge_sha": vouchProbeFanIn})
	resp := f.vouch(t, vouchProbeTip)
	assertNoAdvance(t, f, resp, "the fix-up walk resolves the recorded head "+reportedHeadObjectIDFallback+" but the acceptance-seeded walk resolves "+vouchProbeFanIn)
	if strings.Contains(resp.RecordedHeadAdvanceNote, refHead) {
		t.Errorf("note %q echoes the raw recorded head", resp.RecordedHeadAdvanceNote)
	}
}

// The in-process handler sees the same minted child, system evidence and
// immutable graph as the proof tests. The operator never supplies a base.
func handVouchServer(t *testing.T, g *vouchProofGraph, creator *vouchCheckCreator) *Server {
	t.Helper()
	s, _, _ := newVouchRepublishServerOpts(t, creator, vouchRepublishOpts{
		noGitHubClient: true, noPublisher: creator == nil, graph: g,
	})
	return s
}

func seedHandVouch(t *testing.T, g *vouchProofGraph, fixup bool) {
	t.Helper()
	g.seedProof(t)
	slice := g.slice()
	slice["merge_sha"] = g.prior
	g.seed(t, lineageIntegrationCommitCategory, slice)
	if fixup {
		g.audit.seed(t, g.run.ID, "fixup_pushed", audit.ActorAgent, map[string]any{"head_sha": g.prior})
	}
}

func checkHandWalks(t *testing.T, s *Server, g *vouchProofGraph, want string, fixup bool) {
	t.Helper()
	got := s.acceptanceHeadForRun(t.Context(), g.run.ID, uuid.Nil)
	strict, err := s.recordedFixupHead(t.Context(), g.run.ID)
	t.Logf("acceptance=%s fixup=%s", got, strict)
	if got != want || err != nil || fixup && strict != want || !fixup && strict != "" {
		t.Errorf("walks = %s, %s, %v, want %s (fixup seed %t)", got, strict, err, want, fixup)
	}
}

func checkHandRebases(t *testing.T, s *Server, g *vouchProofGraph, verified, fixup bool) {
	t.Helper()
	prior, want := g.vouched, g.prior
	if verified {
		want = prior
	}
	checkHandWalks(t, s, g, want, fixup)
	for i, head := range []string{"8c454d3e00000000000000000000000000000000", "2d08c3a800000000000000000000000000000000"} {
		g.audit.seq = []int64{203768, 204144}[i]
		s.writeBranchRebasedAudit(t.Context(), mergeCandidateActor{Kind: audit.ActorUser, Subject: "github:ops"},
			g.run.ID, g.number, g.head, g.trustedRef, prior, head, head, false, "update base", "", nil, []string{proofT, proofX}[i], true)
		prior = head
		if verified {
			want = head
		}
		checkHandWalks(t, s, g, want, fixup)
	}
}

func postHandVouch(t *testing.T, s *Server, g *vouchProofGraph, verified bool, auth func(*http.Request) *http.Request) vouchCommitResponse {
	t.Helper()
	before := len(g.audit.snapshot(g.run.ID, CategoryOperatorCommitVouched))
	w := postVouchCommit(t, s, g.run.ID, vouchCommitRequest{SHA: strings.ToUpper(g.vouched), Reason: vouchProbeReason}, auth)
	var resp vouchCommitResponse
	var body map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("vouch status %d: %s", w.Code, w.Body)
	}
	rows := g.audit.snapshot(g.run.ID, CategoryOperatorCommitVouched)
	if len(rows) != before+1 {
		t.Fatalf("vouches %d -> %d, want one append", before, len(rows))
	}
	row := rows[before]
	var payload map[string]any
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	t.Logf("HTTP %d advanced=%t republished=%t seq=%d audit=%v requests=%d", w.Code, resp.RecordedHeadAdvanced, resp.AuditCheckRepublished, row.Sequence, payload, len(g.calls))
	if row.ActorKind == nil || *row.ActorKind != audit.ActorUser || row.ActorSubject == nil || *row.ActorSubject != "github:ops" {
		t.Errorf("expected user declaration, got %+v", row)
	}
	want := map[string]any{"run_id": g.run.ID.String(), "vouched_sha": g.vouched, "reason": vouchProbeReason}
	if verified {
		want["prior_head_sha"], want["head_advance_verified"] = g.prior, true
	}
	if !maps.Equal(payload, want) {
		t.Errorf("stored edge = %v, want %v", payload, want)
	}
	delete(want, "prior_head_sha")
	delete(want, "head_advance_verified")
	want["recorded_head_advanced"], want["audit_check_republished"] = verified, resp.AuditCheckRepublished
	if !verified {
		want["recorded_head_advance_note"] = resp.RecordedHeadAdvanceNote
		if !strings.Contains(resp.RecordedHeadAdvanceNote, "Neither the fix-up nor the acceptance head advanced") {
			t.Errorf("missing refusal: %s", resp.RecordedHeadAdvanceNote)
		}
	}
	if resp.AuditCheckRepublishWarning != "" {
		want["audit_check_republish_warning"] = resp.AuditCheckRepublishWarning
	}
	if !maps.Equal(body, want) {
		t.Errorf("response = %s, want %v", w.Body, want)
	}
	return resp
}

const finalVouchRead = proofReread + 1

func checkHandCalls(t *testing.T, g *vouchProofGraph, stop int) {
	t.Helper()
	if stop < finalVouchRead {
		g.checkCalls(t, stop)
		return
	}
	const repo = "42 /repos/example/widget/"
	pr, ref := repo+"pulls/5943", repo+"git/ref/heads/"+g.trustedRef
	want := []string{pr, repo + "compare/" + compareKey(g.vouched, g.prior), repo + "compare/" + compareKey(g.prior, g.vouched),
		repo + "git/commits/" + g.vouched, ref, repo + "compare/" + compareKey(g.prior, g.firstTip), ref, pr}
	if !slices.Equal(g.calls, want) {
		t.Errorf("forge reads = %v, want %v", g.calls, want)
	}
}

func handLedgers(t *testing.T, s *Server, g *vouchProofGraph) []map[string]struct{} {
	t.Helper()
	closure, complete := s.vouchClosureLedger(t.Context(), g.run)
	reported, ok := s.buildReportedHeadLedger(t.Context(), g.run, "")
	if !complete || !ok {
		t.Fatal("incomplete ledgers")
	}
	return []map[string]struct{}{closure, reported}
}

func TestVouchHeadAdvance_HandBaseMerge(t *testing.T) {
	cases := append(vouchGraphCases(),
		vouchGraphCase{"after-fixup", vouchBaseProven, proofReread, func(g *vouchProofGraph) { g.firstTip, g.lastTip, g.base.ids = proofB, proofB, []string{proofA, proofB} }},
		vouchGraphCase{"mixed-case", vouchBaseProven, proofReread, func(g *vouchProofGraph) {
			g.prior, g.first.HeadSHA, g.last.HeadSHA = strings.ToUpper(g.prior), strings.ToUpper(g.vouched), strings.ToUpper(g.vouched)
		}},
		vouchGraphCase{"folded-parent", vouchBaseProven, proofReread, func(g *vouchProofGraph) { g.witness = nil }},
		vouchGraphCase{"transient-retry", vouchBaseProven, proofReread, func(g *vouchProofGraph) { g.base.status = 500 }},
	)
	for _, tc := range cases {
		if tc.want != vouchBaseProven {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			g := tc.graph()
			fixup := tc.name != "tip"
			g.audit.seq = 203290
			switch tc.name {
			case "folded-parent":
				fold := g.fold()
				fold["merge_sha"] = g.prior
				g.seed(t, lineageIntegrationCommitCategory, fold)
			case "after-fixup":
				g.witness["integration_commit_shas"] = []string{evidenceFold}
				g.seedProof(t)
				slice := g.slice()
				slice["merge_sha"] = evidenceFold
				g.seed(t, lineageIntegrationCommitCategory, slice)
			default:
				seedHandVouch(t, g, false)
			}
			if fixup {
				g.audit.seed(t, g.run.ID, "fixup_pushed", audit.ActorAgent, map[string]any{"head_sha": g.prior})
			}
			s := handVouchServer(t, g, nil)
			if tc.name == "transient-retry" {
				resp := postHandVouch(t, s, g, false, withVouchOperator)
				if !strings.Contains(resp.RecordedHeadAdvanceNote, "Retry only after a transient failure") {
					t.Error(resp.RecordedHeadAdvanceNote)
				}
				checkHandCalls(t, g, proofBaseRead)
				checkHandWalks(t, s, g, g.prior, true)
				g.base.status, g.calls = 0, nil
			}
			before := handLedgers(t, s, g)
			g.audit.seq = 203342
			resp := postHandVouch(t, s, g, true, withVouchOperator)
			if resp.AuditCheckRepublished || resp.AuditCheckRepublishWarning != "" {
				t.Errorf("publication without publisher: %+v", resp)
			}
			checkHandCalls(t, g, finalVouchRead)
			for i, got := range handLedgers(t, s, g) {
				before[i][g.vouched] = struct{}{}
				if !maps.Equal(before[i], got) {
					t.Errorf("ledger %d = %v, want only V added to %v", i, got, before[i])
				}
			}
			if tc.name == "tip" || tc.name == "after-fixup" {
				checkHandRebases(t, s, g, true, fixup)
			} else {
				checkHandWalks(t, s, g, g.vouched, fixup)
			}
		})
	}
	for _, name := range []string{"ordinary-fast-forward", "tracked-repo-case", "verified-intermediate", "parent-ledger-only"} {
		t.Run(name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			if name == "tracked-repo-case" {
				*g.run.PullRequestURL = "https://github.com/Example/Widget/pull/5943"
			}
			g.first = forge.PullRequest{HeadSHA: g.vouched}
			g.last = g.first
			g.commitStatus, g.refStatus, g.runs.failProbe = 500, 500, true
			g.ahead.ids = []string{proofV}
			if name == "verified-intermediate" {
				g.earlierVouch(proofA, true)
				g.ahead.ids = []string{proofA, proofV}
			}
			parent := name == "parent-ledger-only"
			if parent {
				g.witness["integration_commit_shas"] = []string{proofA, proofB, g.prior}
				g.ahead.ids = []string{proofA, proofB, proofV}
			} else {
				delete(g.runs.getRuns, g.child.ID)
			}
			seedHandVouch(t, g, !parent)
			s := handVouchServer(t, g, nil)
			var limits []int
			s.cfg.RunRepo = &handVouchRuns{g.runs, &limits}
			postHandVouch(t, s, g, true, withVouchOperator)
			const repo = "42 /repos/example/widget/"
			want := []string{repo + "pulls/5943", repo + "compare/" + compareKey(proofV, evidenceMerge), repo + "compare/" + compareKey(evidenceMerge, proofV), repo + "pulls/5943"}
			reads := 3*len(lineageLedgerCategories) + 2*len(fixupHeadWalkCategories) + 5
			if parent {
				reads += len(lineageChildLedgerCategories) + 1
			}
			if !slices.Equal(g.calls, want) || !slices.Equal(limits, []int{lineageChildRunsLimit}) || len(g.audit.reads) != reads {
				t.Errorf("closed ledger forge=%v child limits=%v audit=%v, want %d audit reads", g.calls, limits, g.audit.reads, reads)
			}
		})
	}
}

type handVouchRuns struct {
	*vouchEvidenceRuns
	limits *[]int
}

func (r *handVouchRuns) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	*r.limits = append(*r.limits, f.Limit)
	return r.vouchEvidenceRuns.ListRuns(ctx, f)
}

// The reason and last allowed request distinguish refusal from a broken
// fixture. In every case the declaration still lands but cannot move P.
func checkHandRefusal(t *testing.T, g *vouchProofGraph, decision vouchProofDecision, stop int, evidence vouchEvidenceRefusal) {
	t.Helper()
	s := handVouchServer(t, g, nil)
	var logs bytes.Buffer
	s.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	resp := postHandVouch(t, s, g, false, withVouchOperator)
	checkHandCalls(t, g, stop)
	var fields map[string]any
	if err := json.Unmarshal(logs.Bytes(), &fields); err != nil {
		t.Fatalf("proof log %s: %v", logs.String(), err)
	}
	if fields["decision"] != string(decision) {
		t.Errorf("decision = %v, want %s", fields["decision"], decision)
	}
	reason := vouchReasons[decision]
	if evidence != "" {
		reason = vouchEvidenceReasons[evidence]
		if fields["evidence_refusal"] != string(evidence) {
			t.Errorf("evidence refusal = %v, want %s", fields["evidence_refusal"], evidence)
		}
	}
	note := resp.RecordedHeadAdvanceNote
	for _, part := range strings.Split(reason, "%s") {
		if !strings.Contains(note, part) {
			t.Errorf("missing reason %q: %s", part, note)
		}
	}
	if !strings.Contains(note, "Hold dispatch") || strings.Contains(note, "SENTINEL") || resp.AuditCheckRepublished || resp.AuditCheckRepublishWarning != "" {
		t.Errorf("unsafe or wrong refusal for %s: %+v", decision, resp)
	}
	if stop >= proofCommitRead && !strings.Contains(note, proofA) {
		t.Errorf("lost first offender: %s", note)
	}
	if decision == vouchParentOffBase && !strings.Contains(note, proofB) {
		t.Errorf("missing foreign second parent %s: %s", proofB, note)
	}
	if decision == vouchForeignGap && !strings.Contains(note, proofX) {
		t.Errorf("lost foreign offender: %s", note)
	}
	g.audit.onRead = nil
	checkHandWalks(t, s, g, g.prior, true)
	if decision == vouchParentOffBase || decision == vouchForeignGap || evidence == vouchMissingBase || strings.HasSuffix(t.Name(), "/missing-parent-base") {
		checkHandRebases(t, s, g, false, true)
	}
}

func TestVouchHeadAdvance_HandBaseMergeRefusals(t *testing.T) {
	for _, tc := range vouchGraphCases() {
		if tc.want == vouchBaseProven {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			g := tc.graph()
			switch tc.name {
			case "wrong-request-number":
				// The HTTP caller takes the number from the tracked path.
				// Give only the opening witness a different number.
				*g.run.PullRequestURL = evidenceURL
				g.seed(t, "consolidated_pr_opened", map[string]any{"pull_request_url": "https://github.com/example/widget/pull/7"})
			case "evidence-width":
				g.seedProof(t)
				g.audit.seed(t, g.run.ID, "fixup_pushed", audit.ActorAgent, map[string]any{"head_sha": g.prior})
				checkHandRefusal(t, g, tc.want, tc.stop, "")
				return
			}
			seedHandVouch(t, g, true)
			switch tc.name {
			case "misleading-query", "misleading-fragment":
				checkHandRefusal(t, g, vouchPRMismatch, 0, "")
			case "wrong-request-number":
				checkHandRefusal(t, g, tc.want, tc.stop, vouchOpeningMismatch)
			case "evidence-refused":
				checkHandRefusal(t, g, tc.want, tc.stop, vouchMissingBase)
			default:
				checkHandRefusal(t, g, tc.want, tc.stop, "")
			}
		})
	}
	for _, tc := range vouchRangeCases() {
		for _, base := range []bool{false, true} {
			prefix := "ahead-"
			if base {
				prefix = "base-"
			}
			t.Run(prefix+tc.name, func(t *testing.T) {
				g := newVouchProofGraph(40)
				stop := proofAheadRead
				if base {
					tc.change(&g.base)
					stop = proofBaseRead
				} else {
					tc.change(&g.ahead)
				}
				if tc.name == "below-cap" {
					if !base {
						g.base.ids = append(slices.Clone(g.ahead.ids[:246]), g.base.ids...)
					}
					seedHandVouch(t, g, true)
					postHandVouch(t, handVouchServer(t, g, nil), g, true, withVouchOperator)
					checkHandCalls(t, g, finalVouchRead)
					return
				}
				seedHandVouch(t, g, true)
				checkHandRefusal(t, g, tc.want, stop, "")
			})
		}
	}
	t.Run("malformed-ahead", func(t *testing.T) {
		g := newVouchProofGraph(40)
		g.ahead.ids = []string{"", proofX, proofV}
		seedHandVouch(t, g, true)
		checkHandRefusal(t, g, vouchRangeInvalid, proofAheadRead, "")
	})
	testHandEvidenceRefusals(t)
	testHandEvidenceRows(t)
	testHandPRRefusals(t)
}

func testHandEvidenceRefusals(t *testing.T) {
	t.Helper()
	for _, name := range []string{"standalone", "no-children", "child-with-children", "child-list-error", "child-only", "adopted-no-proof",
		"held-resume-no-proof", "opening-only", "mixed-origins", "plain-slice-only", "rebase-only", "conflict-only", "missing-all"} {
		t.Run(name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			why, _ := vouchUnsupportedHistory(t, g.vouchEvidenceFixture, name)
			checkHandRefusal(t, g, vouchEvidenceRefused, proofCommitRead, why)
		})
	}
	for _, tc := range []struct {
		name string
		want vouchEvidenceRefusal
	}{
		{"missing-parent-base", vouchBadIntegration}, {"evidence-conflict", vouchConflictingBase},
		{"earlier-target-resume", vouchRebaseMismatch}, {"untrusted-actor", vouchBadActor},
		{"partial-fold", vouchBadIntegration}, {"wrong-opening", vouchOpeningMismatch},
		{"tracked-repo-case", vouchInvalidPR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			wave := g.wave()
			switch tc.name {
			case "missing-parent-base":
				delete(g.witness, "base_sha")
			case "evidence-conflict":
				wave["base_ref"] = "release/X"
				g.seed(t, lineageIntegrationLedgerCategory, wave)
			case "earlier-target-resume":
				row := g.rebase()
				row["base_ref"] = "earlier"
				g.seed(t, CategoryBranchRebased, row)
			case "untrusted-actor":
				g.audit.seed(t, g.run.ID, lineageIntegrationLedgerCategory, audit.ActorAgent, wave)
			case "partial-fold":
				row := g.fold()
				delete(row, "base_sha")
				g.seed(t, lineageIntegrationCommitCategory, row)
			case "wrong-opening":
				g.seed(t, "consolidated_pr_opened", map[string]any{"pull_request_url": "https://github.com/other/widget/pull/5943"})
			case "tracked-repo-case":
				*g.run.PullRequestURL = "https://github.com/Example/Widget/pull/5943"
			}
			seedHandVouch(t, g, true)
			checkHandRefusal(t, g, vouchEvidenceRefused, proofCommitRead, tc.want)
		})
	}
	for _, category := range []string{lineageIntegrationLedgerCategory, lineageIntegrationCommitCategory, "pull_request_opened", "consolidated_pr_opened", CategoryBranchRebased} {
		t.Run("read-error/"+category, func(t *testing.T) {
			g := newVouchProofGraph(40)
			seedHandVouch(t, g, true)
			g.audit.onRead = func(id uuid.UUID, cat string, rows []*audit.Entry) ([]*audit.Entry, error) {
				if id == g.run.ID && cat == category && len(g.calls) == proofCommitRead {
					return rows, errors.New("SENTINEL evidence")
				}
				return rows, nil
			}
			checkHandRefusal(t, g, vouchEvidenceRefused, proofCommitRead, vouchEvidenceRead)
		})
	}
}

// Corrupt only the resolver's read, after both seed walks and the closure
// ledger succeeded. Every veto has a healthy wave and reachable forge.
func testHandEvidenceRows(t *testing.T) {
	t.Helper()
	for _, category := range []string{lineageIntegrationLedgerCategory, lineageIntegrationCommitCategory, "consolidated_pr_opened", "pull_request_opened", CategoryBranchRebased} {
		for _, fault := range []string{"missing-run", "wrong-run", "wrong-category", "nil-entry", "zero-sequence", "malformed-json", "null-payload", "missing-actor", "user-actor", "agent-actor"} {
			if strings.HasSuffix(fault, "-actor") && (category == "pull_request_opened" || category == CategoryBranchRebased && fault == "user-actor") {
				continue
			}
			t.Run("rows/"+category+"/"+fault, func(t *testing.T) {
				g := newVouchProofGraph(40)
				seedHandVouch(t, g, true)
				payload := map[string]map[string]any{
					lineageIntegrationLedgerCategory: g.wave(), lineageIntegrationCommitCategory: g.slice(),
					CategoryBranchRebased: g.rebase(), "consolidated_pr_opened": {"pull_request_url": evidenceURL}, "pull_request_opened": {"head_sha": proofV},
				}[category]
				raw, _ := json.Marshal(payload)
				actor := audit.ActorSystem
				bad := &audit.Entry{Category: category, RunID: &g.run.ID, Sequence: 42, Payload: raw, ActorKind: &actor}
				want := vouchBadEntry
				switch fault {
				case "missing-run":
					bad.RunID = nil
				case "wrong-run":
					bad.RunID = &g.child.ID
				case "wrong-category":
					bad.Category = "other"
				case "nil-entry":
					bad = nil
				case "zero-sequence":
					bad.Sequence = 0
				case "malformed-json":
					bad.Payload, want = json.RawMessage("{"), vouchBadPayload
				case "null-payload":
					bad.Payload, want = json.RawMessage("null"), vouchBadPayload
				case "missing-actor":
					bad.ActorKind, want = nil, vouchBadActor
				case "user-actor":
					actor, want = audit.ActorUser, vouchBadActor
				case "agent-actor":
					actor, want = audit.ActorAgent, vouchBadActor
				}
				g.audit.onRead = func(id uuid.UUID, cat string, rows []*audit.Entry) ([]*audit.Entry, error) {
					if id == g.run.ID && cat == category && len(g.calls) == proofCommitRead {
						return append(rows, bad), nil
					}
					return rows, nil
				}
				checkHandRefusal(t, g, vouchEvidenceRefused, proofCommitRead, want)
			})
		}
	}
	for kind, fields := range map[string][]string{
		"wave":    {"consolidated_branch", "integration_commit_shas", "child_run_ids", "slice_count", "base_ref", "base_sha"},
		"slice":   {"consolidated_branch", "merge_sha", "slice_index", "child_run_id"},
		"fold":    {"consolidated_branch", "merge_sha", "kind", "base_ref", "base_sha"},
		"opening": {"pull_request_url"}, "rebase": {"run_id", "pr_number", "branch", "base_ref"},
	} {
		for _, key := range fields {
			for label, value := range map[string]any{"absent": nil, "null": json.RawMessage("null"), "empty": "", "wrong-type": true} {
				t.Run(kind+"/"+key+"/"+label, func(t *testing.T) {
					g := newVouchProofGraph(40)
					category, p, want := lineageIntegrationCommitCategory, g.slice(), vouchBadIntegration
					switch kind {
					case "wave":
						category, p = lineageIntegrationLedgerCategory, g.wave()
					case "fold":
						p = g.fold()
					case "opening":
						category, p, want = "consolidated_pr_opened", map[string]any{}, vouchOpeningMismatch
					case "rebase":
						category, p, want = CategoryBranchRebased, g.rebase(), vouchRebaseMismatch
					}
					if key == "base_ref" && kind != "rebase" {
						want = vouchBadBaseRef
					}
					if value == nil {
						delete(p, key)
					} else {
						p[key] = value
					}
					g.seed(t, category, p)
					seedHandVouch(t, g, true)
					checkHandRefusal(t, g, vouchEvidenceRefused, proofCommitRead, want)
				})
			}
		}
	}
	for name, ref := range map[string]string{
		"blank": "", "whitespace": " release/x", "unsafe-component": "release/.bad", "too-long": strings.Repeat("a", maxPersistBranchBytes+1),
		"object-id": evidenceTip, "HEAD": "HEAD", "refs-prefix": "refs/heads/release/x", "remote-prefix": "remotes/upstream/x", "origin-prefix": "origin/release/x", "self-target": "",
	} {
		t.Run("invalid-ref/"+name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			if name == "self-target" {
				ref = g.head
			}
			g.witness["base_ref"], g.first.BaseRef, g.last.BaseRef = ref, ref, ref
			seedHandVouch(t, g, true)
			checkHandRefusal(t, g, vouchEvidenceRefused, proofCommitRead, vouchBadBaseRef)
		})
	}
}

func shortHandDeadline(t *testing.T) {
	t.Helper()
	old := vouchHeadAdvanceProbeTimeout
	vouchHeadAdvanceProbeTimeout = timescale.D(100 * time.Millisecond)
	t.Cleanup(func() { vouchHeadAdvanceProbeTimeout = old })
}

func expireHandRead(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(timescale.D(2 * time.Second)):
		t.Fatal("read outlived its bound")
	}
}

func testHandPRRefusals(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		change func(*forge.PullRequest)
	}{
		{"final-fork", func(pr *forge.PullRequest) { pr.HeadRepoFullName = "fork/widget" }},
		{"final-unknown-repo", func(pr *forge.PullRequest) { pr.HeadRepoFullName = "" }},
		{"final-head-ref", func(pr *forge.PullRequest) { pr.HeadRef = "other" }},
		{"final-empty-head-ref", func(pr *forge.PullRequest) { pr.HeadRef = "" }},
		{"retargeted-pr", func(pr *forge.PullRequest) { pr.BaseRef = "attacker" }},
		{"final-empty-base", func(pr *forge.PullRequest) { pr.BaseRef = "" }},
		{"final-case-repo", func(pr *forge.PullRequest) { pr.HeadRepoFullName = strings.ToUpper(pr.HeadRepoFullName) }},
		{"final-case-head", func(pr *forge.PullRequest) { pr.HeadRef = strings.ToUpper(pr.HeadRef) }},
		{"final-case-base", func(pr *forge.PullRequest) { pr.BaseRef = strings.ToUpper(pr.BaseRef) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			tc.change(&g.last)
			seedHandVouch(t, g, true)
			checkHandRefusal(t, g, vouchPRMismatch, finalVouchRead, "")
		})
	}
	for _, tc := range []struct {
		name string
		want vouchProofDecision
		stop int
	}{
		{"first-empty-head", vouchLiveFailed, 1}, {"first-no-node", vouchLiveFailed, 1}, {"padded-first-head", vouchLiveInvalid, 1},
		{"first-head-mismatch", vouchNotLive, 1}, {"final-empty-head", vouchRereadFailed, finalVouchRead},
		{"final-no-node", vouchRereadFailed, finalVouchRead}, {"padded-final-head", vouchLiveInvalid, finalVouchRead},
		{"padded-live-id", vouchLiveInvalid, 1}, {"head-moved", vouchHeadMoved, finalVouchRead},
		{"pr-reread-error", vouchRereadFailed, finalVouchRead}, {"expired-at-stamp", vouchDeadline, finalVouchRead},
		{"wrong-width-prior", vouchPriorInvalid, 0}, {"ordinary-gap", vouchWrongParents, proofCommitRead},
		{"tracked-repo-mismatch", vouchPRMismatch, 0}, {"malformed-tracked-url", vouchPRMismatch, 0}, {"nonpositive-number", vouchPRMismatch, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			switch tc.name {
			case "first-empty-head":
				g.first.HeadSHA = ""
			case "final-empty-head":
				g.last.HeadSHA = ""
			case "first-head-mismatch":
				g.first.HeadSHA = proofX
			case "padded-first-head", "padded-live-id":
				g.first.HeadSHA = " " + proofV + " "
			case "padded-final-head":
				g.last.HeadSHA = " " + proofV + " "
			case "head-moved":
				g.last.HeadSHA = proofX
			case "wrong-width-prior":
				g.prior = strings.Repeat("a", 64)
			case "ordinary-gap":
				g.parents = []string{proofA}
			case "tracked-repo-mismatch":
				*g.run.PullRequestURL = "https://github.com/other/widget/pull/5943"
			case "malformed-tracked-url":
				*g.run.PullRequestURL = "/example/widget/pull/5943"
			case "nonpositive-number":
				*g.run.PullRequestURL = "https://github.com/example/widget/pull/0"
			case "expired-at-stamp":
				shortHandDeadline(t)
			}
			g.onRequest = func(w http.ResponseWriter, r *http.Request, n int) bool {
				if n == tc.stop {
					switch tc.name {
					case "first-no-node", "final-no-node":
						graphJSON(w, 200, map[string]any{"head": map[string]string{"sha": proofV}})
						return true
					case "pr-reread-error":
						http.Error(w, "SENTINEL reread", 500)
						return true
					case "expired-at-stamp":
						expireHandRead(t, r.Context())
					}
				}
				return false
			}
			seedHandVouch(t, g, true)
			checkHandRefusal(t, g, tc.want, tc.stop, "")
		})
	}
	t.Run("nil-pr", func(t *testing.T) {
		if got, err := vouchPRResult(nil, nil); got != nil || err == nil || err.Error() != "read live pull request head failed" {
			t.Errorf("nil PR returned %v, %v", got, err)
		}
	})
	t.Run("pr-with-error", func(t *testing.T) {
		if got, err := vouchPRResult(&forge.PullRequest{HeadSHA: proofV}, errors.New("SENTINEL")); got != nil || err == nil || err.Error() != "read live pull request head failed" {
			t.Errorf("partial PR returned %v, %v", got, err)
		}
	})
	t.Run("ordinary-expired-at-stamp", func(t *testing.T) {
		shortHandDeadline(t)
		g := newVouchProofGraph(40)
		g.ahead.ids = []string{proofV}
		seedHandVouch(t, g, true)
		g.onRequest = func(_ http.ResponseWriter, r *http.Request, n int) bool {
			if n == 4 {
				expireHandRead(t, r.Context())
			}
			return false
		}
		s := handVouchServer(t, g, nil)
		resp := postHandVouch(t, s, g, false, withVouchOperator)
		if !strings.Contains(resp.RecordedHeadAdvanceNote, "deadline expired") || len(g.calls) != 4 || g.calls[3] != g.calls[0] {
			t.Errorf("late final read: %+v %v", resp, g.calls)
		}
		checkHandWalks(t, s, g, g.prior, true)
	})
	t.Run("cancelled-probe", func(t *testing.T) {
		g := newVouchProofGraph(40)
		seedHandVouch(t, g, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		g.onRequest = func(_ http.ResponseWriter, _ *http.Request, n int) bool {
			if n == finalVouchRead {
				cancel()
			}
			return false
		}
		adv := handVouchServer(t, g, nil).probeVouchHeadAdvance(ctx, g.run, proofV)
		checkHandCalls(t, g, finalVouchRead)
		if adv.Verified || adv.proof.Decision != vouchProofCancelled || adv.proof.LastPR.HeadSHA != proofV || !strings.Contains(adv.Note, "cancelled") {
			t.Errorf("cancelled proof = %+v", adv)
		}
	})
	t.Run("append-error", func(t *testing.T) {
		g := newVouchProofGraph(40)
		seedHandVouch(t, g, true)
		g.audit.appendErr = errors.New("append failed")
		creator := &vouchCheckCreator{}
		s := handVouchServer(t, g, creator)
		w := postVouchCommit(t, s, g.run.ID, vouchCommitRequest{SHA: proofV, Reason: vouchProbeReason}, withVouchOperator)
		checkHandCalls(t, g, finalVouchRead)
		if w.Code != 500 || len(g.audit.snapshot(g.run.ID, CategoryOperatorCommitVouched)) != 0 || len(vouchCreatorCalls(creator)) != 0 {
			t.Errorf("failed append status=%d posts=%v", w.Code, vouchCreatorCalls(creator))
		}
	})
}

// Compare the parsed post-append event with the proof formatter contract.
// A partial proof must keep all earlier observations without logging text.
func TestVouchHeadAdvance_HandBaseMergeLogs(t *testing.T) {
	for _, name := range []string{"closure-audit-error", "closure-children-error"} {
		t.Run(name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			seedHandVouch(t, g, true)
			err := errors.New("SENTINEL " + name)
			if name == "closure-audit-error" {
				g.audit.onRead = func(_ uuid.UUID, cat string, rows []*audit.Entry) ([]*audit.Entry, error) {
					if cat == lineageIntegrationLedgerCategory {
						return rows, err
					}
					return rows, nil
				}
			} else {
				g.runs.listRunsErr = err
			}
			s := handVouchServer(t, g, nil)
			var logs bytes.Buffer
			s.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			resp := postHandVouch(t, s, g, false, withVouchOperator)
			g.checkCalls(t, proofAheadRead)
			if strings.Contains(logs.String()+resp.RecordedHeadAdvanceNote, "SENTINEL") || !strings.Contains(logs.String(), `"decision":"ledger_incomplete"`) {
				t.Errorf("unsafe or missing ledger refusal: %s", logs.String())
			}
		})
	}
	for _, tc := range []struct {
		name string
		want vouchProofDecision
	}{
		{"success", vouchVerified}, {"partial-read", vouchCompareFailed}, {"uncertain-evidence", vouchEvidenceRefused},
		{"first-mismatch", vouchPRMismatch}, {"foreign-gap", vouchForeignGap}, {"changed-tip", vouchTipMoved},
		{"last-mismatch", vouchPRMismatch}, {"ordinary-failure", vouchNotFastForward}, {"disagreement", vouchWalksDisagree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newVouchProofGraph(40)
			seedHandVouch(t, g, true)
			fingerprint := func(value string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))[:16] }
			repo, head, base := fingerprint(g.run.Repo), fingerprint(g.head), fingerprint(evidenceBase)
			const absent = "(absent)"
			want := map[string]any{
				"run_id": g.run.ID.String(), "pr_number": 5943, "recorded_head_advanced": tc.want == vouchVerified,
				"proof_mode": "base_merge", "decision": tc.want, "base_decision": tc.want, "evidence_source": "slices_integrated", "evidence_refusal": absent,
				"evidence_count": 1, "evidence_seq_min": 1, "evidence_seq_max": 1, "prior_head_sha": g.prior, "vouched_sha": proofV,
				"fixup_head_sha": g.prior, "acceptance_head_sha": g.prior, "first_live_sha": proofV, "last_live_sha": absent,
				"parent_count": 2, "first_parent_sha": g.prior, "second_parent_sha": proofB, "first_base_tip_sha": proofT, "last_base_tip_sha": absent,
				"behind_count": 0, "ahead_count": 3, "base_count": 3, "gap_count": 2, "first_gap_sha": proofA, "remaining_gap_sha": absent,
				"expected_repo": repo, "expected_head_ref": head, "expected_base_ref": base,
				"first_repo": repo, "first_head_ref": head, "first_base_ref": base,
				"last_repo": absent, "last_head_ref": absent, "last_base_ref": absent,
			}
			switch tc.name {
			case "success", "last-mismatch":
				want["base_decision"], want["last_live_sha"], want["last_base_tip_sha"] = vouchBaseProven, proofV, proofT
				want["last_repo"], want["last_head_ref"], want["last_base_ref"] = repo, head, base
				if tc.name == "last-mismatch" {
					g.last.HeadRef = "ghp_SENTINEL_private"
					want["last_head_ref"] = fingerprint(g.last.HeadRef)
				}
			case "partial-read":
				g.onRequest = func(w http.ResponseWriter, _ *http.Request, n int) bool {
					if n == proofBaseRead {
						http.Error(w, "SENTINEL read failure", 500)
						return true
					}
					return false
				}
				want["base_count"] = 0
			case "uncertain-evidence":
				wave := g.wave()
				wave["base_ref"] = "SENTINEL"
				g.seed(t, lineageIntegrationLedgerCategory, wave)
				want["evidence_refusal"], want["expected_base_ref"], want["first_base_tip_sha"], want["base_count"] = vouchConflictingBase, absent, absent, 0
			case "first-mismatch":
				g.first.BaseRef = "SENTINEL\nraw"
				want["first_base_ref"], want["first_base_tip_sha"], want["base_count"] = "(invalid)", absent, 0
			case "foreign-gap":
				g.ahead.ids = []string{proofA, proofX, proofB, proofV}
				want["remaining_gap_sha"], want["gap_count"], want["ahead_count"] = proofX, 3, 4
			case "changed-tip":
				g.lastTip = proofX
				want["last_base_tip_sha"] = proofX
			case "ordinary-failure", "disagreement":
				want["proof_mode"] = "ledger"
				for _, key := range []string{"base_decision", "evidence_source", "first_parent_sha", "second_parent_sha", "first_base_tip_sha", "first_gap_sha", "expected_base_ref", "expected_head_ref"} {
					want[key] = absent
				}
				for _, key := range []string{"parent_count", "evidence_count", "evidence_seq_min", "evidence_seq_max", "ahead_count", "base_count", "gap_count"} {
					want[key] = 0
				}
				if tc.name == "ordinary-failure" {
					g.behind.ids = []string{proofX}
					want["behind_count"] = 1
				} else {
					g.seed(t, lineageIntegrationCommitCategory, g.fold())
					want["acceptance_head_sha"] = evidenceFold
					for _, key := range []string{"prior_head_sha", "first_live_sha", "first_repo", "first_head_ref", "first_base_ref"} {
						want[key] = absent
					}
				}
			}
			s := handVouchServer(t, g, nil)
			var buf bytes.Buffer
			s.cfg.Logger = slog.New(slog.NewJSONHandler(&buf, nil))
			s.cfg.AuditRepo = handPublishAudit{g.audit, func(context.Context) {
				if buf.Len() != 0 {
					t.Errorf("logged before durable append: %s", buf.String())
				}
			}}
			resp := postHandVouch(t, s, g, tc.want == vouchVerified, withVouchOperator)
			var got map[string]json.RawMessage
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want)+3 {
				t.Errorf("unexpected proof fields: %s", buf.String())
			}
			for k, v := range want {
				raw, _ := json.Marshal(v)
				if !bytes.Equal(raw, got[k]) {
					t.Errorf("%s = %s, want %s", k, got[k], raw)
				}
			}
			for _, secret := range []string{"SENTINEL", vouchProbeReason, g.head, g.run.Repo, evidenceBase, evidenceURL, "Neither the fix-up"} {
				if strings.Contains(buf.String(), secret) {
					t.Errorf("unfiltered proof field %q in %s", secret, buf.String())
				}
			}
			if strings.Contains(resp.RecordedHeadAdvanceNote, "SENTINEL") {
				t.Errorf("raw note %s", resp.RecordedHeadAdvanceNote)
			}
		})
	}
}
