package server

// Tests for the intake-groom hook (#2239 / E54.7).
//
// The organising claim under test is NOT "the hook produces good signals" —
// that is the pure package's job (backend/internal/intakegroom). It is that
// the hook CANNOT HURT THE FILING: every enumerated failure mode returns HTTP
// 201, still creates the issue, and reports a typed degrade reason. There is
// one test per branch, and each asserts observable behaviour rather than an
// internal state.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	forgegithub "github.com/kuhlman-labs/fishhawk/backend/internal/forge/github"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/intakegroom"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcpserver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/userreport"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
	workmgmtgithub "github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt/github"
)

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

const igCharterPath = "docs/charter.md"
const igCommit = "0123456789abcdef0123456789abcdef01234567"
const igBranch = "main"

// igCharterDoc is a charter carrying the shipped §4 rubric table shape. It
// declares S2, S4 and U4 so every structural rule has a citable id.
const igCharterDoc = `# Charter

## 4. Rubric

| id | line |
| --- | --- |
| **V1** | Does it move the current phase's goal? |
| **S2** | Is the item distinct from what is already tracked? |
| **S4** | Does the item carry the structure a reviewer needs? |
| **U4** | Does anything depend on this item landing? |
`

// igCharterNoRubric resolves fine but carries no parsable rubric rows — the
// bad state seeded BY CONSTRUCTION, not by calling the control under test.
const igCharterNoRubric = "# Charter\n\nProse only. No rubric table here.\n"

// igFetcher serves one charter document at any ref.
//
// It is mutex-guarded because the charter read now runs CONCURRENTLY with the
// candidate scan (#2827), so a test that inspects fetches races the hook
// otherwise. `go test -race` is what would fail if this were dropped.
type igFetcher struct {
	mu sync.Mutex

	content string
	missing bool
	// err, when set, is returned verbatim — the seam-observed-a-deadline case
	// wraps context.DeadlineExceeded through it.
	err error
	// delay, when > 0, holds a SUCCEEDING fetch for that long, cooperatively:
	// it selects on ctx.Done() so it can never outlive the hook's budget. It
	// is what lets a test give the charter read a known, nontrivial cost to
	// race the scan against.
	delay time.Duration
	// panicOnFetch makes FetchFile panic — the charter GOROUTINE's panic case,
	// which the hook's own frame cannot recover (Go spec, "Handling panics").
	panicOnFetch bool

	// calls counts FetchFile invocations. It is the timing-INSENSITIVE
	// counterfactual for the concurrency: under the old sequential shape a
	// scan that exhausted the budget meant this stayed at 0, because the
	// charter read was never dialed at all.
	calls int
}

func (f *igFetcher) FetchFile(ctx context.Context, _ forge.CredentialScope, _ forge.RepoRef, p, _ string) (*forge.FileContent, error) {
	f.mu.Lock()
	f.calls++
	content, missing, err := f.content, f.missing, f.err
	delay, panicOnFetch := f.delay, f.panicOnFetch
	f.mu.Unlock()

	if panicOnFetch {
		panic("intake charter resolver exploded")
	}
	if err != nil {
		return nil, err
	}
	if missing {
		return nil, forge.ErrNotFound
	}
	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	return &forge.FileContent{Path: p, Content: []byte(content), SHA: "blob"}, nil
}

// fetchCalls reports how many times the charter document was actually read.
func (f *igFetcher) fetchCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type igCommits struct{}

func (igCommits) GetBranchSHA(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, _ string) (string, bool, error) {
	return igCommit, true, nil
}

// igCharterConfig returns the document seams wired against content.
func igCharterConfig(content string, missing bool) Config {
	return igCharterConfigWith(&igFetcher{content: content, missing: missing})
}

// igCharterConfigWith returns the document seams wired against f, so a test
// that needs to observe or delay the charter read keeps a handle on it.
func igCharterConfigWith(f *igFetcher) Config {
	return Config{
		DocumentResolver: &repodoc.Resolver{Fetcher: f, Commits: igCommits{}},
		DocumentBaseRef: func(context.Context, forge.RepoRef) (string, error) {
			return igBranch, nil
		},
	}
}

// igLogSink captures the WARN records logIntakeDegrade emits.
//
// Binding approval condition L4 requires the degraded filing to LOG its
// reason, not merely to report it on the 201. Asserting the 201 alone left
// that half of L4 unproven: a Server built by New() always has a non-nil
// Logger (New defaults it to slog.Default()), so the WARN records were being
// written to the process default handler and simply never looked at — a
// regression that stopped emitting them would have reddened nothing.
//
// So every degradation test now routes the server's logger here and asserts
// the exact reason was logged.
type igLogSink struct {
	mu      sync.Mutex
	records []igLogRecord
}

// igLogRecord is one captured record, flattened to the fields the degrade
// funnel writes.
type igLogRecord struct {
	level  slog.Level
	msg    string
	reason string
	detail string
	repo   string
}

func (h *igLogSink) Enabled(context.Context, slog.Level) bool { return true }

func (h *igLogSink) Handle(_ context.Context, r slog.Record) error {
	rec := igLogRecord{level: r.Level, msg: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "degrade_reason":
			rec.reason = a.Value.String()
		case "detail":
			rec.detail = a.Value.String()
		case "repo":
			rec.repo = a.Value.String()
		}
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	return nil
}

func (h *igLogSink) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *igLogSink) WithGroup(string) slog.Handler      { return h }

func (h *igLogSink) snapshot() []igLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]igLogRecord(nil), h.records...)
}

// igCaptureDegrades routes cfg's logger into a fresh sink and returns it.
func igCaptureDegrades(cfg *Config) *igLogSink {
	sink := &igLogSink{}
	cfg.Logger = slog.New(sink)
	return sink
}

// igAssertDegradeLogged asserts the degradation funnel WARN-logged exactly
// want, with a non-empty detail and the repo named.
func igAssertDegradeLogged(t *testing.T, sink *igLogSink, want intakegroom.DegradeReason) {
	t.Helper()
	const wantMsg = "intake groom degraded; work item filed without signals"
	for _, rec := range sink.snapshot() {
		if rec.msg != wantMsg || rec.reason != string(want) {
			continue
		}
		if rec.level != slog.LevelWarn {
			t.Errorf("degradation logged at %s, want WARN — a swallowed failure must be visible", rec.level)
		}
		if rec.detail == "" {
			t.Errorf("degradation %q logged with an empty detail; the operator needs the cause, not just the class", want)
		}
		if rec.repo != "kuhlman-labs/fishhawk" {
			t.Errorf("degradation logged repo = %q, want the target repo", rec.repo)
		}
		return
	}
	t.Errorf("no WARN record logged for degrade_reason %q (L4 requires the reason to be logged, not only reported on the 201); captured = %+v",
		want, sink.snapshot())
}

// igInstallCharterConventions points the process-wide conventions loader at a
// charter declaration.
func igInstallCharterConventions(t *testing.T) {
	t.Helper()
	conv := workmgmt.Default()
	conv.Charter = &workmgmt.Charter{Path: igCharterPath}
	installConventions(t, conv, nil)
}

// igReadProvider is a fakeWorkProvider that ALSO implements
// workmgmt.WorkItemReader, plus the never-dialed destructive seams the
// nothing-was-acted-on assertion reads after the call returns.
type igReadProvider struct {
	fakeWorkProvider

	mu sync.Mutex

	items     []workmgmt.WorkItemRecord
	truncated bool
	listErr   error
	// panicOnList makes ListWorkItems panic — the CANDIDATE GOROUTINE's panic
	// case. Since #2827 the hook runs its two reads on goroutines of its own,
	// so this panic is NOT recoverable by the hook's own frame (Go spec,
	// "Handling panics"): what catches it is the candidate goroutine's own
	// deferred recover. Delete that recover and
	// TestIntakeHook_PanickingReaderStillFiles crashes the test binary rather
	// than merely failing — which is the honest RED to record.
	panicOnList bool
	// wedge, when > 0, makes ListWorkItems block until the CONTEXT is done or
	// wedge elapses, whichever comes first, then return ctx.Err(). It is
	// deliberately cancellation-COOPERATIVE: see the L1 note on
	// TestIntakeHook_WedgedReaderDegradesWithinBudget.
	wedge time.Duration
	// delay, when > 0, makes a SUCCEEDING ListWorkItems take at least that
	// long before returning its window. It exists so the healthy-path latency
	// test has a nontrivial, known floor to hold the reported DurationMS
	// against — see TestIntakeHook_MeasuredAddedLatencyWithinBudget. It stays
	// cancellation-cooperative so it can never outlive the hook's budget.
	delay time.Duration

	gotRequest workmgmt.ListWorkItemsRequest
	listCalls  int

	// Never-dialed destructive seams. Nothing in the intake path may touch
	// them; the assertion READS them after the call returns, because a
	// control that fired and rolled back would return a byte-identical
	// response.
	transitionCalls int
	mutationCalls   int
	mutationKinds   []workmgmt.GroomingMutationKind
}

func (p *igReadProvider) ReadWorkItem(context.Context, workmgmt.ReadWorkItemRequest) (*workmgmt.WorkItemRecord, error) {
	return nil, errors.New("not used by the intake hook")
}

func (p *igReadProvider) ListWorkItems(ctx context.Context, req workmgmt.ListWorkItemsRequest) (*workmgmt.WorkItemPage, error) {
	p.mu.Lock()
	p.listCalls++
	p.gotRequest = req
	panicOnList, wedge, listErr := p.panicOnList, p.wedge, p.listErr
	delay := p.delay
	items, truncated := p.items, p.truncated
	p.mu.Unlock()

	if panicOnList {
		panic("intake reader exploded")
	}
	if wedge > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wedge):
			// The wedge outlasted the hook's deadline. Reaching here means the
			// deadline never fired, which is exactly the counterfactual RED.
			return nil, errors.New("wedge elapsed without the hook's deadline firing")
		}
	}
	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	if listErr != nil {
		return nil, listErr
	}
	return &workmgmt.WorkItemPage{Items: items, Truncated: truncated}, nil
}

// Transition and ApplyGroomingMutation are the two PRODUCTION capability seams
// every tracker mutation in this codebase is dispatched through, implemented
// here with their real signatures.
//
// They are the real interfaces on purpose. An earlier shape declared four
// argument-less stub methods (Transition/Close/MutateLabels/ApplyGrooming)
// that deliberately implemented NO capability — which made the
// nothing-was-acted-on assertion vacuous: a counter no production code path
// could ever reach stays at zero whether or not a mutation happened, so the
// assertion could not observe the thing it claimed to rule out. Satisfying the
// real interfaces means this fake IS resolvable as a mutator: workmgmt's own
// chokepoints (Get + a Transitioner type-assert, and MutatorFor) hand a caller
// THESE methods, so a filing path that ever dispatched a transition, a close,
// a relabel or any other grooming mutation would land here and increment.
// TestIntakeHook_MutationSeamsAreObservable proves that reachability rather
// than assuming it.
//
// close and relabel are not separate seams: workmgmt models them as KINDS of
// grooming mutation (GroomingKindCloseDuplicate, GroomingKindCloseNotPlanned,
// GroomingKindLabelSet), so they are recorded per-kind in mutationKinds and
// asserted individually.
//
// Both return an error rather than a success: nothing in the intake path is
// entitled to call them, so an accidental dispatch fails loudly at the call
// site as well as being counted here.
var (
	_ workmgmt.Transitioner    = (*igReadProvider)(nil)
	_ workmgmt.GroomingMutator = (*igReadProvider)(nil)
)

func (p *igReadProvider) Transition(context.Context, workmgmt.TransitionRequest) (*workmgmt.TransitionResult, error) {
	p.mu.Lock()
	p.transitionCalls++
	p.mu.Unlock()
	return nil, errors.New("igReadProvider: Transition must never be dialed by the intake path")
}

func (p *igReadProvider) ApplyGroomingMutation(_ context.Context, req workmgmt.GroomingMutationRequest) (*workmgmt.GroomingMutationResult, error) {
	p.mu.Lock()
	p.mutationCalls++
	p.mutationKinds = append(p.mutationKinds, req.Kind)
	p.mu.Unlock()
	return nil, errors.New("igReadProvider: ApplyGroomingMutation must never be dialed by the intake path")
}

// mutationCountFor reports how many mutations of kind were dispatched.
func (p *igReadProvider) mutationCountFor(kind workmgmt.GroomingMutationKind) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, k := range p.mutationKinds {
		if k == kind {
			n++
		}
	}
	return n
}

// igRegisterReadProvider registers p under the default provider id.
func igRegisterReadProvider(t *testing.T, p *igReadProvider) {
	t.Helper()
	p.name = workmgmt.Default().Provider
	workmgmt.Register(p)
}

// igHealthyProvider is a reader whose window contains an obvious duplicate of
// the filing the tests below make, plus an epic candidate.
func igHealthyProvider(t *testing.T) *igReadProvider {
	t.Helper()
	p := &igReadProvider{
		items: []workmgmt.WorkItemRecord{
			{Number: 1234, Title: "[E22.4] Add the widget endpoint", URL: "https://example.test/1234", Labels: []string{"type:chore", "area:backend"}},
			{Number: 22, Title: "[E22] Widget platform", URL: "https://example.test/22", Labels: []string{"epic", "area:backend"}},
			{Number: 9, Title: "Something entirely unrelated about invoices", URL: "https://example.test/9"},
		},
	}
	igRegisterReadProvider(t, p)
	return p
}

// ---------------------------------------------------------------------------
// Happy path (cross-boundary end-to-end)
// ---------------------------------------------------------------------------

// TestFileWorkItem_IntakeSignalsEndToEnd is the CROSS-BOUNDARY test: one
// request drives the real handler -> shared filing core -> the intake hook ->
// the reader seam and the repodoc charter seam -> the rendered body the
// provider receives -> the 201 payload -> the MCP decoding path.
//
// Binding approval condition L3 is satisfied inside this test: the handler's
// ACTUAL response bytes are fed through mcpserver's decoding shape, rather
// than a second, independently-maintained fixture that could drift from the
// handler's serialization while both stayed individually valid.
func TestFileWorkItem_IntakeSignalsEndToEnd(t *testing.T) {
	p := igHealthyProvider(t)
	igInstallCharterConventions(t)
	s := New(igCharterConfig(igCharterDoc, false))

	rec := fileWorkItem(t, s, workItemRequest{
		Repo:      "kuhlman-labs/fishhawk",
		Type:      "chore",
		Summary:   "Add the widget endpoint",
		TitleVars: map[string]string{"epic": "22", "n": "5"},
	}, "github:operator")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}

	// (a) The body the PROVIDER received carries the rendered advisory section
	// AND a parseable hidden marker.
	if !p.called {
		t.Fatal("provider was not called")
	}
	body := p.captured.Item.Body
	if !strings.Contains(body, intakegroom.SectionHeading) {
		t.Errorf("provider body carries no advisory section:\n%s", body)
	}
	parsed, ok := intakegroom.ParseBody(body)
	if !ok {
		t.Fatalf("hidden marker did not round-trip out of the filed body:\n%s", body)
	}
	if len(parsed.Duplicates) == 0 || parsed.Duplicates[0].Number != 1234 {
		t.Errorf("marker duplicates = %+v, want #1234 first", parsed.Duplicates)
	}

	// (b) The 201 carries the intake object with the expected candidate and
	// the cited rubric ids.
	resp := decodeWorkItem(t, rec)
	if resp.Intake == nil {
		t.Fatalf("201 carries no intake object (body=%s)", rec.Body.String())
	}
	if resp.Intake.Degraded {
		t.Errorf("intake degraded = true (%s), want a healthy hook", resp.Intake.DegradeReason)
	}
	if len(resp.Intake.Duplicates) == 0 || resp.Intake.Duplicates[0].Number != 1234 {
		t.Errorf("response duplicates = %+v, want #1234 first", resp.Intake.Duplicates)
	}
	if resp.Intake.Score.Unscored {
		t.Errorf("score unscored with a rubric-bearing charter: %+v", resp.Intake.Score)
	}
	cited := map[string]bool{}
	for _, c := range resp.Intake.Score.Citations {
		cited[c.RubricID] = true
		if c.Quote == "" {
			t.Errorf("citation %s carries no charter quote", c.RubricID)
		}
	}
	// The filing declares no parent epic and no depends_on, and has a
	// medium-or-better duplicate: all three structural rules fire.
	for _, want := range []string{"S2", "S4", "U4"} {
		if !cited[want] {
			t.Errorf("rubric id %s not cited; cited=%v", want, cited)
		}
	}
	if resp.Intake.ScannedItems != 3 {
		t.Errorf("scanned_items = %d, want 3", resp.Intake.ScannedItems)
	}

	// The read was pushed down as a bounded, newest-first window.
	p.mu.Lock()
	got := p.gotRequest
	p.mu.Unlock()
	if !got.Newest || got.MaxScanned != intakegroom.DefaultMaxScanned || !got.IncludeClosed || got.ResolveBoardState {
		t.Errorf("ListWorkItems request = %+v, want Newest+MaxScanned=%d+IncludeClosed, ResolveBoardState=false",
			got, intakegroom.DefaultMaxScanned)
	}

	// (c) L3: the handler's REAL bytes decode through the MCP path.
	assertMCPDecodesIntake(t, rec.Body.Bytes())

	// NOTHING-DESTRUCTIVE, read as COMMITTED STATE after the call returned: a
	// control that fired and rolled back would return a byte-identical
	// response, so this reads the counters rather than an error identity.
	//
	// The counters sit on the REAL capability seams — workmgmt.Transitioner
	// and workmgmt.GroomingMutator — which is what makes zero mean something.
	// Close and relabel are KINDS of grooming mutation in workmgmt's model, so
	// they are checked per-kind rather than as separate methods.
	// TestIntakeHook_MutationSeamsAreObservable pins that these counters are
	// reachable through the production resolution chokepoints, so a zero here
	// is a fact about the intake path and not about an unreachable stub.
	transitions, mutations := p.transitionCalls, p.mutationCalls
	closeDup := p.mutationCountFor(workmgmt.GroomingKindCloseDuplicate)
	closeNP := p.mutationCountFor(workmgmt.GroomingKindCloseNotPlanned)
	relabel := p.mutationCountFor(workmgmt.GroomingKindLabelSet)
	if transitions != 0 || mutations != 0 {
		t.Errorf("intake grooming dialed a mutation seam: transition=%d grooming=%d (close_duplicate=%d close_not_planned=%d label_set=%d)",
			transitions, mutations, closeDup, closeNP, relabel)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// The duplicate candidate's own record is unchanged.
	if p.items[0].Number != 1234 || p.items[0].Title != "[E22.4] Add the widget endpoint" {
		t.Errorf("the duplicate candidate's record was mutated: %+v", p.items[0])
	}
}

// igIntakeSectionConventions parses a work-management-v0 document through
// workmgmt.Parse — schema validation plus the DisallowUnknownFields struct
// decode — declaring a feature and an adr type whose intake_section lines are
// featureKey and adrKey verbatim (empty means the key is absent).
func igIntakeSectionConventions(t *testing.T, featureKey, adrKey string) workmgmt.Conventions {
	t.Helper()
	line := func(v string) string {
		if v == "" {
			return ""
		}
		return "    intake_section: " + v + "\n"
	}
	doc := `spec_version: work-management-v0
provider: ` + workmgmt.Default().Provider + `
required_fields: [Summary, Done-means, complexity]
charter: {path: ` + igCharterPath + `}
types:
  feature:
    title_format: "{summary}"
    body_skeleton: [Summary]
    default_fields: {complexity: medium}
` + line(featureKey) + `  adr:
    title_format: "[ADR-{number}] {summary}"
    body_skeleton: [Summary]
    default_fields: {complexity: medium}
    numbering: {scheme: sequential, prefix: ADR-, pad: 3}
` + line(adrKey)
	conv, err := workmgmt.Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("workmgmt.Parse(intake_section fixture) = %v\n%s", err, doc)
	}
	return conv
}

// TestFileWorkItem_IntakeSectionPerType is the cross-boundary test for the
// per-type intake_section key (#5223). Each row parses its conventions from
// YAML (schema validation + struct decode), installs them through the
// conventionsLoader seam and files through s.Handler() POST /v0/work-items, so
// the path crosses the HTTP handler, the shared filing core's gate, the intake
// hook and the body handed to provider.File.
//
// The reader window holds #1234, a duplicate of the filing's title, so the
// signals carry a finding on EVERY row and RenderBody would append unless the
// gate stops it: the append rows prove the fixture yields findings, so no
// degraded no-op can mask the gate. The omit rows still return the signals on
// the 201 (only the render is gated).
//
// Counterfactuals: deleting the gate reddens rows i and iii; mutating
// IntakeSectionOmitted to `return false` reddens rows i and iii; dropping the
// adr-key default reddens only row i; ignoring an explicit value reddens rows
// iii and iv.
func TestFileWorkItem_IntakeSectionPerType(t *testing.T) {
	cases := []struct {
		name        string
		typ         string
		featureKey  string
		adrKey      string
		wantSection bool
	}{
		{name: "i adr key absent omits", typ: "adr", wantSection: false},
		{name: "ii feature key absent appends", typ: "feature", wantSection: true},
		{name: "iii feature explicit omit", typ: "feature", featureKey: "omit", wantSection: false},
		{name: "iv adr explicit append", typ: "adr", adrKey: "append", wantSection: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := pvRegisterRead(t, pvHealthyItems())
			p.discovered = []int{79}
			p.guard.fileOK.Store(true)
			installConventions(t, igIntakeSectionConventions(t, tc.featureKey, tc.adrKey), nil)

			s, token := mcpTestServer(t, igCharterConfig(igCharterDoc, false))
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()

			raw, err := json.Marshal(workItemRequest{
				Repo:    "kuhlman-labs/fishhawk",
				Type:    tc.typ,
				Summary: "Add the widget endpoint",
			})
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/v0/work-items", bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST /v0/work-items: %v", err)
			}
			respBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d, want 201 (body=%s)", resp.StatusCode, respBody)
			}
			if !p.called {
				t.Fatal("the filing did not reach provider.File")
			}

			// The signals reach the 201 on every row, so a missing section on
			// an omit row is the gate and not an empty finding set.
			var wr workItemResponse
			if err := json.Unmarshal(respBody, &wr); err != nil {
				t.Fatalf("decode 201: %v (body=%s)", err, respBody)
			}
			if wr.Intake == nil || len(wr.Intake.Duplicates) == 0 {
				t.Fatalf("201 intake = %+v, want at least one duplicate on every row (body=%s)", wr.Intake, respBody)
			}

			body := p.captured.Item.Body
			hasHeading := strings.Contains(body, intakegroom.SectionHeading)
			hasMarker := strings.Contains(body, intakegroom.MarkerPrefix)
			if hasHeading != tc.wantSection || hasMarker != tc.wantSection {
				t.Errorf("type %s (feature intake_section=%q, adr intake_section=%q): provider body heading=%v marker=%v, want both %v:\n%s",
					tc.typ, tc.featureKey, tc.adrKey, hasHeading, hasMarker, tc.wantSection, body)
			}
		})
	}
}

// TestFileWorkItem_ADRWithoutIntakeMarkerClassifiesByAuthor pins the
// acceptable fallback of omitting the intake marker on an adr filing (#5223,
// binding approval condition H5). userreport.Classify earns fishhawk_filed
// only from a recognised provenance marker, and the intake marker was the one
// an ordinary filing carried, so an adr filed without it now classifies by its
// author: bot for the Fishhawk App, internal for the captain. Both are still
// excluded from the comms user-report set (only external items are kept), so
// the fallback never surfaces Fishhawk's own ADR as a user report. The feature
// filing, which keeps the section, still classifies fishhawk_filed, which
// shows the adr result is the omitted marker and not a dead classifier.
func TestFileWorkItem_ADRWithoutIntakeMarkerClassifiesByAuthor(t *testing.T) {
	bodyFor := func(t *testing.T, typ string) string {
		t.Helper()
		p := pvRegisterRead(t, pvHealthyItems())
		p.discovered = []int{79}
		p.guard.fileOK.Store(true)
		installConventions(t, igIntakeSectionConventions(t, "", ""), nil)
		s := New(igCharterConfig(igCharterDoc, false))
		rec := fileWorkItem(t, s, workItemRequest{
			Repo:    "kuhlman-labs/fishhawk",
			Type:    typ,
			Summary: "Add the widget endpoint",
		}, "github:operator")
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s filing status = %d, want 201 (body=%s)", typ, rec.Code, rec.Body.String())
		}
		if resp := decodeWorkItem(t, rec); resp.Intake == nil || !resp.Intake.HasFindings() {
			t.Fatalf("%s filing intake = %+v, want findings so the marker would render if not gated", typ, resp.Intake)
		}
		return p.captured.Item.Body
	}
	adrBody := bodyFor(t, "adr")
	featureBody := bodyFor(t, "feature")

	app := workmgmt.ReportAuthor{Login: "fishhawk-dev[bot]", Bot: true, AssociationResolved: true}
	captainAuthor := workmgmt.ReportAuthor{Login: "captain", Association: "NONE", AssociationResolved: true}
	cc := userreport.ClassifyContext{CaptainLogin: "captain"}

	cases := []struct {
		name   string
		body   string
		author workmgmt.ReportAuthor
		want   userreport.Classification
	}{
		{"adr filed by the App falls back to bot", adrBody, app, userreport.ClassBot},
		{"adr filed by the captain falls back to internal", adrBody, captainAuthor, userreport.ClassInternal},
		{"feature filed by the App keeps fishhawk_filed", featureBody, app, userreport.ClassFishhawkFiled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := userreport.Classify(workmgmt.UserReportItem{Kind: workmgmt.UserReportKindIssue, Body: tc.body, Author: tc.author}, cc)
			if got.Class != tc.want {
				t.Errorf("Classify = %+v, want class %s", got, tc.want)
			}
			if got.Class == userreport.ClassExternal {
				t.Errorf("Classify = external: a Fishhawk-filed issue would surface as a user report")
			}
		})
	}
}

// TestIntakeHook_MutationSeamsAreObservable is the ATTAINABILITY proof for the
// nothing-destructive assertion above.
//
// An assertion that a counter is zero is worth exactly as much as the
// counter's reachability. So this drives the SAME fake through workmgmt's own
// production resolution chokepoints — Get + a Transitioner type-assert (the
// board-sync dispatch path) and MutatorFor (the grooming-apply dispatch path,
// the single chokepoint every consumer of the apply capability resolves
// through) — and asserts the counters MOVE. If a future edit broke the fake's
// implementation of either interface, the resolution here would fail rather
// than silently turning the zero-assertion into a tautology.
func TestIntakeHook_MutationSeamsAreObservable(t *testing.T) {
	p := igHealthyProvider(t)
	id := workmgmt.Default().Provider

	// The board-state dispatch path: resolve the registered provider and
	// type-assert the optional Transitioner capability, exactly as the
	// run-lifecycle hook does.
	prov, err := workmgmt.Get(id)
	if err != nil {
		t.Fatalf("Get(%q): %v", id, err)
	}
	tr, ok := prov.(workmgmt.Transitioner)
	if !ok {
		t.Fatalf("the fake does not satisfy workmgmt.Transitioner, so the transition counter is unreachable and the nothing-destructive assertion is vacuous")
	}
	if _, terr := tr.Transition(context.Background(), workmgmt.TransitionRequest{}); terr == nil {
		t.Error("Transition returned no error; the never-dial seam must refuse loudly")
	}

	// The grooming-apply dispatch path: MutatorFor is the single chokepoint.
	mut, err := workmgmt.MutatorFor(id)
	if err != nil {
		t.Fatalf("MutatorFor(%q) = %v; the grooming counters are unreachable and the nothing-destructive assertion is vacuous", id, err)
	}
	for _, kind := range []workmgmt.GroomingMutationKind{
		workmgmt.GroomingKindCloseDuplicate,
		workmgmt.GroomingKindCloseNotPlanned,
		workmgmt.GroomingKindLabelSet,
	} {
		if _, merr := mut.ApplyGroomingMutation(context.Background(), workmgmt.GroomingMutationRequest{Kind: kind}); merr == nil {
			t.Errorf("ApplyGroomingMutation(%s) returned no error; the never-dial seam must refuse loudly", kind)
		}
	}

	if p.transitionCalls != 1 {
		t.Errorf("transitionCalls = %d after one dispatch through the production seam, want 1", p.transitionCalls)
	}
	if p.mutationCalls != 3 {
		t.Errorf("mutationCalls = %d after three dispatches through MutatorFor, want 3", p.mutationCalls)
	}
	for _, kind := range []workmgmt.GroomingMutationKind{
		workmgmt.GroomingKindCloseDuplicate,
		workmgmt.GroomingKindCloseNotPlanned,
		workmgmt.GroomingKindLabelSet,
	} {
		if got := p.mutationCountFor(kind); got != 1 {
			t.Errorf("mutationCountFor(%s) = %d, want 1", kind, got)
		}
	}
}

// assertMCPDecodesIntake feeds the handler's ACTUAL 201 bytes through the MCP
// decoding path (binding approval condition L3).
//
// It decodes into mcpserver.FiledWorkItem — the very struct
// fishhawk_file_issue returns to the agent — rather than into a separately
// maintained fixture "described as identical". Those two can drift apart
// silently: a fixture stays valid while the handler's serialization moves and
// nothing reddens. There is exactly ONE payload here, produced by the real
// handler, and the boundary is exercised rather than asserted twice.
//
// mcpserver's structs are deliberately LOCAL decode-only mirrors (ADR-064
// keeps workmgmt out of that package), which is precisely why a drift check is
// needed: nothing in the type system couples them to the server's response.
func assertMCPDecodesIntake(t *testing.T, responseBytes []byte) {
	t.Helper()
	var filed mcpserver.FiledWorkItem
	dec := json.NewDecoder(bytes.NewReader(responseBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&filed); err != nil {
		t.Fatalf("the handler's 201 does not decode through the MCP path: %v\nbody=%s", err, responseBytes)
	}
	if filed.Intake == nil {
		t.Fatalf("MCP decode dropped the intake object; the local mirror has drifted from the handler payload\nbody=%s", responseBytes)
	}
	if len(filed.Intake.Duplicates) == 0 || filed.Intake.Duplicates[0].Number != 1234 {
		t.Errorf("MCP-decoded duplicates = %+v, want #1234 first", filed.Intake.Duplicates)
	}
	if filed.Intake.Duplicates[0].Confidence == "" || filed.Intake.Duplicates[0].Basis == "" {
		t.Errorf("MCP-decoded duplicate lost its confidence band / basis: %+v", filed.Intake.Duplicates[0])
	}
	if len(filed.Intake.Score.Citations) == 0 {
		t.Errorf("MCP-decoded score lost its citations: %+v", filed.Intake.Score)
	}
	for _, c := range filed.Intake.Score.Citations {
		if c.RubricID == "" || c.Quote == "" {
			t.Errorf("MCP-decoded citation is missing fields: %+v", c)
		}
	}
	if filed.Intake.ScannedItems == 0 {
		t.Error("MCP-decoded scanned_items = 0, want the real scan count")
	}
}

// ---------------------------------------------------------------------------
// Per-failure-mode: one test per enumerated degradation branch.
// Each asserts 201 + the issue still created + the exact typed reason.
// ---------------------------------------------------------------------------

// igAssertDegraded files a work item and asserts the filing SUCCEEDED, the
// hook degraded with exactly want, and the reason was WARN-logged.
//
// The log half is binding approval condition L4's other requirement: "the
// issue is still filed AND the reason is logged".
func igAssertDegraded(t *testing.T, s *Server, sink *igLogSink, filed func() bool, want intakegroom.DegradeReason) {
	t.Helper()
	rec := fileWorkItem(t, s, workItemRequest{
		Repo:      "kuhlman-labs/fishhawk",
		Type:      "chore",
		Summary:   "Add the widget endpoint",
		TitleVars: map[string]string{"epic": "22", "n": "5"},
	}, "github:operator")
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 — a degraded hook must never fail a filing (body=%s)",
			rec.Code, rec.Body.String())
	}
	if !filed() {
		t.Fatal("the work item was not filed; a degraded hook must still create the issue")
	}
	resp := decodeWorkItem(t, rec)
	if resp.Number == 0 || resp.URL == "" {
		t.Errorf("no created issue echoed on the 201: %+v", resp)
	}
	if resp.Intake == nil {
		t.Fatalf("no intake object on the 201 (body=%s)", rec.Body.String())
	}
	if !resp.Intake.Degraded {
		t.Fatalf("intake degraded = false, want a degradation with reason %q", want)
	}
	if resp.Intake.DegradeReason != want {
		t.Errorf("degrade_reason = %q, want %q", resp.Intake.DegradeReason, want)
	}
	igAssertDegradeLogged(t, sink, want)
}

// TestIntakeHook_ReaderUnavailableStillFiles: a File-only provider, so
// ReaderFor returns *UnavailableError{ReasonNotImplemented}.
func TestIntakeHook_ReaderUnavailableStillFiles(t *testing.T) {
	fp := &fakeWorkProvider{}
	registerFakeProvider(t, fp)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return fp.called }, intakegroom.DegradeReasonReaderUnavailable)
}

// TestIntakeHook_ReaderErrorStillFiles: the reader is present and refuses.
// This is also COUNTERFACTUAL (3): replace the degrade path with an error
// return and this goes 502 instead of 201.
func TestIntakeHook_ReaderErrorStillFiles(t *testing.T) {
	p := &igReadProvider{listErr: &workmgmt.UnavailableError{
		Provider:   workmgmt.Default().Provider,
		Capability: workmgmt.ReaderCapability,
		Reason:     workmgmt.ReasonForbidden,
		Detail:     "the forge refused the read",
	}}
	igRegisterReadProvider(t, p)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonReaderError)
}

// TestIntakeHook_CharterUndeclaredStillFiles: conv.Charter is nil.
//
// This is the branch binding approval condition L4 is about: everywhere else
// in E54 this REFUSES. Here it degrades, and the item is filed.
func TestIntakeHook_CharterUndeclaredStillFiles(t *testing.T) {
	p := igHealthyProvider(t)
	installConventions(t, chConventionsWithoutCharter(), nil)
	cfg := igCharterConfig(igCharterDoc, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonCharterUndeclared)
}

// TestIntakeHook_CharterUnresolvedStillFiles: the declared path does not exist
// at the pinned commit (repodoc.ErrMissingDocument).
func TestIntakeHook_CharterUnresolvedStillFiles(t *testing.T) {
	p := igHealthyProvider(t)
	igInstallCharterConventions(t)
	cfg := igCharterConfig("", true)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonCharterUnresolved)
}

// TestIntakeHook_CharterRubricUnparsedStillFiles: the charter resolves but
// carries no rubric table.
func TestIntakeHook_CharterRubricUnparsedStillFiles(t *testing.T) {
	p := igHealthyProvider(t)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterNoRubric, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonCharterRubricUnparsed)
}

// TestIntakeHook_SeamUnwiredStillFiles: a deployment with no document
// resolver / base-ref resolver. This is also the documented no-revert kill
// switch for the whole feature.
func TestIntakeHook_SeamUnwiredStillFiles(t *testing.T) {
	p := igHealthyProvider(t)
	igInstallCharterConventions(t)
	cfg := Config{}
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonSeamUnwired)
}

// TestIntakeHook_BaseRefErrorStillFiles: the base-ref resolver is wired but
// fails. Distinct branch from an unwired seam, and it maps to
// charter_unresolved because the charter is declared and simply could not be
// pinned.
func TestIntakeHook_BaseRefErrorStillFiles(t *testing.T) {
	p := igHealthyProvider(t)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	cfg.DocumentBaseRef = func(context.Context, forge.RepoRef) (string, error) {
		return "", errors.New("forge unreachable")
	}
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonCharterUnresolved)
}

// TestIntakeHook_DocumentScopeErrorStillFiles: the credential-scope resolver
// is wired and fails. Its own branch, same degrade reason.
func TestIntakeHook_DocumentScopeErrorStillFiles(t *testing.T) {
	p := igHealthyProvider(t)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	cfg.DocumentScope = func(context.Context, forge.RepoRef) (forge.CredentialScope, error) {
		return forge.CredentialScope{}, errors.New("no installation for this repo")
	}
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonCharterUnresolved)
}

// TestIntakeHook_CharterSeamTimeoutIsBudgetExceeded pins the deadline
// classification at EVERY charter seam, not just the document read.
//
// The candidate scan runs first and shares the same hook budget, so it can
// consume most or all of it before the charter resolution starts. That makes
// any of the three charter seams — base-ref, credential-scope, document read —
// a place the deadline can be observed. Two of them used to report
// charter_unresolved unconditionally, which sends an operator hunting a
// charter-path misconfiguration for what is a slow forge.
//
// Each seam is driven to return the deadline error a real resolver returns
// when its context expires, and the reported reason must be budget_exceeded.
func TestIntakeHook_CharterSeamTimeoutIsBudgetExceeded(t *testing.T) {
	for _, tc := range []struct {
		name string
		wire func(cfg *Config)
	}{
		{
			name: "base-ref seam observes the deadline",
			wire: func(cfg *Config) {
				cfg.DocumentBaseRef = func(context.Context, forge.RepoRef) (string, error) {
					return "", fmt.Errorf("resolve base ref: %w", context.DeadlineExceeded)
				}
			},
		},
		{
			name: "credential-scope seam observes the deadline",
			wire: func(cfg *Config) {
				cfg.DocumentScope = func(context.Context, forge.RepoRef) (forge.CredentialScope, error) {
					return forge.CredentialScope{}, fmt.Errorf("resolve installation: %w", context.DeadlineExceeded)
				}
			},
		},
		{
			name: "document seam observes the deadline",
			wire: func(cfg *Config) {
				cfg.DocumentResolver = &repodoc.Resolver{
					Fetcher: &igFetcher{err: fmt.Errorf("fetch charter: %w", context.DeadlineExceeded)},
					Commits: igCommits{},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := igHealthyProvider(t)
			igInstallCharterConventions(t)
			cfg := igCharterConfig(igCharterDoc, false)
			tc.wire(&cfg)
			sink := igCaptureDegrades(&cfg)
			s := New(cfg)
			igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonBudgetExceeded)
		})
	}
}

// TestIntakeCharterFailureReason_ClassifiesTheContextLimb covers the other
// limb of the same classifier: a seam that wraps the cancellation into an
// opaque error of its own, where the CONTEXT is the only honest witness that
// the budget is what ran out.
//
// It is a direct unit test rather than an end-to-end one because reaching this
// limb through the handler would require burning the hook's whole shipped 3s
// budget in the candidate scan first — a real wall-clock cost for a branch
// whose input (an expired context plus an opaque error) is seeded exactly by
// construction here.
func TestIntakeCharterFailureReason_ClassifiesTheContextLimb(t *testing.T) {
	t.Parallel()
	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	expired, cancelExpired := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelExpired()
	<-expired.Done()

	opaque := errors.New("the resolver failed for reasons of its own")
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want intakegroom.DegradeReason
	}{
		{"deadline in the error", live, fmt.Errorf("wrapped: %w", context.DeadlineExceeded), intakegroom.DegradeReasonBudgetExceeded},
		{"deadline only in the context", expired, opaque, intakegroom.DegradeReasonBudgetExceeded},
		{"a genuine resolution failure", live, opaque, intakegroom.DegradeReasonCharterUnresolved},
		{"an empty ref with no error", live, nil, intakegroom.DegradeReasonCharterUnresolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := intakeCharterFailureReason(tc.ctx, tc.err); got != tc.want {
				t.Errorf("intakeCharterFailureReason = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestIntakeHook_NilPageStillFiles: a reader that violates its own contract
// by returning (nil, nil). The hook treats it as a reader error rather than
// dereferencing it.
func TestIntakeHook_NilPageStillFiles(t *testing.T) {
	p := &igNilPageProvider{}
	p.name = workmgmt.Default().Provider
	workmgmt.Register(p)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonReaderError)
}

// igNilPageProvider returns the contract-violating (nil, nil).
type igNilPageProvider struct{ fakeWorkProvider }

func (p *igNilPageProvider) ReadWorkItem(context.Context, workmgmt.ReadWorkItemRequest) (*workmgmt.WorkItemRecord, error) {
	return nil, errors.New("not used")
}

func (p *igNilPageProvider) ListWorkItems(context.Context, workmgmt.ListWorkItemsRequest) (*workmgmt.WorkItemPage, error) {
	return nil, nil //nolint:nilnil // deliberately the contract violation under test
}

// TestIntakeHook_PanickingReaderStillFiles: a reader that panics — the
// CANDIDATE GOROUTINE's panic case.
//
// COUNTERFACTUAL (2): delete the candidate goroutine's own deferred recover
// (runIntakeGroom's `defer s.recoverIntakeRead(...)` on the candidate
// goroutine) and this test CRASHES THE TEST BINARY rather than merely failing.
// That is the honest RED: since #2827 the read runs on a goroutine, and the
// hook's own frame cannot recover a goroutine's panic (Go spec, "Handling
// panics") — so removing the per-goroutine guard turns a swallowed failure
// into a process crash on a load-bearing write path.
func TestIntakeHook_PanickingReaderStillFiles(t *testing.T) {
	p := &igReadProvider{panicOnList: true}
	igRegisterReadProvider(t, p)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonHookPanic)
}

// TestIntakeHook_WedgedReaderDegradesWithinBudget is the BUDGET branch and
// COUNTERFACTUAL (1) for the hook's own context.WithTimeout.
//
// L1, STATED HONESTLY. The fake is deliberately CANCELLATION-COOPERATIVE: it
// selects on ctx.Done(). That is not a weaker test dressed up as a strong one
// — it is the only honest one available, because a context deadline cannot
// preempt a callee that never consults the context, so a fake that blocked
// unconditionally would be asserting a property this mechanism does not have.
// What this pins is the PLUMBING: that the hook derives its own deadline from
// intakegroom.DefaultDeadline, hands that context (not the caller's) to the
// reader, and maps the resulting cancellation onto budget_exceeded.
//
// The counterfactual is real rather than a hang: with the WithTimeout deleted,
// the reader's ctx is the caller's request context, which is never cancelled,
// so the fake falls through to its wedge timer and returns a NON-deadline
// error — the reason becomes reader_error and the elapsed bound is blown.
// Both assertions go red.
func TestIntakeHook_WedgedReaderDegradesWithinBudget(t *testing.T) {
	// The wedge must outlast the hook's fixed 3s deadline by a wide margin on a
	// loaded runner, so it is timescale-derived while the deadline is not (it
	// is a shipped constant). elapsedBound sits strictly between them.
	wedge := timescale.D(20 * time.Second)
	elapsedBound := intakegroom.DefaultDeadline + timescale.D(2*time.Second)
	if elapsedBound >= wedge {
		t.Fatalf("test is not discriminating: elapsedBound %s >= wedge %s", elapsedBound, wedge)
	}

	p := &igReadProvider{wedge: wedge}
	igRegisterReadProvider(t, p)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)

	start := time.Now()
	rec := fileWorkItem(t, s, workItemRequest{
		Repo:      "kuhlman-labs/fishhawk",
		Type:      "chore",
		Summary:   "Add the widget endpoint",
		TitleVars: map[string]string{"epic": "22", "n": "5"},
	}, "github:operator")
	elapsed := time.Since(start)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	resp := decodeWorkItem(t, rec)
	if resp.Intake == nil || !resp.Intake.Degraded {
		t.Fatalf("intake = %+v, want a degradation", resp.Intake)
	}
	if resp.Intake.DegradeReason != intakegroom.DegradeReasonBudgetExceeded {
		t.Errorf("degrade_reason = %q, want %q", resp.Intake.DegradeReason, intakegroom.DegradeReasonBudgetExceeded)
	}
	if elapsed > elapsedBound {
		t.Errorf("filing took %s, want <= %s (the hook's deadline did not bound the read)", elapsed, elapsedBound)
	}
	// The TIMED-OUT filing must report its latency too, and a degraded hook is
	// the case where the operator most needs the number. The read ran until the
	// hook's deadline fired, so the measurement cannot be shorter than that
	// deadline — an assertion, not a log line, because a logged value pins
	// nothing: deleting the DurationMS assignment leaves a zero here.
	if got, want := resp.Intake.DurationMS, intakegroom.DefaultDeadline.Milliseconds(); got < want {
		t.Errorf("duration_ms = %d, want >= %d — the read ran to the hook's deadline, so this is not a real measurement",
			got, want)
	}
	if resp.Intake.DurationMS > elapsed.Milliseconds() {
		t.Errorf("duration_ms = %d exceeds the whole request's %d ms; the reported value is not this hook's elapsed time",
			resp.Intake.DurationMS, elapsed.Milliseconds())
	}
	// L4's TIMEOUT case: the reason must be logged, not only reported.
	igAssertDegradeLogged(t, sink, intakegroom.DegradeReasonBudgetExceeded)
	t.Logf("MEASURED wedged-reader filing: elapsed=%s reported duration_ms=%d bound=%s wedge=%s",
		elapsed, resp.Intake.DurationMS, elapsedBound, wedge)
}

// TestIntakeHook_MeasuredAddedLatencyWithinBudget reports the healthy-path
// added latency rather than merely asserting it (acceptance criterion 6). The
// wedged half is measured and logged by the test above.
//
// The DurationMS assertion is LOAD-BEARING, which an earlier `>= 0` was not:
// deleting runIntakeGroom's `sig.DurationMS = time.Since(start)` assignment
// leaves the zero value, and a non-negativity check passes on zero — so the
// blocking requirement that filing latency be MEASURED and reported was
// pinned by nothing. The reader is therefore given a deliberately nontrivial
// delay, and the reported measurement must be at least that long.
//
// igLatencyFloor is NOT timescale-derived on purpose, even though it competes
// with the hook's deadline in the abstract. It is a FLOOR: a loaded runner can
// only make the measured duration larger, never smaller, so scaling it would
// buy no stability while pushing a healthy-path sleep toward the shipped 3s
// budget the same test asserts the filing stays inside.
func TestIntakeHook_MeasuredAddedLatencyWithinBudget(t *testing.T) {
	const igLatencyFloor = 250 * time.Millisecond

	p := igHealthyProvider(t)
	p.delay = igLatencyFloor
	igInstallCharterConventions(t)
	s := New(igCharterConfig(igCharterDoc, false))

	start := time.Now()
	rec := fileWorkItem(t, s, workItemRequest{
		Repo:      "kuhlman-labs/fishhawk",
		Type:      "chore",
		Summary:   "Add the widget endpoint",
		TitleVars: map[string]string{"epic": "22", "n": "5"},
	}, "github:operator")
	elapsed := time.Since(start)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	resp := decodeWorkItem(t, rec)
	if resp.Intake == nil {
		t.Fatal("no intake object")
	}
	bound := intakegroom.DefaultDeadline + timescale.D(2*time.Second)
	if elapsed > bound {
		t.Errorf("healthy filing took %s, want <= %s", elapsed, bound)
	}
	// The hook's measurement window strictly CONTAINS the reader's delay
	// (start is taken before the reader is dialed), and Go's timers never fire
	// early, so the floor holds without slack. With the DurationMS assignment
	// removed this reads 0 and the test goes red.
	if got, want := resp.Intake.DurationMS, igLatencyFloor.Milliseconds(); got < want {
		t.Errorf("duration_ms = %d, want >= %d — the reader was held for %s, so this is not a real measurement of the hook",
			got, want, igLatencyFloor)
	}
	// ...and the hook cannot have taken longer than the whole request did, so
	// a measurement inflated from some other clock reads red here.
	if resp.Intake.DurationMS > elapsed.Milliseconds() {
		t.Errorf("duration_ms = %d exceeds the whole request's %d ms; the reported value is not this hook's elapsed time",
			resp.Intake.DurationMS, elapsed.Milliseconds())
	}
	t.Logf("MEASURED healthy filing: elapsed=%s reported duration_ms=%d floor=%s bound=%s",
		elapsed, resp.Intake.DurationMS, igLatencyFloor, bound)
}

// ---------------------------------------------------------------------------
// Concurrent reads under one budget (#2827)
// ---------------------------------------------------------------------------

// igConcurrentDeadline is the injected hook budget the two tests below race
// their reads against, with the scan and charter delays derived from the SAME
// timescale factor.
//
// Every deadline-competing duration derives from one factor so the
// discrimination ratios hold at any scale (AGENTS.md / #1984). That is exactly
// why Config.IntakeGroomDeadline exists: intakegroom.DefaultDeadline is a
// SHIPPED constant these delays could not scale with, so leaving them raw
// flakes on a loaded runner while scaling them against an unscaled 3s budget
// INVERTS the discrimination outright. The ratios below (scan+charter > budget,
// max(scan, charter) < budget) are the 2.2s/1.5s-against-3s shape of the
// originating issue, at a cheaper base.
func igConcurrentBudget() (deadline, scanDelay, charterDelay time.Duration) {
	return timescale.D(1500 * time.Millisecond),
		timescale.D(1100 * time.Millisecond),
		timescale.D(750 * time.Millisecond)
}

// TestIntakeHook_SlowScanStillResolvesCharterAndScores is the headline claim:
// a scan that consumes most of the budget no longer starves the charter read,
// because the two run CONCURRENTLY. The hook's wall clock is max(scan, charter)
// rather than scan+charter, so a filing whose reads sum past the budget still
// scores.
//
// COUNTERFACTUAL: collapse the two goroutines back to the sequential
// scan-then-charter shape and the reads sum past the budget — the charter read
// observes the deadline, the filing degrades with budget_exceeded, and the
// scored-with-a-real-citation assertion goes red.
//
// The test guards its OWN discrimination up front, so a later change to the
// delays or the budget makes it fail loudly rather than pass vacuously.
func TestIntakeHook_SlowScanStillResolvesCharterAndScores(t *testing.T) {
	deadline, scanDelay, charterDelay := igConcurrentBudget()
	if scanDelay+charterDelay <= deadline {
		t.Fatalf("test is not discriminating: sequential cost %s fits the budget %s, so the sequential shape would pass too",
			scanDelay+charterDelay, deadline)
	}
	if scanDelay >= deadline || charterDelay >= deadline {
		t.Fatalf("test is not discriminating: a single read (scan %s, charter %s) already exceeds the budget %s, so concurrency cannot rescue it",
			scanDelay, charterDelay, deadline)
	}

	p := igHealthyProvider(t)
	p.delay = scanDelay
	// A truncated window is the shape the real backlog produces: the scan is
	// slow BECAUSE it hit its item cap.
	p.truncated = true
	igInstallCharterConventions(t)

	fetcher := &igFetcher{content: igCharterDoc, delay: charterDelay}
	cfg := igCharterConfigWith(fetcher)
	cfg.IntakeGroomDeadline = deadline
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)

	start := time.Now()
	rec := igFileFeatureRec(t, s)
	elapsed := time.Since(start)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	resp := decodeWorkItem(t, rec)
	if resp.Intake == nil {
		t.Fatalf("no intake object on the 201 (body=%s)", rec.Body.String())
	}
	if resp.Intake.Degraded {
		t.Fatalf("intake degraded with %q; the charter read must not be starved by a slow scan (gap=%q, logged=%+v)",
			resp.Intake.DegradeReason, resp.Intake.Score.CharterGap, sink.snapshot())
	}
	if resp.Intake.Score.Unscored {
		t.Fatalf("score is unscored with gap %q; the charter resolved, so a citation must be available",
			resp.Intake.Score.CharterGap)
	}
	// The DONE-MEANS assertion: a real citation, anchored to a rubric id the
	// fixture charter actually declares. Merely "the hook ran" would be
	// satisfied by a no-op.
	if len(resp.Intake.Score.Citations) == 0 {
		t.Fatal("no citations on a scored filing; the charter was read but nothing anchored to it")
	}
	declared := intakegroom.ParseRubricIDs(igCharterDoc)
	for _, c := range resp.Intake.Score.Citations {
		if !declared.Has(c.RubricID) {
			t.Errorf("citation %q is not declared in the fixture charter; the score is not anchored to the document that was read", c.RubricID)
		}
		if c.Quote == "" {
			t.Errorf("citation %q carries no quote, so it was not taken from the resolved charter", c.RubricID)
		}
	}
	if fetcher.fetchCalls() != 1 {
		t.Errorf("charter fetched %d times, want exactly 1", fetcher.fetchCalls())
	}
	t.Logf("MEASURED concurrent reads: elapsed=%s duration_ms=%d budget=%s scan=%s charter=%s (sequential cost would be %s)",
		elapsed, resp.Intake.DurationMS, deadline, scanDelay, charterDelay, scanDelay+charterDelay)
}

// TestIntakeHook_WedgedScanStillDialsTheCharterRead is the deliberately
// TIMING-INSENSITIVE counterfactual for the concurrency, so the claim does not
// rest on a margin.
//
// The scan wedges past the WHOLE budget. Under the old sequential shape the
// charter read was never reached at all, so the fetch counter read 0. Under the
// concurrent shape it is dialed and completes, and the counter reads 1 — an
// assertion on a call count, not on a race outcome.
//
// The filing still degrades with budget_exceeded, which is the honest half:
// concurrency does not rescue a scan that alone exceeds the budget. What it
// buys is that the reason names the read that actually failed.
func TestIntakeHook_WedgedScanStillDialsTheCharterRead(t *testing.T) {
	deadline := timescale.D(1500 * time.Millisecond)
	wedge := timescale.D(20 * time.Second)
	if wedge <= deadline {
		t.Fatalf("test is not discriminating: wedge %s <= deadline %s", wedge, deadline)
	}

	p := &igReadProvider{wedge: wedge}
	igRegisterReadProvider(t, p)
	igInstallCharterConventions(t)

	fetcher := &igFetcher{content: igCharterDoc}
	cfg := igCharterConfigWith(fetcher)
	cfg.IntakeGroomDeadline = deadline
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)

	rec := igFileFeatureRec(t, s)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	// THE control assertion: the charter read was dialed even though the scan
	// ate the entire budget. It reads 0 under the sequential shape.
	if got := fetcher.fetchCalls(); got != 1 {
		t.Fatalf("charter fetched %d times, want exactly 1 — a scan that exhausts the budget must not prevent the charter read from being dialed at all", got)
	}
	resp := decodeWorkItem(t, rec)
	if resp.Intake == nil || !resp.Intake.Degraded {
		t.Fatalf("intake = %+v, want a degradation", resp.Intake)
	}
	if resp.Intake.DegradeReason != intakegroom.DegradeReasonBudgetExceeded {
		t.Errorf("degrade_reason = %q, want %q — the reason must name the read that actually failed",
			resp.Intake.DegradeReason, intakegroom.DegradeReasonBudgetExceeded)
	}
	igAssertDegradeLogged(t, sink, intakegroom.DegradeReasonBudgetExceeded)
}

// TestIntakeHook_PanickingCharterResolverStillFiles pins the CHARTER
// goroutine's own recover.
//
// COUNTERFACTUAL: delete the charter goroutine's `defer s.recoverIntakeRead(…)`
// and this test CRASHES THE TEST BINARY. A recover() in the frame that started
// a goroutine cannot catch that goroutine's panic (Go spec, "Handling panics"),
// so the hook's outer guard does not cover this at all — which is precisely why
// the concurrent shape needs one guard per goroutine.
func TestIntakeHook_PanickingCharterResolverStillFiles(t *testing.T) {
	p := igHealthyProvider(t)
	igInstallCharterConventions(t)
	cfg := igCharterConfigWith(&igFetcher{panicOnFetch: true})
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)
	igAssertDegraded(t, s, sink, func() bool { return p.called }, intakegroom.DegradeReasonHookPanic)
}

// TestIntakeHook_UnreachableAndUnparsableCharterDegradeDifferently is the
// criterion-2 property: a charter that was never READ and one that was read but
// carries no rubric are DIFFERENT operator problems and must be distinguishable
// from the filing alone.
//
// Both halves shared one degrade reason and one gap string before #2827 — the
// gap said "no rubric lines could be parsed from the charter" even for a
// document that was never fetched, sending an operator to inspect a parser that
// matches 19 rows against the committed charter.
//
// COUNTERFACTUAL: delete the `!c.Resolved` arms of ScoreFiling's gap switch and
// the gap-string inequality goes red; delete Evaluate's
// unresolved -> charter_unresolved mapping and the reason inequality goes red.
// Each half is constructed independently and neither calls the control in its
// own setup, so the RED lands on the behavioural assertion.
func TestIntakeHook_UnreachableAndUnparsableCharterDegradeDifferently(t *testing.T) {
	// Half 1: the declared charter does not exist at the pinned commit, so it
	// was never read.
	unreachable := func() *intakegroom.Signals {
		igHealthyProvider(t)
		igInstallCharterConventions(t)
		cfg := igCharterConfig("", true)
		igCaptureDegrades(&cfg)
		return igIntakeOf(t, New(cfg))
	}()

	// Half 2: the charter resolves and simply carries no rubric table. Seeded
	// BY CONSTRUCTION with a rubric-less fixture, not by calling the control.
	unparsable := func() *intakegroom.Signals {
		igHealthyProvider(t)
		igInstallCharterConventions(t)
		cfg := igCharterConfig(igCharterNoRubric, false)
		igCaptureDegrades(&cfg)
		return igIntakeOf(t, New(cfg))
	}()

	if unreachable.DegradeReason != intakegroom.DegradeReasonCharterUnresolved {
		t.Errorf("unreachable charter degrade_reason = %q, want %q",
			unreachable.DegradeReason, intakegroom.DegradeReasonCharterUnresolved)
	}
	if unparsable.DegradeReason != intakegroom.DegradeReasonCharterRubricUnparsed {
		t.Errorf("unparsable charter degrade_reason = %q, want %q",
			unparsable.DegradeReason, intakegroom.DegradeReasonCharterRubricUnparsed)
	}
	if unreachable.DegradeReason == unparsable.DegradeReason {
		t.Errorf("both halves report %q; a never-read charter and a rubric-less one are different operator problems",
			unreachable.DegradeReason)
	}

	unreachableGap := unreachable.Score.CharterGap
	unparsableGap := unparsable.Score.CharterGap
	if unreachableGap == "" || unparsableGap == "" {
		t.Fatalf("a gap is a finding: unreachable=%q unparsable=%q", unreachableGap, unparsableGap)
	}
	if unreachableGap == unparsableGap {
		t.Fatalf("both halves report the SAME charter gap %q; the filing cannot distinguish a charter that was never read from one that carries no rubric", unreachableGap)
	}
	// Each gap must name the read that actually failed, not the other one.
	if !strings.Contains(unreachableGap, "was not read") {
		t.Errorf("unreachable gap = %q, want it to name the READ that did not happen", unreachableGap)
	}
	if strings.Contains(unreachableGap, "could not be parsed") || strings.Contains(unreachableGap, "no rubric lines could be parsed") {
		t.Errorf("unreachable gap = %q blames the PARSER for a document that was never fetched — the #2827 defect", unreachableGap)
	}
	if !strings.Contains(unparsableGap, "no rubric lines could be parsed") {
		t.Errorf("unparsable gap = %q, want it to name the PARSE", unparsableGap)
	}
	if strings.Contains(unparsableGap, "was not read") {
		t.Errorf("unparsable gap = %q says the charter was not read, but it was", unparsableGap)
	}
	t.Logf("DISTINCT gaps:\n  unreachable: %s\n  unparsable:  %s", unreachableGap, unparsableGap)
}

// igIntakeOf files the standard work item against s and returns the intake
// signals from the 201, failing if the filing did not succeed.
func igIntakeOf(t *testing.T, s *Server) *intakegroom.Signals {
	t.Helper()
	rec := igFileFeatureRec(t, s)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	resp := decodeWorkItem(t, rec)
	if resp.Intake == nil {
		t.Fatalf("no intake object on the 201 (body=%s)", rec.Body.String())
	}
	return resp.Intake
}

// TestIntakeHook_ZeroDeadlineConfigUsesTheShippedDefault pins the
// zero-value-means-default contract on Config.IntakeGroomDeadline.
//
// The field is a test seam, and every production construction site leaves it
// zero. If a future edit made the zero value mean "no timeout", every one of
// those sites would silently lose the hook's budget and nothing else in this
// file would catch it: the tests that assert the budget all SET the field.
//
// So this one deliberately does not set it, wedges the reader past the shipped
// default, and asserts the filing is still bounded by that default.
func TestIntakeHook_ZeroDeadlineConfigUsesTheShippedDefault(t *testing.T) {
	wedge := timescale.D(20 * time.Second)
	elapsedBound := intakegroom.DefaultDeadline + timescale.D(2*time.Second)
	if elapsedBound >= wedge {
		t.Fatalf("test is not discriminating: elapsedBound %s >= wedge %s", elapsedBound, wedge)
	}

	p := &igReadProvider{wedge: wedge}
	igRegisterReadProvider(t, p)
	igInstallCharterConventions(t)
	cfg := igCharterConfig(igCharterDoc, false)
	if cfg.IntakeGroomDeadline != 0 {
		t.Fatalf("fixture sets IntakeGroomDeadline = %s; this test must exercise the ZERO value", cfg.IntakeGroomDeadline)
	}
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)

	start := time.Now()
	rec := igFileFeatureRec(t, s)
	elapsed := time.Since(start)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if elapsed > elapsedBound {
		t.Errorf("filing took %s, want <= %s — a zero IntakeGroomDeadline must mean intakegroom.DefaultDeadline, not 'no timeout'", elapsed, elapsedBound)
	}
	resp := decodeWorkItem(t, rec)
	if resp.Intake == nil || resp.Intake.DegradeReason != intakegroom.DegradeReasonBudgetExceeded {
		t.Fatalf("intake = %+v, want a budget_exceeded degradation at the shipped default", resp.Intake)
	}
	if got, want := resp.Intake.DurationMS, intakegroom.DefaultDeadline.Milliseconds(); got < want {
		t.Errorf("duration_ms = %d, want >= %d — the read must have run to the SHIPPED default", got, want)
	}
	igAssertDegradeLogged(t, sink, intakegroom.DegradeReasonBudgetExceeded)
	t.Logf("MEASURED zero-config filing: elapsed=%s duration_ms=%d default=%s", elapsed, resp.Intake.DurationMS, intakegroom.DefaultDeadline)
}

// TestIntakeHook_ProductionReadPathCancelsInFlightAtDeadline is the assertion
// binding approval condition L1 requires: the hook's latency bound is
// CONDITIONAL on a cancellation-respecting reader, so the claim that the
// PRODUCTION path is one must be pinned behaviourally rather than asserted in
// prose.
//
// It replaces an earlier source-grep for `http.NewRequestWithContext` anywhere
// in githubclient. That grep was vacuous for this purpose: it stayed green as
// long as ANY non-test file in the package mentioned the constructor, even if
// the ListRepoIssues call chain stopped threading its context — which is
// exactly the regression the bound depends on not happening.
//
// So this drives the REAL production chains, with no fake in them — and since
// #2827 it covers BOTH seams, not only the list seam. Running the two reads
// concurrently EXTENDS the conditional latency bound to the charter read (under
// the sequential shape a budget-exhausting scan meant the charter read was
// never dialed, so its cooperativeness could not affect a filing), which makes
// that half a claim this test must pin rather than assume:
//
//	the candidate seam:
//	  workmgmt/github.Provider.ListWorkItems  (the reader the hook resolves)
//	    -> githubclient.Client.ListRepoIssues (the GraphQL enumeration)
//	      -> net/http over a real TCP connection
//
//	the charter seam:
//	  repodoc.Resolver.Resolve                (the resolver the hook dials)
//	    -> forge/github.Forge.FetchFile
//	      -> githubclient.Client.GetFile      (the contents read)
//	        -> net/http over a real TCP connection
//
// The charter case pins its base ref to a 40-hex commit so repodoc skips the
// branch resolution and the hanging request IS the document read — the hop the
// hook's charter budget is actually spent in.
//
// Each runs against an HTTP server that HANGS, and asserts all three observable
// consequences of a context-threaded request:
//
//  1. the call returns at the caller's deadline, not at the hang;
//  2. the error is context.DeadlineExceeded, so a caller can classify it (the
//     hook maps exactly this onto budget_exceeded); and
//  3. the SERVER saw its in-flight request cancelled — the discriminating
//     assertion. A request built with a background context would leave the
//     server blocked until its own hang timer, so the server's own view is the
//     only direct evidence the caller's deadline reached the wire.
//
// If a future edit built the request without the context, (1) and (2) fail on
// the hang and (3) reports a live request instead of a cancelled one.
func TestIntakeHook_ProductionReadPathCancelsInFlightAtDeadline(t *testing.T) {
	// Every deadline-competing duration derives from one timescale factor so
	// the discrimination ratios hold on a loaded runner (AGENTS.md / #1984).
	deadline := timescale.D(500 * time.Millisecond)
	elapsedBound := timescale.D(4 * time.Second)
	hang := timescale.D(30 * time.Second)
	if elapsedBound <= deadline || hang <= elapsedBound {
		t.Fatalf("test is not discriminating: deadline %s, bound %s, hang %s", deadline, elapsedBound, hang)
	}

	seams := []struct {
		name string
		// dial drives the real production chain for one seam against baseURL
		// under ctx, returning the error the hook would classify.
		dial func(ctx context.Context, client *githubclient.Client) error
	}{
		{
			name: "candidate scan seam",
			dial: func(ctx context.Context, client *githubclient.Client) error {
				page, err := workmgmtgithub.New(client).ListWorkItems(ctx, workmgmt.ListWorkItemsRequest{
					Target: workmgmt.Target{
						Repo:  workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"},
						Scope: forge.FromGitHubInstallationID(7),
					},
					IncludeClosed: true,
					Newest:        true,
					MaxScanned:    intakegroom.DefaultMaxScanned,
				})
				if err == nil {
					return fmt.Errorf("ListWorkItems returned page %+v and no error against a hanging server", page)
				}
				return err
			},
		},
		{
			// The seam concurrency newly exposed: before #2827 a
			// budget-exhausting scan meant this read was never dialed at all.
			name: "charter document seam",
			dial: func(ctx context.Context, client *githubclient.Client) error {
				resolver := &repodoc.Resolver{Fetcher: forgegithub.New(client)}
				doc, err := resolver.Resolve(ctx, repodoc.Request{
					Repo:  forge.RepoRef{Owner: "kuhlman-labs", Name: "fishhawk"},
					Scope: forge.FromGitHubInstallationID(7),
					// A 40-hex base ref is already pinned, so repodoc skips
					// GetBranchSHA and the hanging request IS the document read.
					BaseRef: igCommit,
					Declaration: repodoc.Declaration{
						Path:            igCharterPath,
						DeclarationSite: intakeCharterDeclarationSite,
					},
				})
				if err == nil {
					return fmt.Errorf("Resolve returned document %+v and no error against a hanging server", doc)
				}
				return err
			},
		},
	}

	for _, seam := range seams {
		t.Run(seam.name, func(t *testing.T) {
			// serverSawCancel is buffered so the handler never blocks on a test
			// that has already failed and stopped reading.
			serverSawCancel := make(chan bool, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				// Drain the request body FIRST. net/http only starts the
				// background read that detects a client disconnect — and
				// therefore only cancels r.Context() — once the request body
				// has hit EOF. A handler that blocks without reading its body
				// never observes the cancellation, and this test would report a
				// false negative about the client.
				_, _ = io.Copy(io.Discard, r.Body)
				select {
				case <-r.Context().Done():
					serverSawCancel <- true
				case <-time.After(hang):
					// Reaching here means the caller's deadline never reached
					// the wire: the request outlived the deadline by the whole
					// hang.
					serverSawCancel <- false
				}
			}))
			defer srv.Close()

			// The HTTP client's OWN timeout is set beyond the hang
			// deliberately. If it were tighter it would bound the call by
			// itself and this test would pass whether or not the context was
			// threaded — the transport-timeout version of the "unreachable
			// address" trap.
			client := &githubclient.Client{
				BaseURL: srv.URL,
				Tokens:  &fakeTokenProvider{tok: "ghs_intake"},
				HTTP:    &http.Client{Timeout: hang * 2},
			}

			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			start := time.Now()
			err := seam.dial(ctx, client)
			elapsed := time.Since(start)

			if err == nil {
				t.Fatal("the production read returned no error against a hanging server")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("error = %v, want one that unwraps to context.DeadlineExceeded so the hook can classify it as budget_exceeded", err)
			}
			if elapsed > elapsedBound {
				t.Errorf("the read took %s, want <= %s — the supplied deadline did not bound the production read", elapsed, elapsedBound)
			}
			select {
			case cancelled := <-serverSawCancel:
				if !cancelled {
					t.Error("the server's in-flight request was NOT cancelled at the caller's deadline; the read is not cancellation-cooperative and the hook's latency bound does not hold")
				}
			case <-time.After(elapsedBound):
				t.Error("the server never reported on its in-flight request; cancellation did not reach the wire")
			}
			t.Logf("MEASURED production read cancellation (%s): deadline=%s elapsed=%s bound=%s hang=%s err=%v",
				seam.name, deadline, elapsed, elapsedBound, hang, err)
		})
	}
}

// TestIntakeHook_DegradedFilingBodyIsUnchanged pins the blast-radius claim: a
// degraded hook leaves the filed body BYTE-IDENTICAL to what it would have been
// without the feature. It is what keeps every existing body-asserting test
// green, and it is asserted rather than assumed.
func TestIntakeHook_DegradedFilingBodyIsUnchanged(t *testing.T) {
	// Baseline: a File-only provider with the seams unwired — grooming cannot
	// run at all.
	base := &fakeWorkProvider{}
	registerFakeProvider(t, base)
	installConventions(t, chConventionsWithoutCharter(), nil)
	s := New(Config{})
	if rec := igFileFeatureRec(t, s); rec.Code != http.StatusCreated {
		t.Fatalf("baseline status = %d", rec.Code)
	}
	baselineBody := base.captured.Item.Body

	// Same filing, with the reader wired but erroring: still degraded, so the
	// body must not have moved.
	p := &igReadProvider{listErr: errors.New("forge refused")}
	igRegisterReadProvider(t, p)
	igInstallCharterConventions(t)
	s2 := New(igCharterConfig(igCharterDoc, false))
	if rec := igFileFeatureRec(t, s2); rec.Code != http.StatusCreated {
		t.Fatalf("degraded status = %d", rec.Code)
	}
	if p.captured.Item.Body != baselineBody {
		t.Errorf("a degraded hook changed the filed body:\n got: %q\nwant: %q", p.captured.Item.Body, baselineBody)
	}
	if strings.Contains(p.captured.Item.Body, intakegroom.MarkerPrefix) {
		t.Error("a degraded filing carries an intake marker; the no-op render did not hold")
	}
}

// igFileFeatureRec POSTs the standard filing used across these tests.
func igFileFeatureRec(t *testing.T, s *Server) *httptest.ResponseRecorder {
	t.Helper()
	return fileWorkItem(t, s, workItemRequest{
		Repo:      "kuhlman-labs/fishhawk",
		Type:      "chore",
		Summary:   "Add the widget endpoint",
		TitleVars: map[string]string{"epic": "22", "n": "5"},
	}, "github:operator")
}

// TestIntakeHook_AuditCarriesIntakeSummary pins the audit surface: the compact
// intake summary rides inside the EXISTING work_item_filed payload rather than
// a new category.
func TestIntakeHook_AuditCarriesIntakeSummary(t *testing.T) {
	igHealthyProvider(t)
	igInstallCharterConventions(t)

	au := newAuditFake()
	rr := newPromptRunRepo()
	runID := uuid.New()
	inst := int64(99)
	rr.getRuns[runID] = &run.Run{
		ID:             runID,
		Repo:           "kuhlman-labs/fishhawk",
		State:          run.StateRunning,
		InstallationID: &inst,
	}
	cfg := igCharterConfig(igCharterDoc, false)
	cfg.AuditRepo = au
	cfg.RunRepo = rr
	s := New(cfg)

	rec := fileWorkItem(t, s, workItemRequest{
		Repo:      "kuhlman-labs/fishhawk",
		Type:      "chore",
		Summary:   "Add the widget endpoint",
		TitleVars: map[string]string{"epic": "22", "n": "5"},
		RunID:     runID.String(),
	}, "mcp:run:"+runID.String())
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}

	au.mu.Lock()
	defer au.mu.Unlock()
	var payload map[string]any
	var found bool
	for _, e := range au.appended {
		if e.Category != categoryWorkItemFiled {
			continue
		}
		found = true
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("decode audit payload: %v", err)
		}
	}
	if !found {
		t.Fatal("no work_item_filed audit entry")
	}
	intake, ok := payload["intake"].(map[string]any)
	if !ok {
		t.Fatalf("audit payload carries no intake summary: %v", payload)
	}
	if intake["duplicate_count"] == nil || intake["top_duplicate_number"] == nil {
		t.Errorf("intake summary missing duplicate fields: %v", intake)
	}
	if intake["cited_rubric_ids"] == nil {
		t.Errorf("intake summary missing cited_rubric_ids: %v", intake)
	}
	// #3774: derives_from is a key inside this same payload, present only when
	// the filer declared source refs, so an ordinary filing's summary is
	// unchanged. (The populated case is pinned on the shared core's returned
	// signals by TestIntakeHook_SourceRefsExcludedFromDuplicates.)
	if _, present := intake["derives_from"]; present {
		t.Errorf("an ordinary filing's intake summary carries derives_from: %v", intake)
	}
}

// TestDeferConcern_IntakeSignalsRenderedThroughSharedCore is binding approval
// condition L5: the SECONDARY (non-HTTP-filing) call sites get intake grooming
// for free by sharing applyAndFileWorkItem's core, and they discard the
// returned Signals.
//
// Without this, that "for free" claim is unpinned — a later change that
// special-cased one site (running the hook only on the HTTP handler, say)
// would redden nothing at all. So this drives the DEFER-CONCERN path end to
// end under a healthy reader and asserts the OBSERVABLE consequence: the
// follow-up issue that path filed carries the rendered advisory section and a
// parseable marker, exactly as an HTTP filing does.
//
// It reads the body the provider received rather than the response, because
// the defer path never surfaces the signals — the shared-core claim is about
// what LANDS on the issue, not about what any caller returns.
func TestDeferConcern_IntakeSignalsRenderedThroughSharedCore(t *testing.T) {
	s, repo, _, cr, _ := deferServer(t)

	// Swap in a reader-capable provider so the hook can enumerate a window.
	// The candidate duplicates the concern's own follow-up title.
	p := &igReadProvider{items: []workmgmt.WorkItemRecord{
		{Number: 4711, Title: "[E22.9] Flush the buffer on shutdown", URL: "https://example.test/4711"},
	}}
	igRegisterReadProvider(t, p)
	igInstallCharterConventions(t)
	s.cfg.DocumentResolver = &repodoc.Resolver{Fetcher: &igFetcher{content: igCharterDoc}, Commits: igCommits{}}
	s.cfg.DocumentBaseRef = func(context.Context, forge.RepoRef) (string, error) { return igBranch, nil }

	runID, stageID := uuid.New(), uuid.New()
	seedDeferRun(repo, runID)
	row := seedConcernRow(t, cr, runID, stageID, concern.StageKindImplement, 100, "flush the buffer on shutdown")

	w := postDefer(t, s, row.ID.String(), deferConcernRequest{
		ParentEpic: "#389",
		N:          "9",
	}, withAuth)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}

	if !p.called {
		t.Fatal("the defer path did not reach the provider")
	}
	body := p.captured.Item.Body
	if !strings.Contains(body, intakegroom.SectionHeading) {
		t.Fatalf("the defer-filed follow-up carries no advisory section; the shared-core claim does not hold:\n%s", body)
	}
	parsed, ok := intakegroom.ParseBody(body)
	if !ok {
		t.Fatalf("the defer-filed follow-up carries no parseable intake marker:\n%s", body)
	}
	if len(parsed.Duplicates) == 0 || parsed.Duplicates[0].Number != 4711 {
		t.Errorf("defer-path duplicates = %+v, want #4711", parsed.Duplicates)
	}
	if parsed.Degraded {
		t.Errorf("defer-path grooming degraded (%s), want a healthy hook", parsed.DegradeReason)
	}
}

// ---------------------------------------------------------------------------
// Source refs (#3774 / E81.4): a draft's own source items are excluded from its
// duplicate candidates and reported as derives_from instead.
// ---------------------------------------------------------------------------

// igSourceRefProvider is a reader whose window holds the draft's SOURCE item
// #1234 (a near-identical title whose body differs from the draft's, so the
// self-match guard cannot be what keeps it out), an UNRELATED near-duplicate
// #1240, and an epic candidate.
func igSourceRefProvider(t *testing.T) *igReadProvider {
	t.Helper()
	p := &igReadProvider{
		items: []workmgmt.WorkItemRecord{
			{Number: 1234, Title: "[E22.4] Add the widget endpoint", Body: "the source item's own body", URL: "https://example.test/1234", Labels: []string{"type:chore", "area:backend"}},
			{Number: 1240, Title: "Widget endpoint pagination", URL: "https://example.test/1240", Labels: []string{"type:chore"}},
			{Number: 22, Title: "[E22] Widget platform", URL: "https://example.test/22", Labels: []string{"epic", "area:backend"}},
		},
	}
	igRegisterReadProvider(t, p)
	return p
}

// igApplyWithSourceRefs drives the SHARED filing core directly — the path every
// filing entry point reaches — with FilingRequest.SourceRefs set, and returns
// the signals the hook derived. It goes below the HTTP handler deliberately:
// this slice threads SourceRefs from the FilingRequest into the hook, and the
// wire field that fills it from a request body is the filing prelude's.
func igApplyWithSourceRefs(t *testing.T, s *Server, refs []string) *intakegroom.Signals {
	t.Helper()
	conv := workmgmt.Default()
	conv.Charter = &workmgmt.Charter{Path: igCharterPath}
	target := workmgmt.Target{
		Repo:    workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"},
		Project: conv.Project,
	}
	_, created, werr, signals := s.applyAndFileWorkItemWithIntake(context.Background(), workmgmt.FilingRequest{
		Type:       "chore",
		Summary:    "Add the widget endpoint",
		Body:       "A draft written from #1234.",
		TitleVars:  map[string]string{"epic": "22", "n": "5"},
		SourceRefs: refs,
	}, conv, target, "kuhlman-labs", "fishhawk")
	if werr != nil {
		t.Fatalf("filing core refused: %d %s %s", werr.status, werr.code, werr.msg)
	}
	if created == nil || signals == nil {
		t.Fatalf("filing core returned created=%v signals=%v, want both", created, signals)
	}
	return signals
}

// TestIntakeHook_SourceRefsExcludedFromDuplicates is the server-side vehicle
// for the SourceRefs -> Filing.SourceNumbers threading in intakeFilingFor:
// with it deleted, #1234 is scored like any other candidate and is reported as
// the draft's top duplicate.
func TestIntakeHook_SourceRefsExcludedFromDuplicates(t *testing.T) {
	p := igSourceRefProvider(t)
	s := New(igCharterConfig(igCharterDoc, false))

	signals := igApplyWithSourceRefs(t, s, []string{"#1234"})

	if signals.Degraded {
		t.Fatalf("intake degraded (%s), want a healthy hook", signals.DegradeReason)
	}
	for _, d := range signals.Duplicates {
		if d.Number == 1234 {
			t.Fatalf("the declared source #1234 was reported as a duplicate: %+v", signals.Duplicates)
		}
	}
	if len(signals.Duplicates) == 0 || signals.Duplicates[0].Number != 1240 {
		t.Errorf("the unrelated near-duplicate #1240 must still be reported, got %+v", signals.Duplicates)
	}
	want := intakegroom.SourceItem{Number: 1234, Title: "[E22.4] Add the widget endpoint", URL: "https://example.test/1234", InWindow: true}
	if len(signals.DerivesFrom) != 1 || signals.DerivesFrom[0] != want {
		t.Fatalf("derives_from = %+v, want [%+v]", signals.DerivesFrom, want)
	}

	// The body the PROVIDER received renders the block and a marker that
	// round-trips with derives_from intact.
	if !p.called {
		t.Fatal("provider was not called")
	}
	body := p.captured.Item.Body
	for _, frag := range []string{"**Derives from**", "- #1234 [E22.4] Add the widget endpoint\n"} {
		if !strings.Contains(body, frag) {
			t.Errorf("filed body is missing %q:\n%s", frag, body)
		}
	}
	parsed, ok := intakegroom.ParseBody(body)
	if !ok {
		t.Fatalf("hidden marker did not round-trip out of the filed body:\n%s", body)
	}
	if len(parsed.DerivesFrom) != 1 || parsed.DerivesFrom[0] != want {
		t.Errorf("marker derives_from = %+v, want [%+v]", parsed.DerivesFrom, want)
	}

	// The work_item_filed audit summary carries the source numbers.
	if got, ok := intakeAuditSummary(*signals)["derives_from"].([]int); !ok || len(got) != 1 || got[0] != 1234 {
		t.Errorf("audit summary derives_from = %v, want [1234]", intakeAuditSummary(*signals)["derives_from"])
	}

	// Control: the SAME filing without source refs reports #1234 as its top
	// duplicate — so the exclusion above is the refs' doing, not the fixture's.
	p2 := igSourceRefProvider(t)
	without := igApplyWithSourceRefs(t, New(igCharterConfig(igCharterDoc, false)), nil)
	if len(without.Duplicates) == 0 || without.Duplicates[0].Number != 1234 {
		t.Fatalf("control: without source refs #1234 must be the top duplicate, got %+v", without.Duplicates)
	}
	if without.DerivesFrom != nil || strings.Contains(p2.captured.Item.Body, "**Derives from**") {
		t.Errorf("control: a filing without source refs reports derives_from %+v", without.DerivesFrom)
	}
	if _, present := intakeAuditSummary(*without)["derives_from"]; present {
		t.Error("control: an ordinary filing's audit summary gained a derives_from key")
	}
}

// TestIntakeHook_DegradedScanStillReportsDerivesFrom pins the degraded-scan
// branch: the scan failed, so nothing can be resolved against a window, but
// the declared provenance is still reported (number-only, in_window false) and
// the filed body stays byte-identical (derives_from is not a finding).
func TestIntakeHook_DegradedScanStillReportsDerivesFrom(t *testing.T) {
	p := &igReadProvider{listErr: errors.New("forge refused the read")}
	igRegisterReadProvider(t, p)
	cfg := igCharterConfig(igCharterDoc, false)
	sink := igCaptureDegrades(&cfg)
	s := New(cfg)

	signals := igApplyWithSourceRefs(t, s, []string{"#1234", "77"})

	if !signals.Degraded || signals.DegradeReason != intakegroom.DegradeReasonReaderError {
		t.Fatalf("intake = degraded %v / %q, want reader_error", signals.Degraded, signals.DegradeReason)
	}
	igAssertDegradeLogged(t, sink, intakegroom.DegradeReasonReaderError)
	want := []intakegroom.SourceItem{{Number: 1234}, {Number: 77}}
	if len(signals.DerivesFrom) != len(want) || signals.DerivesFrom[0] != want[0] || signals.DerivesFrom[1] != want[1] {
		t.Fatalf("degraded derives_from = %+v, want number-only %+v", signals.DerivesFrom, want)
	}
	if strings.Contains(p.captured.Item.Body, intakegroom.MarkerPrefix) || strings.Contains(p.captured.Item.Body, "**Derives from**") {
		t.Errorf("a degraded filing's body changed:\n%s", p.captured.Item.Body)
	}
	summary := intakeAuditSummary(*signals)
	if got, ok := summary["derives_from"].([]int); !ok || len(got) != 2 || got[0] != 1234 || got[1] != 77 {
		t.Errorf("degraded audit summary derives_from = %v, want [1234 77]", summary["derives_from"])
	}
	if summary["degrade_reason"] != string(intakegroom.DegradeReasonReaderError) {
		t.Errorf("degraded audit summary lost its reason: %v", summary)
	}
}

// TestIntakeFilingFor_MapsSourceRefs pins the adapter both ways: well-formed
// refs become SourceNumbers, and a malformed list yields NONE (the adapter is
// total, like the hook; refusing a malformed ref is the filing core's job).
func TestIntakeFilingFor_MapsSourceRefs(t *testing.T) {
	t.Parallel()
	item := workmgmt.WorkItem{Title: "t", Body: "b"}

	ok := intakeFilingFor(workmgmt.FilingRequest{SourceRefs: []string{"#12", " 7 ", "12"}}, item)
	if len(ok.SourceNumbers) != 2 || ok.SourceNumbers[0] != 12 || ok.SourceNumbers[1] != 7 {
		t.Errorf("SourceNumbers = %v, want [12 7]", ok.SourceNumbers)
	}

	bad := intakeFilingFor(workmgmt.FilingRequest{SourceRefs: []string{"#12", "o/r#3"}}, item)
	if bad.SourceNumbers != nil {
		t.Errorf("a malformed ref list must yield no source numbers, got %v", bad.SourceNumbers)
	}

	if none := intakeFilingFor(workmgmt.FilingRequest{}, item); none.SourceNumbers != nil {
		t.Errorf("no refs must yield no source numbers, got %v", none.SourceNumbers)
	}
}

// igCharterWithNonGoals carries both the rubric table and §3 non-goal
// bullets, so one read can be checked for both.
const igCharterWithNonGoals = igCharterDoc + `
## 3. Non-goals

- **N1 — Not a coding agent.** It orchestrates them.
- **N2 — Not a tracker.** Prose that mentions N1 does not parse.
`

// igCharterTarget is the target the direct charter-read tests resolve against.
func igCharterTarget() workmgmt.Target {
	return workmgmt.Target{Repo: workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"}}
}

// igCharterConv returns conventions declaring the fixture charter path.
func igCharterConv() workmgmt.Conventions {
	conv := workmgmt.Default()
	conv.Charter = &workmgmt.Charter{Path: igCharterPath}
	return conv
}

// TestIntakeCharter_CarriesNonGoals: a resolved charter carries its non-goal
// ids parsed from the SAME document as its rubric, through both the core and
// the logging wrapper.
func TestIntakeCharter_CarriesNonGoals(t *testing.T) {
	t.Parallel()
	s := New(igCharterConfig(igCharterWithNonGoals, false))
	ctx := context.Background()

	core, reason, detail := s.resolveCharterDocument(ctx, igCharterConv(), igCharterTarget())
	if reason != "" || detail != "" {
		t.Fatalf("clean read reported reason=%q detail=%q", reason, detail)
	}
	wrapped, wreason := s.intakeCharter(ctx, igCharterConv(), igCharterTarget())
	if wreason != "" {
		t.Fatalf("intakeCharter reason = %q, want a clean read", wreason)
	}
	for name, c := range map[string]intakegroom.Charter{"core": core, "wrapper": wrapped} {
		if !c.Resolved || c.Path != igCharterPath || c.ContentHash == "" {
			t.Errorf("%s: charter = %+v, want a resolved read of %s with a content hash", name, c, igCharterPath)
		}
		if got := strings.Join(c.NonGoals.IDs(), ","); got != "N1,N2" {
			t.Errorf("%s: NonGoals = %s, want N1,N2", name, got)
		}
		if got := c.NonGoals.Quote("N1"); got != "Not a coding agent." {
			t.Errorf("%s: Quote(N1) = %q", name, got)
		}
		if got := strings.Join(c.RubricIDs.IDs(), ","); got != "V1,S2,S4,U4" {
			t.Errorf("%s: RubricIDs = %s, want V1,S2,S4,U4", name, got)
		}
	}
}

// TestResolveCharterDocument_LogFree pins the split: for EVERY degradation the
// core returns the reason and a non-empty detail and logs NOTHING, while the
// intakeCharter wrapper logs exactly that reason and detail under the intake
// message — the behaviour every TestIntakeHook_* degrade test already relies on.
// A clean read logs nothing from either.
func TestResolveCharterDocument_LogFree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		conv workmgmt.Conventions
		cfg  func() Config
		want intakegroom.DegradeReason
	}{
		{"charter undeclared", chConventionsWithoutCharter(), func() Config { return igCharterConfig(igCharterDoc, false) }, intakegroom.DegradeReasonCharterUndeclared},
		{"seam unwired", igCharterConv(), func() Config { return Config{} }, intakegroom.DegradeReasonSeamUnwired},
		{"base ref fails", igCharterConv(), func() Config {
			cfg := igCharterConfig(igCharterDoc, false)
			cfg.DocumentBaseRef = func(context.Context, forge.RepoRef) (string, error) { return "", errors.New("forge unreachable") }
			return cfg
		}, intakegroom.DegradeReasonCharterUnresolved},
		{"base ref empty", igCharterConv(), func() Config {
			cfg := igCharterConfig(igCharterDoc, false)
			cfg.DocumentBaseRef = func(context.Context, forge.RepoRef) (string, error) { return " ", nil }
			return cfg
		}, intakegroom.DegradeReasonCharterUnresolved},
		{"scope fails", igCharterConv(), func() Config {
			cfg := igCharterConfig(igCharterDoc, false)
			cfg.DocumentScope = func(context.Context, forge.RepoRef) (forge.CredentialScope, error) {
				return forge.CredentialScope{}, errors.New("no installation")
			}
			return cfg
		}, intakegroom.DegradeReasonCharterUnresolved},
		{"document missing", igCharterConv(), func() Config { return igCharterConfig("", true) }, intakegroom.DegradeReasonCharterUnresolved},
		{"rubric unparsed", igCharterConv(), func() Config { return igCharterConfig(igCharterNoRubric, false) }, intakegroom.DegradeReasonCharterRubricUnparsed},
		{"clean read", igCharterConv(), func() Config { return igCharterConfig(igCharterDoc, false) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg()
			sink := igCaptureDegrades(&cfg)
			s := New(cfg)
			ctx := context.Background()

			_, reason, detail := s.resolveCharterDocument(ctx, tc.conv, igCharterTarget())
			if reason != tc.want {
				t.Fatalf("core reason = %q, want %q", reason, tc.want)
			}
			if (detail == "") != (tc.want == "") {
				t.Fatalf("core detail = %q for reason %q: a degradation needs its cause, a clean read none", detail, reason)
			}
			if recs := sink.snapshot(); len(recs) != 0 {
				t.Fatalf("resolveCharterDocument logged %d record(s), want none (it is the log-free core): %+v", len(recs), recs)
			}

			_, wreason := s.intakeCharter(ctx, tc.conv, igCharterTarget())
			if wreason != tc.want {
				t.Fatalf("wrapper reason = %q, want %q", wreason, tc.want)
			}
			recs := sink.snapshot()
			if tc.want == "" {
				if len(recs) != 0 {
					t.Fatalf("a clean read logged %+v", recs)
				}
				return
			}
			if len(recs) != 1 {
				t.Fatalf("wrapper logged %d record(s), want exactly 1: %+v", len(recs), recs)
			}
			igAssertDegradeLogged(t, sink, tc.want)
			if recs[0].detail != detail {
				t.Errorf("wrapper logged detail %q, want the core's %q", recs[0].detail, detail)
			}
		})
	}
}
