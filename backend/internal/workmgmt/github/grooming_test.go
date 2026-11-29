package github

// Tests for the optional workmgmt.GroomingMutator capability (E54.5 / #2237).
//
// Structure mirrors reader_test.go: the per-kind dispatch table asserting the
// forge calls each kind emits, ONE behavioral test per defensive branch
// (each asserting the TYPED error AND that nothing was written), and a
// CROSS-BOUNDARY test driving the REAL workmgmt.ApplyGrooming core through the
// REAL *Provider over a REAL *githubclient.Client against an httptest forge.
//
// Every assertion reads COMMITTED STATE — which calls the fake or the fixture
// server actually received — rather than the returned error alone, because a
// containment check that fired and a mutation that silently did nothing return
// the same envelope.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
)

// groomingStates is the canonical -> board-option map the grooming tests
// resolve through. It carries Up Next, which canonicalStates does not, because
// the icebox expected-source set is {backlog, up_next}.
var groomingStates = map[string]string{
	workmgmt.CanonicalStateBacklog:    "Backlog",
	workmgmt.CanonicalStateUpNext:     "Up Next",
	workmgmt.CanonicalStateInProgress: "In Progress",
	workmgmt.CanonicalStateInReview:   "In Review",
	workmgmt.CanonicalStateBlocked:    "Blocked",
	workmgmt.CanonicalStateDone:       "Done",
}

// groomingBoardOptions is the fixture board: every canonical column plus the
// Icebox column an icebox move targets.
var groomingBoardOptions = map[string]string{
	"Backlog": "OPT_BACKLOG", "Up Next": "OPT_UPNEXT", "In Progress": "OPT_IP",
	"In Review": "OPT_IR", "Blocked": "OPT_BLOCKED", "Done": "OPT_DONE",
	"Icebox": "OPT_ICEBOX", "3": "OPT_RANK_3", "P1": "OPT_P1", "5": "OPT_EST_5",
}

// groomingAPI returns a fakeAPI primed for a grooming mutation: the board
// resolves with a projects token configured, the issue resolves to a node id,
// and its card sits at currentStatus.
func groomingAPI(currentStatus string, onBoard bool) *fakeAPI {
	return &fakeAPI{
		parentNode: "ISSUE_NODE",
		// DISTINCT ids for the child (#2237) and the parent epic (#1437), so
		// the epic-link direction assertion has something to discriminate on:
		// with one shared id, swapping AddSubIssue's parent and child
		// arguments would satisfy every assertion (#2237 review).
		nodeIDs:                 map[int]string{2237: "CHILD_NODE", 1437: "PARENT_EPIC_NODE"},
		meta:                    &githubclient.ProjectMeta{ProjectID: "PROJ", FieldID: "FIELD", StatusOptions: groomingBoardOptions},
		itemStatus:              &githubclient.ProjectItemStatus{OnBoard: onBoard, ItemID: "ITEM", Status: currentStatus},
		itemID:                  "ITEM",
		projectsTokenConfigured: true,
		getIssues: map[int]*githubclient.Issue{
			2237: {Number: 2237, Title: "t", Body: "## Summary\n\nbody", State: "open", Labels: []string{"type:feature"}},
		},
	}
}

// groomingRequest builds a cleared mutation request for kind against #2237.
func groomingRequest(kind workmgmt.GroomingMutationKind, after workmgmt.GroomingValue) workmgmt.GroomingMutationRequest {
	return workmgmt.GroomingMutationRequest{
		Target: workmgmt.Target{
			Scope:   forge.FromGitHubInstallationID(99),
			Repo:    workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"},
			Project: &workmgmt.Project{Owner: "kuhlman-labs", OwnerType: "user", Number: 7},
		},
		EntryID: "hygiene:github:kuhlman-labs/fishhawk%232237:x",
		Kind:    kind,
		ItemRef: "#2237",
		After:   after,
		States:  groomingStates,
	}
}

// ---------------------------------------------------------------------------
// Per-kind dispatch
// ---------------------------------------------------------------------------

// TestApplyGroomingMutation_LabelSetUsesTheAdditiveEndpoint is the
// lost-update guard (#2237 review). The label write must go through
// AddIssueLabels (POST .../labels), which merges SERVER-SIDE, and must NOT go
// through a read-union-PATCH — the payload therefore carries ONLY the new
// label, never the full set.
//
// Two committed-state assertions carry it: the additive call was made with
// exactly the added label, and ZERO UpdateIssue PATCHes were sent. A provider
// that reverted to the union PATCH fails the second even though its final
// label set would look identical in a single-writer test.
func TestApplyGroomingMutation_LabelSetUsesTheAdditiveEndpoint(t *testing.T) {
	api := groomingAPI("Backlog", true)
	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{"area:backend"}}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Applied {
		t.Fatalf("result = %+v, want applied", res)
	}
	if len(api.addLabelsCalls) != 1 {
		t.Fatalf("AddIssueLabels calls = %d, want 1", len(api.addLabelsCalls))
	}
	call := api.addLabelsCalls[0]
	if call.number != 2237 {
		t.Errorf("number = %d, want 2237", call.number)
	}
	// ONLY the added label. A union payload here would mean the caller is
	// still transmitting the whole set, which is the clobbering shape.
	if got := strings.Join(call.labels, ","); got != "area:backend" {
		t.Errorf("labels sent = %q, want ONLY the added area:backend — a union payload is the lost-update shape", got)
	}
	if len(api.updateIssueCalls) != 0 {
		t.Errorf("a label mutation sent %d wholesale UpdateIssue PATCH(es): %+v",
			len(api.updateIssueCalls), api.updateIssueCalls)
	}
	if got := strings.Join(res.Observed.List, ","); got != "type:feature" {
		t.Errorf("Observed = %v, want the pre-write label set", res.Observed.List)
	}
}

// concurrentLabelAPI models the two candidate write shapes over one mutable
// label set, with a BARRIER that forces both racers to complete their reads
// before either writes — the interleaving that produces a lost update, made
// deterministic instead of hoped for.
//
//   - AddIssueLabels UNIONS into the stored set (GitHub's server-side merge).
//   - UpdateIssue REPLACES it (GitHub's PATCH semantics).
//
// Both are modelled so the test discriminates: the additive path keeps both
// racers' labels, the replacing path keeps only the last writer's union.
type concurrentLabelAPI struct {
	*fakeAPI
	mu      sync.Mutex
	labels  []string
	barrier *sync.WaitGroup
}

func (c *concurrentLabelAPI) GetIssue(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef,
	number int) (*githubclient.Issue, error) {
	c.mu.Lock()
	snapshot := append([]string(nil), c.labels...)
	c.mu.Unlock()
	// Both racers read BEFORE either writes. Without this the test would pass
	// under either shape whenever the goroutines happened to serialize.
	c.barrier.Done()
	c.barrier.Wait()
	return &githubclient.Issue{Number: number, State: "open", Labels: snapshot}, nil
}

func (c *concurrentLabelAPI) AddIssueLabels(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef,
	_ int, labels []string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range labels {
		if !slices.Contains(c.labels, l) {
			c.labels = append(c.labels, l)
		}
	}
	return append([]string(nil), c.labels...), nil
}

func (c *concurrentLabelAPI) UpdateIssue(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef,
	number int, p githubclient.UpdateIssueParams) (*githubclient.Issue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.Labels != nil {
		c.labels = append([]string(nil), *p.Labels...)
	}
	return &githubclient.Issue{Number: number, Labels: append([]string(nil), c.labels...)}, nil
}

func (c *concurrentLabelAPI) current() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.labels...)
}

// TestApplyGroomingMutation_CompetingLabelAddsBothSurvive is the concurrency
// control the review asked for (#2237 review): two applies adding DIFFERENT
// labels to the SAME issue, forced to read the same pre-state, must both
// survive.
//
// This is a genuine counterfactual vehicle rather than an assertion of intent:
// the fake models BOTH write shapes, so swapping groomingSetLabels back to a
// read-union-PATCH makes the later writer replace the earlier one's label and
// this test goes red on committed state — the stored label set — not on an
// error value.
func TestApplyGroomingMutation_CompetingLabelAddsBothSurvive(t *testing.T) {
	var barrier sync.WaitGroup
	barrier.Add(2)
	api := &concurrentLabelAPI{
		fakeAPI: groomingAPI("Backlog", true),
		labels:  []string{"type:feature"},
		barrier: &barrier,
	}
	provider := New(api)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, label := range []string{"area:backend", "area:cli"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = provider.ApplyGroomingMutation(context.Background(),
				groomingRequest(workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{label}}))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent apply %d: %v", i, err)
		}
	}

	got := api.current()
	for _, want := range []string{"type:feature", "area:backend", "area:cli"} {
		if !slices.Contains(got, want) {
			t.Errorf("label %q was lost; final set = %v — a concurrent add clobbered it", want, got)
		}
	}
}

// TestApplyGroomingMutation_LabelSetAlreadyPresentSkips pins the provider-side
// no-op: a proposed label the issue already carries writes NOTHING.
func TestApplyGroomingMutation_LabelSetAlreadyPresentSkips(t *testing.T) {
	api := groomingAPI("Backlog", true)
	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{"type:feature"}}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Skipped || res.Applied {
		t.Errorf("result = %+v, want skipped", res)
	}
	if len(api.updateIssueCalls) != 0 {
		t.Errorf("UpdateIssue calls = %d, want 0 — an already-present label must not be written",
			len(api.updateIssueCalls))
	}
}

// noLabelAdderAPI satisfies API by embedding it, and deliberately does NOT
// implement the optional labelAdder extension — the promoted method set is
// exactly API's, and AddIssueLabels is no longer a member. The embedded value
// is nil because no method is ever reached: the refusal is decided before the
// pre-read.
type noLabelAdderAPI struct{ API }

// TestApplyGroomingMutation_LabelSetWithoutTheAdditivePrimitiveIsRefused pins
// the optional-capability refusal. AddIssueLabels is an OPTIONAL extension of
// API, so an implementation can lack it — and when it does, the label mutation
// must fail LOUD with a typed not-implemented UnavailableError. The outcome
// that must not be possible is a silent fallback to a wholesale
// UpdateIssue(labels) PATCH, which is the lost-update shape
// TestApplyGroomingMutation_CompetingLabelAddsBothSurvive guards against.
func TestApplyGroomingMutation_LabelSetWithoutTheAdditivePrimitiveIsRefused(t *testing.T) {
	res, err := New(&noLabelAdderAPI{}).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{"area:backend"}}))
	if err == nil {
		t.Fatalf("ApplyGroomingMutation = %+v, want a refusal", res)
	}
	if res != nil {
		t.Errorf("result = %+v, want nil alongside the error", res)
	}
	var unavailable *workmgmt.UnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("error = %v (%T), want *workmgmt.UnavailableError", err, err)
	}
	if unavailable.Reason != workmgmt.ReasonNotImplemented {
		t.Errorf("Reason = %q, want %q", unavailable.Reason, workmgmt.ReasonNotImplemented)
	}
	if unavailable.Capability != workmgmt.GroomingCapability {
		t.Errorf("Capability = %q, want %q", unavailable.Capability, workmgmt.GroomingCapability)
	}
}

// TestApplyGroomingMutation_CloseKinds pins the state_reason vocabulary for
// both destructive close kinds: a de-duplicated issue must close as
// `duplicate` and a descoped one as `not_planned` — never as `completed`,
// which would misreport it as delivered work.
func TestApplyGroomingMutation_CloseKinds(t *testing.T) {
	for _, tc := range []struct {
		kind       workmgmt.GroomingMutationKind
		wantReason string
	}{
		{workmgmt.GroomingKindCloseDuplicate, "duplicate"},
		{workmgmt.GroomingKindCloseNotPlanned, "not_planned"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			api := groomingAPI("Backlog", true)
			res, err := New(api).ApplyGroomingMutation(context.Background(),
				groomingRequest(tc.kind, workmgmt.GroomingValue{Scalar: "closed"}))
			if err != nil {
				t.Fatalf("ApplyGroomingMutation: %v", err)
			}
			if !res.Applied {
				t.Fatalf("result = %+v, want applied", res)
			}
			if len(api.updateIssueCalls) != 1 {
				t.Fatalf("UpdateIssue calls = %d, want 1", len(api.updateIssueCalls))
			}
			p := api.updateIssueCalls[0].params
			if p.State == nil || *p.State != "closed" {
				t.Errorf("State = %v, want closed", p.State)
			}
			if p.StateReason == nil || *p.StateReason != tc.wantReason {
				t.Errorf("StateReason = %v, want %q", p.StateReason, tc.wantReason)
			}
			if p.Labels != nil {
				t.Errorf("a close must not touch the label set: %+v", p.Labels)
			}
		})
	}
}

// TestApplyGroomingMutation_EpicLinkPersistsBothTheEdgeAndTheMarker pins the
// GREENFIELD epic link (no structural parent, no marker — Branch 5) to the
// IssueNodeID + AddSubIssue path File's linkEpic uses AND to the
// `Parent epic: #N` body marker.
//
// BOTH writes. The sub-issue EDGE is now the authority the idempotence diff
// reads (WorkItemRecord.ParentRef, #2952), not the marker — but the marker is
// still written, because the depends_on read still keys on a body marker and
// the repository's issue bodies carry the `Parent epic:` convention. The marker
// assertion here is the proof the write still stamps it.
func TestApplyGroomingMutation_EpicLinkPersistsBothTheEdgeAndTheMarker(t *testing.T) {
	api := groomingAPI("Backlog", true)
	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Applied {
		t.Fatalf("result = %+v, want applied", res)
	}
	// DIRECTION, not merely presence: the fixture gives the parent epic
	// (#1437) and the child (#2237) DISTINCT node ids, so a provider that
	// passed them the other way round fails here. With one shared id — as this
	// fixture had — the reversed call was indistinguishable (#2237 review).
	if api.subParent != "PARENT_EPIC_NODE" {
		t.Errorf("AddSubIssue parent = %q, want PARENT_EPIC_NODE (#1437's node); the parent epic must be passed as PARENT", api.subParent)
	}
	if api.subChild != "CHILD_NODE" {
		t.Errorf("AddSubIssue child = %q, want CHILD_NODE (#2237's node); the target issue must be passed as CHILD", api.subChild)
	}
	if api.nodeIDNumber != 1437 {
		t.Errorf("last IssueNodeID number = %d, want the parent epic 1437", api.nodeIDNumber)
	}
	if len(api.updateIssueCalls) != 1 {
		t.Fatalf("UpdateIssue calls = %d, want 1 — the marker write the next read observes", len(api.updateIssueCalls))
	}
	call := api.updateIssueCalls[0]
	if call.params.Body == nil {
		t.Fatal("Body param is nil; the epic link must persist the marker the read observes")
	}
	if !strings.Contains(*call.params.Body, "Parent epic: #1437") {
		t.Errorf("body written = %q, want it to carry `Parent epic: #1437`", *call.params.Body)
	}
	// The pointer-omission invariant: a marker write must not touch labels or
	// state.
	if call.params.Labels != nil || call.params.State != nil || call.params.StateReason != nil {
		t.Errorf("epic link also set labels/state/state_reason: %+v", call.params)
	}
}

// TestApplyGroomingMutation_EpicLinkReapplyIsANoOp is the REAL-PROVIDER
// re-apply the review demanded (#2237 review), now keyed on the STRUCTURAL
// parent (#2952). The first call links the edge — and the fake's AddSubIssue
// RECORDS that edge into issueParents exactly as the real forge would, so the
// second call's IssueParent read observes it — and the second call must
// dispatch NOTHING.
//
// The previous idempotence coverage lived only in workmgmt's stateful fake,
// which stamped the marker itself. That did not merely miss the defect; it
// manufactured the evidence that the defect was absent. This test cannot: the
// re-apply skip is decided by the structural edge the first write actually made.
func TestApplyGroomingMutation_EpicLinkReapplyIsANoOp(t *testing.T) {
	api := groomingAPI("Backlog", true)
	provider := New(api)
	req := groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"})

	first, err := provider.ApplyGroomingMutation(context.Background(), req)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if !first.Applied {
		t.Fatalf("first apply = %+v, want applied", first)
	}
	if len(api.updateIssueCalls) != 1 || api.updateIssueCalls[0].params.Body == nil {
		t.Fatalf("first apply wrote no body: %+v", api.updateIssueCalls)
	}
	// The AddSubIssue write recorded the structural edge #2237 -> #1437.
	if api.issueParents[2237] != 1437 {
		t.Fatalf("first apply did not record the structural edge: issueParents=%+v", api.issueParents)
	}

	// Persist what the provider wrote — the round trip — and clear the recorded
	// write calls (but NOT issueParents, which the forge keeps).
	api.getIssues[2237].Body = *api.updateIssueCalls[0].params.Body
	api.updateIssueCalls = nil
	api.subParent, api.subChild = "", ""

	second, err := provider.ApplyGroomingMutation(context.Background(), req)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if !second.Skipped || second.Applied {
		t.Errorf("second apply = %+v, want skipped — the relationship is already persisted", second)
	}
	if len(api.updateIssueCalls) != 0 {
		t.Errorf("re-apply PATCHed the issue again: %+v", api.updateIssueCalls)
	}
	if api.subParent != "" || api.subChild != "" {
		t.Errorf("re-apply called AddSubIssue again (parent=%q child=%q); the link already exists",
			api.subParent, api.subChild)
	}
	if second.Observed.Scalar != "#1437" {
		t.Errorf("Observed = %+v, want the already-persisted parent #1437", second.Observed)
	}
}

// TestApplyGroomingMutation_EpicLinkBodyMarkerWithoutTheEdgeStillLinks is the
// HEADLINE #2952 case (Branch 4): the body already carries `Parent epic: #1437`
// but there is NO structural sub-issue edge — the #819/#821/#930 state on walk
// ce80444b. The OLD behaviour keyed on the marker and reported this as
// "already present", auditing a genuine refusal as success. The FIX keys on the
// structural parent, sees it absent, and TAKES THE WRITE PATH: AddSubIssue runs
// (linking the missing edge) and the body PATCH is SKIPPED because the marker is
// already correct.
//
// Bad state is seeded BY CONSTRUCTION — the body carries the marker while
// issueParents holds no edge — so the assertion that reddens when the fix is
// reverted is the BEHAVIOURAL one (AddSubIssue was called), not a fixture step.
func TestApplyGroomingMutation_EpicLinkBodyMarkerWithoutTheEdgeStillLinks(t *testing.T) {
	api := groomingAPI("Backlog", true)
	api.getIssues[2237].Body = "## Summary\n\nbody\n\nParent epic: #1437"
	// issueParents is empty: the marker exists but the structural edge does not.

	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Applied || res.Skipped {
		t.Fatalf("result = %+v, want APPLIED — a body marker without the edge must take the write path, not skip", res)
	}
	// The edge WAS written, in the right direction.
	if api.subParent != "PARENT_EPIC_NODE" || api.subChild != "CHILD_NODE" {
		t.Errorf("AddSubIssue got parent=%q child=%q, want PARENT_EPIC_NODE/CHILD_NODE — the missing edge must be linked",
			api.subParent, api.subChild)
	}
	// The body PATCH was SKIPPED: the marker was already correct.
	if len(api.updateIssueCalls) != 0 {
		t.Errorf("a correct marker was re-PATCHed: %+v — the body write must be skipped when the marker already names the proposal",
			api.updateIssueCalls)
	}
}

// TestApplyGroomingMutation_EpicLinkStructuralParentAlreadyLinkedSkips is the
// genuine-idempotence sibling (Branch 2): the STRUCTURAL edge already records
// the proposed parent, so re-linking is a no-op and NOTHING is written. Seeded
// by construction via issueParents.
func TestApplyGroomingMutation_EpicLinkStructuralParentAlreadyLinkedSkips(t *testing.T) {
	api := groomingAPI("Backlog", true)
	api.issueParents = map[int]int{2237: 1437}

	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Skipped || res.Applied {
		t.Errorf("result = %+v, want skipped — the structural edge already records the parent", res)
	}
	if len(api.updateIssueCalls) != 0 {
		t.Errorf("an already-linked epic still PATCHed the issue: %+v", api.updateIssueCalls)
	}
	if api.subParent != "" || api.subChild != "" {
		t.Errorf("an already-linked epic still called AddSubIssue (parent=%q child=%q)", api.subParent, api.subChild)
	}
	if res.Observed.Scalar != "#1437" {
		t.Errorf("Observed = %+v, want the already-linked structural parent #1437", res.Observed)
	}
}

// TestApplyGroomingMutation_EpicLinkWithoutTheParentPrimitiveIsRefused pins the
// fail-closed refusal (#2952): an api lacking the optional issueParentReader
// extension must fail LOUD with a typed ReasonNotImplemented, never fall back to
// the body marker. noIssueParentAPI embeds the API interface, so IssueParent is
// absent and the type assertion in groomingLinkEpic fails before any write.
func TestApplyGroomingMutation_EpicLinkWithoutTheParentPrimitiveIsRefused(t *testing.T) {
	res, err := New(&noIssueParentAPI{}).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
	if err == nil {
		t.Fatalf("ApplyGroomingMutation = %+v, want a refusal", res)
	}
	if res != nil {
		t.Errorf("result = %+v, want nil alongside the error", res)
	}
	var unavailable *workmgmt.UnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("error = %v (%T), want *workmgmt.UnavailableError", err, err)
	}
	if unavailable.Reason != workmgmt.ReasonNotImplemented {
		t.Errorf("Reason = %q, want %q", unavailable.Reason, workmgmt.ReasonNotImplemented)
	}
	if unavailable.Capability != workmgmt.GroomingCapability {
		t.Errorf("Capability = %q, want %q", unavailable.Capability, workmgmt.GroomingCapability)
	}
}

// TestApplyGroomingMutation_EpicLinkParentReadForbidden pins the mutator-side
// forbidden branch (#2952 review): groomingLinkEpic resolves the STRUCTURAL
// parent through its own IssueParent call, and a forge refusal there must be a
// typed ReasonForbidden with the cause retained — NOT the generic wrap, and NOT
// a fall-through to a write. This duplicates the mapping the reader path proves
// in TestReadWorkItem_ResolveParentForbidden, but the mutator implements it
// independently, so it needs its own pin: the parent read runs BEFORE any write,
// so a lost ReasonForbidden here would change how a refused parent read is
// audited with nothing reddening. The forbidden error is seeded BY
// CONSTRUCTION via issueParentErr (not by calling the control under test), so
// deleting the mapping lands the RED on the Reason assertion, not on setup.
func TestApplyGroomingMutation_EpicLinkParentReadForbidden(t *testing.T) {
	api := groomingAPI("Backlog", true)
	api.issueParentErr = fmt.Errorf("read parent: %w", githubclient.ErrForbidden)

	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
	if res != nil {
		t.Fatalf("result = %+v, want NIL alongside the refusal", res)
	}
	var unavailable *workmgmt.UnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("err = %v (%T), want *workmgmt.UnavailableError", err, err)
	}
	if unavailable.Reason != workmgmt.ReasonForbidden {
		t.Errorf("Reason = %q, want %q", unavailable.Reason, workmgmt.ReasonForbidden)
	}
	if unavailable.Capability != workmgmt.GroomingCapability {
		t.Errorf("Capability = %q, want %q", unavailable.Capability, workmgmt.GroomingCapability)
	}
	// The SAME value must still match the forge sentinel through Unwrap: a typed
	// wrapper that dropped the cause would hide which permission was missing.
	if !errors.Is(err, githubclient.ErrForbidden) {
		t.Errorf("errors.Is(err, githubclient.ErrForbidden) = false; the typed wrapper dropped the cause: %v", err)
	}
	// Committed state: the refusal happened BEFORE any write. A provider that
	// proceeded to link after a failed parent read would audit a refusal as work.
	if len(api.updateIssueCalls) != 0 || api.subParent != "" || api.subChild != "" {
		t.Errorf("a forbidden parent read still wrote: patches=%+v subParent=%q subChild=%q",
			api.updateIssueCalls, api.subParent, api.subChild)
	}
}

// TestApplyGroomingMutation_EpicLinkParentReadOtherErrorIsWrapped is the
// mutator-side sibling to TestReadWorkItem_ResolveParentOtherErrorIsWrapped: a
// NON-forbidden parent-read failure is wrapped naming the issue, NOT turned into
// a typed capability degradation — a transport fault must not masquerade as a
// permissions reason — and no write follows.
func TestApplyGroomingMutation_EpicLinkParentReadOtherErrorIsWrapped(t *testing.T) {
	api := groomingAPI("Backlog", true)
	api.issueParentErr = errors.New("boom")

	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
	if res != nil {
		t.Fatalf("result = %+v, want NIL alongside the error", res)
	}
	if err == nil || !strings.Contains(err.Error(), "resolve parent of #2237") {
		t.Fatalf("err = %v, want a wrapped error naming the issue", err)
	}
	var ue *workmgmt.UnavailableError
	if errors.As(err, &ue) {
		t.Errorf("a transport fault was reported as a typed capability degradation: %v", err)
	}
	if len(api.updateIssueCalls) != 0 || api.subParent != "" || api.subChild != "" {
		t.Errorf("a failed parent read still wrote: patches=%+v subParent=%q subChild=%q",
			api.updateIssueCalls, api.subParent, api.subChild)
	}
}

// TestApplyGroomingMutation_EpicLinkStructuralConflict is Branch 1: the
// STRUCTURAL parent is a DIFFERENT epic than the proposal. The provider has no
// re-parent primitive, so it refuses with a *ParentEpicConflictError naming the
// STRUCTURAL parent (#999) and writes nothing. Seeded by construction via
// issueParents.
func TestApplyGroomingMutation_EpicLinkStructuralConflict(t *testing.T) {
	api := groomingAPI("Backlog", true)
	api.issueParents = map[int]int{2237: 999}

	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
	if res != nil {
		t.Fatalf("result = %+v, want NO result — a structural re-parent conflict must refuse", res)
	}
	var conflict *ParentEpicConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v (%T), want *ParentEpicConflictError", err, err)
	}
	if conflict.Current != "#999" || conflict.Proposed != "#1437" {
		t.Errorf("conflict = %+v, want current=#999 (the STRUCTURAL parent) proposed=#1437", conflict)
	}
	if len(api.updateIssueCalls) != 0 || api.subParent != "" || api.subChild != "" {
		t.Errorf("a refused structural conflict still wrote: patches=%+v subParent=%q subChild=%q",
			api.updateIssueCalls, api.subParent, api.subChild)
	}
}

// TestApplyGroomingMutation_EpicLinkRefusesADifferentExistingParent is Branch 3,
// the STATED RESIDUAL (#2952): NO structural parent, but a body marker naming a
// DIFFERENT epic (#999) than the proposal (#1437).
//
// A marker is not the relationship, so this could in principle be linked on the
// structural authority — but #2237's invariant forbids leaving the body
// claiming one parent while the graph holds another, and this provider has no
// re-parent primitive (AddSubIssue only ADDS; there is no removal). The issue's
// own fixtures (#819/#821/#930) all carry a marker that MATCHES the proposal, so
// this divergent-marker case is unaffected by #2952 and is preserved
// deliberately: an explicit typed REFUSAL naming both, and a human decides.
//
// The seeded body IS the conflict, by construction — the test never calls the
// control to set up its own fixture — so removing the discrimination reddens
// the behavioural assertions below, not a setup step.
func TestApplyGroomingMutation_EpicLinkRefusesADifferentExistingParent(t *testing.T) {
	api := groomingAPI("Backlog", true)
	api.getIssues[2237].Body = "## Summary\n\nbody\n\nParent epic: #999"
	// No issueParents entry: the marker diverges but there is no structural edge.

	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))

	// THE CONCERN'S OWN ASSERTION FIRST, and not behind a Fatalf on the error
	// type: the defect is that a requested CORRECTION was reported as already
	// present. With the discrimination removed the provider returns
	// Skipped/"parent epic marker already present" and writes nothing — so the
	// zero-write assertions below stay green and only this one reddens.
	if res != nil {
		t.Fatalf("result = %+v, want NO result — a requested correction must not be reported as already present", res)
	}
	var conflict *ParentEpicConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v (%T), want *ParentEpicConflictError", err, err)
	}
	if conflict.Current != "#999" || conflict.Proposed != "#1437" {
		t.Errorf("conflict = %+v, want current=#999 proposed=#1437 — both parents must be named", conflict)
	}
	// Committed state: nothing was written on either surface.
	if len(api.updateIssueCalls) != 0 {
		t.Errorf("a refused epic link still PATCHed the body: %+v", api.updateIssueCalls)
	}
	if api.subParent != "" || api.subChild != "" {
		t.Errorf("a refused epic link still called AddSubIssue (parent=%q child=%q); re-parenting is not available",
			api.subParent, api.subChild)
	}
}

// TestApplyGroomingMutation_EpicLinkMatchesTheParentAcrossRefShapes is the
// CONTROL for the structural skip: discrimination must be on the parent's
// VALUE, normalized, not on raw text. The STRUCTURAL parent comes back as the
// bare number 1437, and a proposal written either `1437` or `#1437` names the
// SAME parent, so both are an already-linked SKIP. Without normalization a
// suggested_fix carrying the unhashed shape would re-link forever.
func TestApplyGroomingMutation_EpicLinkMatchesTheParentAcrossRefShapes(t *testing.T) {
	for _, proposed := range []string{"#1437", "1437"} {
		api := groomingAPI("Backlog", true)
		api.issueParents = map[int]int{2237: 1437} // structural parent, bare number

		res, err := New(api).ApplyGroomingMutation(context.Background(),
			groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: proposed}))
		if err != nil {
			t.Fatalf("ApplyGroomingMutation(%q): %v", proposed, err)
		}
		if !res.Skipped || res.Applied {
			t.Errorf("proposed %q: result = %+v, want skipped — `1437` and `#1437` name the same parent", proposed, res)
		}
		if len(api.updateIssueCalls) != 0 || api.subParent != "" {
			t.Errorf("proposed %q: an already-linked epic still wrote: patches=%+v subParent=%q",
				proposed, api.updateIssueCalls, api.subParent)
		}
	}
}

// TestApplyGroomingMutation_BoardWriteUsesTheProjectsToken closes the routing
// gap two reviewers flagged and neither could decide from a diff (#2237
// review): groomingMoveCard passes the ORIGINAL ctx to placeIssueOnBoard while
// threading boardCtx through its reads, which reads as a wrong-credential bug.
//
// It is not one — placeIssueOnBoard re-applies WithProjectsToken itself for a
// user-owned board (#1114) — but the claim was uncovered, so this asserts it
// where it matters: at the WRITE. The fake records the context flag on
// AddProjectItem and SetProjectItemSingleSelect, which the httptest fixture
// (accepting either credential) cannot discriminate.
func TestApplyGroomingMutation_BoardWriteUsesTheProjectsToken(t *testing.T) {
	// Off-board card + empty expected-source set: the placement proceeds, so
	// the write is genuinely reached.
	api := groomingAPI("", false)
	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindBoardPlace, workmgmt.GroomingValue{Scalar: "Backlog"}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Applied {
		t.Fatalf("result = %+v, want applied — the write must be reached for this to mean anything", res)
	}
	if !api.addProjectItemProjectsToken {
		t.Error("AddProjectItem ran WITHOUT the projects-token opt-in; a user-owned board cannot be written with the installation token (#1114)")
	}
	if !api.setFieldProjectsToken {
		t.Error("SetProjectItemSingleSelect ran WITHOUT the projects-token opt-in")
	}
}

// TestApplyGroomingMutation_OrgOwnedBoardWriteStaysOnTheInstallationToken is
// the other side of that routing: the projects-token opt-in is scoped to
// USER-owned boards. An org-owned board must stay on the installation token,
// or the opt-in would be unconditional and the assertion above would prove
// nothing about routing.
func TestApplyGroomingMutation_OrgOwnedBoardWriteStaysOnTheInstallationToken(t *testing.T) {
	api := groomingAPI("", false)
	req := groomingRequest(workmgmt.GroomingKindBoardPlace, workmgmt.GroomingValue{Scalar: "Backlog"})
	req.Target.Project.OwnerType = "organization"
	res, err := New(api).ApplyGroomingMutation(context.Background(), req)
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Applied {
		t.Fatalf("result = %+v, want applied", res)
	}
	if api.addProjectItemProjectsToken || api.setFieldProjectsToken {
		t.Error("an ORG-owned board write took the projects-token opt-in; it is scoped to user-owned boards")
	}
}

// TestApplyGroomingMutation_DependsOnAddStampsTheMarker pins the depends_on
// write to the existing ensureDependsOnMarker body convention.
func TestApplyGroomingMutation_DependsOnAddStampsTheMarker(t *testing.T) {
	api := groomingAPI("Backlog", true)
	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Applied {
		t.Fatalf("result = %+v, want applied", res)
	}
	if len(api.updateIssueCalls) != 1 {
		t.Fatalf("UpdateIssue calls = %d, want 1", len(api.updateIssueCalls))
	}
	body := api.updateIssueCalls[0].params.Body
	if body == nil || !strings.Contains(*body, "Depends on: #2236") {
		t.Errorf("written body = %v, want the depends_on marker appended", body)
	}
	if !strings.Contains(*body, "## Summary") {
		t.Errorf("written body dropped the original content: %q", *body)
	}
}

// TestApplyGroomingMutation_DependsOnMembershipDecidesTheSkip pins the amend
// path's MEMBERSHIP semantics (#2860), replacing the presence check this test
// used to assert.
//
// A ref the body ALREADY records writes nothing — the genuine idempotent no-op.
// A DIFFERENT ref against the same marker-bearing body is MERGED into the line
// with exactly one PATCH; that row is the defect this issue removes, where the
// old presence check refused every second edge out of an item and audited the
// refusal as an ordinary skip.
func TestApplyGroomingMutation_DependsOnMembershipDecidesTheSkip(t *testing.T) {
	const seeded = "## Summary\n\nbody\n\nDepends on: #2236"
	t.Run("a ref already recorded is a no-op", func(t *testing.T) {
		api := groomingAPI("Backlog", true)
		api.getIssues[2237].Body = seeded
		res, err := New(api).ApplyGroomingMutation(context.Background(),
			groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"}))
		if err != nil {
			t.Fatalf("ApplyGroomingMutation: %v", err)
		}
		if !res.Skipped || res.SkipReason != "depends_on ref already present" {
			t.Errorf("result = %+v, want skipped/depends_on ref already present", res)
		}
		if len(api.updateIssueCalls) != 0 {
			t.Errorf("UpdateIssue calls = %d, want 0", len(api.updateIssueCalls))
		}
	})
	t.Run("a SECOND ref is merged into the existing line", func(t *testing.T) {
		api := groomingAPI("Backlog", true)
		api.getIssues[2237].Body = seeded
		res, err := New(api).ApplyGroomingMutation(context.Background(),
			groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2999"}))
		if err != nil {
			t.Fatalf("ApplyGroomingMutation: %v", err)
		}
		if !res.Applied {
			t.Fatalf("result = %+v, want applied — a second edge is no longer refused", res)
		}
		if len(api.updateIssueCalls) != 1 {
			t.Fatalf("UpdateIssue calls = %d, want 1", len(api.updateIssueCalls))
		}
		body := api.updateIssueCalls[0].params.Body
		if body == nil || *body != "## Summary\n\nbody\n\nDepends on: #2236, #2999" {
			t.Errorf("written body = %v, want the ref merged into the existing marker line", body)
		}
	})
}

// TestApplyGroomingMutation_BoardMoves is the placement table. It carries an
// EXPLICIT ICEBOX ROW alongside board_place (approval condition I2): icebox is
// a board move and is routed through the same guard, so both must appear.
//
// Each row asserts on COMMITTED STATE — whether SetProjectItemSingleSelect was
// reached and with which option — and the refused rows additionally
// distinguish DID-NOT-TRY from TRIED-AND-WAS-REFUSED by requiring the skip
// reason, so a provider that never attempted the move for an unrelated reason
// does not pass as a working guard.
func TestApplyGroomingMutation_BoardMoves(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kind          workmgmt.GroomingMutationKind
		expectedFrom  []string
		column        string
		currentStatus string
		onBoard       bool
		wantOption    string // "" = no write expected
		wantSkip      string
		wantRefuse    string
	}{
		{
			name: "board_place onto an off-board item", kind: workmgmt.GroomingKindBoardPlace,
			column: "Backlog", onBoard: false, wantOption: "OPT_BACKLOG",
		},
		{
			name: "board_place refused: a human already boarded it", kind: workmgmt.GroomingKindBoardPlace,
			column: "Backlog", currentStatus: "In Progress", onBoard: true,
			wantRefuse: "manual_placement_preserved",
		},
		{
			name: "icebox from Backlog", kind: workmgmt.GroomingKindIcebox,
			expectedFrom:  []string{workmgmt.CanonicalStateBacklog, workmgmt.CanonicalStateUpNext},
			column:        "Icebox",
			currentStatus: "Backlog", onBoard: true, wantOption: "OPT_ICEBOX",
		},
		{
			name: "icebox from Up Next", kind: workmgmt.GroomingKindIcebox,
			expectedFrom:  []string{workmgmt.CanonicalStateBacklog, workmgmt.CanonicalStateUpNext},
			column:        "Icebox",
			currentStatus: "Up Next", onBoard: true, wantOption: "OPT_ICEBOX",
		},
		{
			// The load-bearing icebox row: a human moved the card to In
			// Progress, so parking it would override their decision.
			name: "icebox refused: a human moved it to In Progress", kind: workmgmt.GroomingKindIcebox,
			expectedFrom:  []string{workmgmt.CanonicalStateBacklog, workmgmt.CanonicalStateUpNext},
			column:        "Icebox",
			currentStatus: "In Progress", onBoard: true, wantRefuse: "manual_placement_preserved",
		},
		{
			name: "icebox refused: the item carries no card at all", kind: workmgmt.GroomingKindIcebox,
			expectedFrom:  []string{workmgmt.CanonicalStateBacklog, workmgmt.CanonicalStateUpNext},
			column:        "Icebox",
			currentStatus: "", onBoard: false, wantRefuse: "manual_placement_preserved",
		},
		{
			// Reachable only when the card's current column is BOTH an
			// expected source AND the target: the placement guard runs first,
			// so a card already parked outside the source set takes the
			// manual-placement branch above instead.
			name: "board move already at the target column", kind: workmgmt.GroomingKindIcebox,
			expectedFrom:  []string{workmgmt.CanonicalStateBacklog},
			column:        "Backlog",
			currentStatus: "Backlog", onBoard: true, wantSkip: "already at target column",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := groomingAPI(tc.currentStatus, tc.onBoard)
			req := groomingRequest(tc.kind, workmgmt.GroomingValue{Scalar: tc.column})
			req.ExpectedFrom = tc.expectedFrom
			res, err := New(api).ApplyGroomingMutation(context.Background(), req)
			if err != nil {
				t.Fatalf("ApplyGroomingMutation: %v", err)
			}
			// REFUSED and SKIPPED are DISTINCT audit facts (#2860): a
			// manual-placement guard DECLINED the move, while
			// `already at target column` observed the move as unnecessary.
			// Each row asserts its own state and that the other is false, so
			// collapsing the two reddens here.
			if tc.wantRefuse != "" {
				if !res.Refused || res.RefuseReason != tc.wantRefuse {
					t.Errorf("result = %+v, want REFUSED %q", res, tc.wantRefuse)
				}
				if res.Skipped || res.SkipReason != "" {
					t.Errorf("result = %+v, want the refusal NOT reported as a skip", res)
				}
				if api.setOptionID != "" {
					t.Errorf("SetProjectItemSingleSelect reached with option %q; the guard must refuse BEFORE the write",
						api.setOptionID)
				}
				return
			}
			if tc.wantSkip != "" {
				if !res.Skipped || res.SkipReason != tc.wantSkip {
					t.Errorf("result = %+v, want skipped %q", res, tc.wantSkip)
				}
				if res.Refused {
					t.Errorf("result = %+v, want an observed no-op NOT reported as a refusal", res)
				}
				if api.setOptionID != "" {
					t.Errorf("SetProjectItemSingleSelect reached with option %q; the guard must refuse BEFORE the write",
						api.setOptionID)
				}
				return
			}
			if !res.Applied {
				t.Fatalf("result = %+v, want applied", res)
			}
			if api.setOptionID != tc.wantOption {
				t.Errorf("set option = %q, want %q", api.setOptionID, tc.wantOption)
			}
		})
	}
}

// TestApplyGroomingMutation_ValueSetKindsWriteFields pins the three value-set
// kinds to a board FIELD write on the field their kind names — and, per
// approval condition I3, that a rank_set is a FIELD write: the assertion is on
// the resolved field NAME and option, with no positional primitive anywhere in
// the call log.
func TestApplyGroomingMutation_ValueSetKindsWriteFields(t *testing.T) {
	for _, tc := range []struct {
		kind      workmgmt.GroomingMutationKind
		value     string
		wantField string
		wantOpt   string
	}{
		{workmgmt.GroomingKindRankSet, "3", "Rank", "OPT_RANK_3"},
		{workmgmt.GroomingKindPrioritySet, "P1", "Priority", "OPT_P1"},
		{workmgmt.GroomingKindFieldSet, "5", "Estimate", "OPT_EST_5"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			api := groomingAPI("Backlog", true)
			res, err := New(api).ApplyGroomingMutation(context.Background(),
				groomingRequest(tc.kind, workmgmt.GroomingValue{Scalar: tc.value}))
			if err != nil {
				t.Fatalf("ApplyGroomingMutation: %v", err)
			}
			if !res.Applied {
				t.Fatalf("result = %+v, want applied", res)
			}
			if api.fieldsName != tc.wantField {
				t.Errorf("resolved field = %q, want %q", api.fieldsName, tc.wantField)
			}
			if api.setOptionID != tc.wantOpt {
				t.Errorf("set option = %q, want %q", api.setOptionID, tc.wantOpt)
			}
		})
	}
}

// TestApplyGroomingMutation_FieldWriteOnOffBoardItemRefuses pins the field
// write's off-board branch: an item with no card has no field to write, so it
// REFUSES rather than resolving a card that does not exist.
//
// REFUSED, not skipped, since #2860: the requested write did not happen AND the
// value was not already correct. Audited as `skipped` an operator reads it as
// already-satisfied, which is how an 0/8 apply rate stayed invisible.
func TestApplyGroomingMutation_FieldWriteOnOffBoardItemRefuses(t *testing.T) {
	api := groomingAPI("", false)
	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindRankSet, workmgmt.GroomingValue{Scalar: "3"}))
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if !res.Refused || res.Skipped || res.Applied {
		t.Errorf("result = %+v, want REFUSED (not skipped): the write did not happen and nothing was already correct", res)
	}
	if res.SkipReason != "" {
		t.Errorf("SkipReason = %q, want empty on a refusal", res.SkipReason)
	}
	if res.RefuseReason != "not on board" {
		t.Errorf("result = %+v, want a not-on-board skip", res)
	}
	if api.setOptionID != "" {
		t.Errorf("SetProjectItemSingleSelect reached for an off-board item (option %q)", api.setOptionID)
	}
}

// ---------------------------------------------------------------------------
// Defensive branches — one behavioral test per branch, each asserting the
// TYPED error AND that nothing reached the forge.
// ---------------------------------------------------------------------------

// TestApplyGroomingMutation_UnhandledKindIsTypedNotSilent is the I5 principle
// generalized: a kind with no wired primitive returns
// *UnsupportedGroomingKindError and writes nothing. A silent no-op here would
// put a fabricated "applied" row in the audit trail.
func TestApplyGroomingMutation_UnhandledKindIsTypedNotSilent(t *testing.T) {
	api := groomingAPI("Backlog", true)
	res, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingMutationKind("teleport_to_mars"), workmgmt.GroomingValue{Scalar: "x"}))
	if res != nil {
		t.Errorf("result = %+v, want nil alongside the typed error", res)
	}
	var ue *UnsupportedGroomingKindError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v (%T), want *UnsupportedGroomingKindError", err, err)
	}
	if ue.Kind != "teleport_to_mars" {
		t.Errorf("Kind = %q, want the offending kind named", ue.Kind)
	}
	if len(api.updateIssueCalls) != 0 || api.setOptionID != "" {
		t.Error("an unhandled kind reached the forge")
	}
}

// TestApplyGroomingMutation_IceboxWithNoColumnIsTypedNotSilent is approval
// condition I5 asserted at the provider layer. ApplyGrooming refuses this
// upstream with GroomingSkipIceboxColumnUnavailable; a caller that reaches the
// provider anyway gets a TYPED refusal — never a silent no-op, and never a
// misroute to some other column, which the assertion on setOptionID pins.
func TestApplyGroomingMutation_IceboxWithNoColumnIsTypedNotSilent(t *testing.T) {
	api := groomingAPI("Backlog", true)
	req := groomingRequest(workmgmt.GroomingKindIcebox, workmgmt.GroomingValue{})
	req.ExpectedFrom = []string{workmgmt.CanonicalStateBacklog}
	res, err := New(api).ApplyGroomingMutation(context.Background(), req)
	if res != nil {
		t.Errorf("result = %+v, want nil alongside the typed error", res)
	}
	var ue *UnsupportedGroomingKindError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v (%T), want *UnsupportedGroomingKindError", err, err)
	}
	if api.setOptionID != "" {
		t.Errorf("an icebox move with no column reached the board and set option %q — a misroute", api.setOptionID)
	}
}

// TestApplyGroomingMutation_IceboxColumnNotOnBoardIsTypedNotSilent is the
// other half of I5: an icebox column that IS configured but is not an option
// on the project fails loud rather than writing some nearest column.
func TestApplyGroomingMutation_IceboxColumnNotOnBoardIsTypedNotSilent(t *testing.T) {
	api := groomingAPI("Backlog", true)
	api.meta = &githubclient.ProjectMeta{ProjectID: "PROJ", FieldID: "FIELD",
		StatusOptions: map[string]string{"Backlog": "OPT_BACKLOG"}} // no Icebox column
	req := groomingRequest(workmgmt.GroomingKindIcebox, workmgmt.GroomingValue{Scalar: "Icebox"})
	req.ExpectedFrom = []string{workmgmt.CanonicalStateBacklog}
	res, err := New(api).ApplyGroomingMutation(context.Background(), req)
	if res != nil {
		t.Errorf("result = %+v, want nil alongside the typed error", res)
	}
	var ue *UnsupportedGroomingKindError
	if !errors.As(err, &ue) || !strings.Contains(ue.Detail, "not a Status option") {
		t.Fatalf("err = %v (%T), want an unmapped-column *UnsupportedGroomingKindError", err, err)
	}
	if api.setOptionID != "" {
		t.Errorf("a missing icebox column still set option %q", api.setOptionID)
	}
}

// TestApplyGroomingMutation_TypedDegradations pins each capability-unavailable
// branch to its exact Reason, with a nil result and nothing written.
func TestApplyGroomingMutation_TypedDegradations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*fakeAPI, *workmgmt.GroomingMutationRequest)
		kind    workmgmt.GroomingMutationKind
		after   workmgmt.GroomingValue
		wantRsn workmgmt.UnavailableReason
	}{
		{
			name:    "no installation scope",
			mutate:  func(_ *fakeAPI, r *workmgmt.GroomingMutationRequest) { r.Target.Scope = forge.CredentialScope{} },
			kind:    workmgmt.GroomingKindLabelSet,
			after:   workmgmt.GroomingValue{List: []string{"area:backend"}},
			wantRsn: workmgmt.ReasonNoInstallation,
		},
		{
			name:    "board move with no project configured",
			mutate:  func(_ *fakeAPI, r *workmgmt.GroomingMutationRequest) { r.Target.Project = nil },
			kind:    workmgmt.GroomingKindBoardPlace,
			after:   workmgmt.GroomingValue{Scalar: "Backlog"},
			wantRsn: workmgmt.ReasonNoProjectConfigured,
		},
		{
			name:    "board move on a user-owned board with no projects token",
			mutate:  func(a *fakeAPI, _ *workmgmt.GroomingMutationRequest) { a.projectsTokenConfigured = false },
			kind:    workmgmt.GroomingKindBoardPlace,
			after:   workmgmt.GroomingValue{Scalar: "Backlog"},
			wantRsn: workmgmt.ReasonNoProjectsToken,
		},
		{
			name:    "field write with no project configured",
			mutate:  func(_ *fakeAPI, r *workmgmt.GroomingMutationRequest) { r.Target.Project = nil },
			kind:    workmgmt.GroomingKindRankSet,
			after:   workmgmt.GroomingValue{Scalar: "3"},
			wantRsn: workmgmt.ReasonNoProjectConfigured,
		},
		{
			name:    "field write on a user-owned board with no projects token",
			mutate:  func(a *fakeAPI, _ *workmgmt.GroomingMutationRequest) { a.projectsTokenConfigured = false },
			kind:    workmgmt.GroomingKindRankSet,
			after:   workmgmt.GroomingValue{Scalar: "3"},
			wantRsn: workmgmt.ReasonNoProjectsToken,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := groomingAPI("Backlog", false)
			req := groomingRequest(tc.kind, tc.after)
			tc.mutate(api, &req)
			res, err := New(api).ApplyGroomingMutation(context.Background(), req)
			if res != nil {
				t.Errorf("result = %+v, want nil alongside the unavailable error", res)
			}
			var ue *workmgmt.UnavailableError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v (%T), want *workmgmt.UnavailableError", err, err)
			}
			if ue.Reason != tc.wantRsn {
				t.Errorf("Reason = %q, want %q", ue.Reason, tc.wantRsn)
			}
			if ue.Capability != workmgmt.GroomingCapability {
				t.Errorf("Capability = %q, want %q", ue.Capability, workmgmt.GroomingCapability)
			}
			if len(api.updateIssueCalls) != 0 || api.setOptionID != "" {
				t.Error("a degraded mutation still reached the forge")
			}
		})
	}
}

// TestApplyGroomingMutation_PreflightErrors pins the programming-error guards
// and the unparseable item ref.
func TestApplyGroomingMutation_PreflightErrors(t *testing.T) {
	base := groomingRequest(workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{"l"}})

	if _, err := New(nil).ApplyGroomingMutation(context.Background(), base); err == nil ||
		!strings.Contains(err.Error(), "missing API client") {
		t.Errorf("err = %v, want a missing-API-client refusal", err)
	}
	noRepo := base
	noRepo.Target.Repo = workmgmt.Repo{}
	if _, err := New(groomingAPI("Backlog", true)).ApplyGroomingMutation(context.Background(), noRepo); err == nil ||
		!strings.Contains(err.Error(), "repo owner and name required") {
		t.Errorf("err = %v, want a repo refusal", err)
	}
	badRef := base
	badRef.ItemRef = "not-a-number"
	api := groomingAPI("Backlog", true)
	if _, err := New(api).ApplyGroomingMutation(context.Background(), badRef); err == nil ||
		!strings.Contains(err.Error(), "not a numeric issue reference") {
		t.Errorf("err = %v, want an unparseable-ref refusal", err)
	}
	if len(api.updateIssueCalls) != 0 {
		t.Error("an unparseable item ref still reached the forge")
	}
}

// TestApplyGroomingMutation_MissingProposedValues pins the three "the caller
// proposed nothing to write" branches to typed refusals.
func TestApplyGroomingMutation_MissingProposedValues(t *testing.T) {
	for _, kind := range []workmgmt.GroomingMutationKind{
		workmgmt.GroomingKindEpicLink, workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingKindRankSet,
	} {
		t.Run(string(kind), func(t *testing.T) {
			api := groomingAPI("Backlog", true)
			_, err := New(api).ApplyGroomingMutation(context.Background(),
				groomingRequest(kind, workmgmt.GroomingValue{}))
			var ue *UnsupportedGroomingKindError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v (%T), want *UnsupportedGroomingKindError", err, err)
			}
			if len(api.updateIssueCalls) != 0 || api.subParent != "" || api.setOptionID != "" {
				t.Error("a mutation with no proposed value still reached the forge")
			}
		})
	}
}

// TestApplyGroomingMutation_ForgeErrorsSurface pins each forge-failure branch
// to a non-nil error rather than a fabricated applied result.
func TestApplyGroomingMutation_ForgeErrorsSurface(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    workmgmt.GroomingMutationKind
		after   workmgmt.GroomingValue
		onBoard bool
		break_  func(*fakeAPI)
	}{
		{"label read fails", workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{"x"}}, false,
			func(a *fakeAPI) { a.getIssueErr = errors.New("boom") }},
		{"label write fails", workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{"x"}}, false,
			func(a *fakeAPI) { a.addLabelsErr = errors.New("boom") }},
		{"close write fails", workmgmt.GroomingKindCloseDuplicate, workmgmt.GroomingValue{Scalar: "closed"}, false,
			func(a *fakeAPI) { a.updateIssueErr = errors.New("boom") }},
		{"depends_on read fails", workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#1"}, false,
			func(a *fakeAPI) { a.getIssueErr = errors.New("boom") }},
		{"epic child node resolution fails", workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1"}, false,
			func(a *fakeAPI) { a.nodeIDErr = errors.New("boom") }},
		{"epic sub-issue link fails", workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1"}, false,
			func(a *fakeAPI) { a.subErr = errors.New("boom") }},
		{"epic body read fails", workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1"}, false,
			func(a *fakeAPI) { a.getIssueErr = errors.New("boom") }},
		{"epic marker write fails", workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1"}, false,
			func(a *fakeAPI) { a.updateIssueErr = errors.New("boom") }},
		{"board fields resolution fails", workmgmt.GroomingKindBoardPlace, workmgmt.GroomingValue{Scalar: "Backlog"}, false,
			func(a *fakeAPI) { a.fieldsErr = errors.New("boom") }},
		{"board item read fails", workmgmt.GroomingKindBoardPlace, workmgmt.GroomingValue{Scalar: "Backlog"}, false,
			func(a *fakeAPI) { a.itemStatusErr = errors.New("boom") }},
		{"board write fails", workmgmt.GroomingKindBoardPlace, workmgmt.GroomingValue{Scalar: "Backlog"}, false,
			func(a *fakeAPI) { a.setErr = errors.New("boom") }},
		{"field write fails", workmgmt.GroomingKindRankSet, workmgmt.GroomingValue{Scalar: "3"}, true,
			func(a *fakeAPI) { a.setErr = errors.New("boom") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := groomingAPI("Backlog", tc.onBoard)
			tc.break_(api)
			res, err := New(api).ApplyGroomingMutation(context.Background(), groomingRequest(tc.kind, tc.after))
			if err == nil {
				t.Fatalf("result = %+v, err = nil; a forge failure must never report applied", res)
			}
			if res != nil {
				t.Errorf("result = %+v, want nil alongside the error", res)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// CROSS-BOUNDARY: the real ApplyGrooming core -> the real Provider -> a real
// *githubclient.Client -> an httptest forge.
// ---------------------------------------------------------------------------

// groomingForge is an httptest GitHub that records every request the apply
// makes, so the assertions read the calls the forge ACTUALLY received.
type groomingForge struct {
	patches []string // "<path> <body>", one per PATCH
	posts   []string // "<path> <body>", one per non-GraphQL POST
	graphql []string // one operation name per GraphQL call
	// bodies is EVERY request body the forge received, whatever the method or
	// route, recorded ahead of the mux. It is what lets the cross-boundary
	// test assert a NEGATIVE — that no request anywhere carried the
	// `suggested_fix` prose — instead of only checking the routes it thought
	// to look at.
	bodies   []string
	itemCols map[string]string
}

// newGroomingForge stands up the REST + GraphQL surface an end-to-end grooming
// apply touches: GET/PATCH issue, and the ProjectFields / projectItems /
// AddItem / SetField GraphQL documents.
func newGroomingForge(t *testing.T, currentColumn string) (*githubclient.Client, *groomingForge) {
	t.Helper()
	fx := &groomingForge{itemCols: map[string]string{}}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(
			`{"number":%s,"node_id":"ISSUE_NODE","title":"t","body":"## Summary","state":"open","labels":[{"name":"type:feature"}]}`,
			r.PathValue("number")))
	})
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		fx.patches = append(fx.patches, r.URL.Path+" "+string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":1,"state":"open","labels":[{"name":"type:feature"}]}`)
	})
	// The ADDITIVE label endpoint. It is a DISTINCT route from the PATCH
	// above, which is what lets the end-to-end assertions tell a server-side
	// merge from a wholesale replacement rather than seeing one blurred
	// "the labels changed".
	mux.HandleFunc("POST /repos/{owner}/{repo}/issues/{number}/labels", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		fx.posts = append(fx.posts, r.URL.Path+" "+string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"name":"type:feature"},{"name":"area:backend"}]`)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "ProjectFields"):
			fx.graphql = append(fx.graphql, "ProjectFields")
			_, _ = io.WriteString(w, `{"data":{"user":{"projectV2":{"id":"PROJ","field":{"id":"FIELD","options":[`+
				`{"id":"OPT_BACKLOG","name":"Backlog"},{"id":"OPT_ICEBOX","name":"Icebox"},`+
				`{"id":"OPT_RANK_1","name":"1"},{"id":"OPT_RANK_3","name":"3"}]}}}}}`)
		case strings.Contains(body.Query, "projectItems"):
			fx.graphql = append(fx.graphql, "ProjectItemStatus")
			_, _ = io.WriteString(w, `{"data":{"node":{"projectItems":{"pageInfo":{"hasNextPage":false},"nodes":[`+
				`{"id":"ITEM","project":{"id":"PROJ"},"fieldValueByName":{"name":"`+currentColumn+`"}}]}}}}`)
		case strings.Contains(body.Query, "AddItem"):
			fx.graphql = append(fx.graphql, "AddItem")
			_, _ = io.WriteString(w, `{"data":{"addProjectV2ItemById":{"item":{"id":"ITEM"}}}}`)
		case strings.Contains(body.Query, "SetField"):
			fx.graphql = append(fx.graphql, "SetField")
			_, _ = io.WriteString(w, `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"ITEM"}}}}`)
		default:
			fx.graphql = append(fx.graphql, "unknown")
			_, _ = io.WriteString(w, `{"data":{}}`)
		}
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		fx.bodies = append(fx.bodies, r.Method+" "+r.URL.Path+" "+string(raw))
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c := githubclient.New(stubTokenProvider{token: "ghs_install"})
	c.BaseURL = srv.URL
	c.HTTP = &http.Client{Timeout: 5 * time.Second}
	c.ProjectsToken = "pat_projects"
	return c, fx
}

// recordingSink collects the audit rows so the end-to-end test can assert
// every candidate was audited.
type recordingSink struct {
	records []workmgmt.GroomingMutationRecord
	summary workmgmt.GroomingApplySummary
}

func (s *recordingSink) RecordGroomingMutation(_ context.Context, rec workmgmt.GroomingMutationRecord) error {
	s.records = append(s.records, rec)
	return nil
}

func (s *recordingSink) RecordGroomingApplyCompleted(_ context.Context, sum workmgmt.GroomingApplySummary) error {
	s.summary = sum
	return nil
}

func groomingItemRef(number int) plan.ItemRef {
	return plan.ItemRef{Type: "github_issue", ID: fmt.Sprintf("kuhlman-labs/fishhawk#%d", number)}
}

// TestApplyGrooming_EndToEndThroughGitHubProvider is the cross-boundary seam
// per-layer units cannot cover (#618, approval condition C2 of #2847): ONE
// CONTINUOUS test from SERIALIZED report bytes through schema ingestion, domain
// decoding, derivation, request resolution and the actual forge request body.
//
// It starts from hand-authored JSON — the bytes a groomer emits — rather than
// from an in-memory struct, because the serialization seam is exactly where a
// new schema field most plausibly gets lost: a missing json tag, an unsynced
// embedded mirror, a decoder that drops the member. Any of those makes
// `hygiene.fix` decode as nil, the entry skip, and the label POST vanish — so
// the POST-body assertion below is the seam's own alarm.
//
// The fixture report carries four entries exercising the four outcomes that
// matter: an APPROVED hygiene label fix (dispatches), an APPROVED gated
// ordering write (dispatches — ordering is non-destructive), a REJECTED
// duplicate (must NOT close), and a REPORT-MODE decomposition suggestion whose
// entry is BOTH approved AND gate-approved (must NOT move the card — approval
// condition I1's report-mode-beats-gate-approval rule, asserted here against
// the real forge rather than only against the core's fake mutator).
//
// WHAT THIS PROVES AND WHAT IT DOES NOT (approval condition I4): it proves the
// emitted request SHAPE and the set of calls made and not made. It does NOT
// prove GitHub accepts that shape — whether the forge honours the `duplicate`
// state_reason on a close needs live validation.
func TestApplyGrooming_EndToEndThroughGitHubProvider(t *testing.T) {
	c, fx := newGroomingForge(t, "Backlog")
	provider := New(c)

	// The `suggested_fix` PROSE is lexically disjoint from the structured
	// label (approval condition C1), so "no request body carries the prose" is
	// both satisfiable for correct behaviour and RED the moment the apply path
	// reads the prose instead of `fix`.
	const prose = "Please attach the ownership marking for platform duties"
	const label = "area:backend"

	hygieneRef := groomingItemRef(2237)
	orderingRef := groomingItemRef(2238)
	dupA, dupB := groomingItemRef(2239), groomingItemRef(2240)
	decompRef := groomingItemRef(2241)

	hygieneID := plan.GroomingEntryID(plan.GroomingClassHygiene, "missing_label_namespace", hygieneRef)
	orderingID := plan.GroomingEntryID(plan.GroomingClassOrdering, "", orderingRef)
	dupID := plan.GroomingEntryID(plan.GroomingClassDuplicate, "", dupA, dupB)
	decompID := plan.GroomingEntryID(plan.GroomingClassDecomposition, "", decompRef)

	ref := func(r plan.ItemRef) string {
		return fmt.Sprintf(`{"type":%q,"id":%q,"url":%q}`, r.Type, r.ID, r.URL)
	}
	// AUTHORED BYTES, not a marshalled struct: `"fix"` is written here exactly
	// as a groomer would emit it, so the json tag, the embedded schema mirror
	// and the strict decoder are all on the path under test.
	doc := []byte(fmt.Sprintf(`{
  "kind": "grooming_report",
  "report_version": "grooming_report_v1",
  "ticket_reference": {"type":"github_issue","url":"https://github.com/kuhlman-labs/fishhawk/issues/2847","id":"kuhlman-labs/fishhawk#2847"},
  "generated_by": {"agent":"claude-code","model":"claude-opus-5","timestamp":"2026-08-23T00:00:00Z"},
  "summary": "One entry per outcome that matters.",
  "ordering": [{"id":%q,"item_ref":%s,"rank":1,"score":9.0,"rubric_citations":[{"rubric_id":"U1"}]}],
  "duplicates": [{"id":%q,"pair":[%s,%s],"basis":"same proposal","confidence":"high"}],
  "hygiene_defects": [{"id":%q,"item_ref":%s,"defect":"missing_label_namespace","detail":"no area label","suggested_fix":%q,"fix":{"labels":[%q]}}],
  "dependency_edges": [],
  "vision_drift": [],
  "decomposition_suggestions": [{"id":%q,"item_ref":%s,"rationale":"too big","proposed_children":[{"title":"a","scope_hint":"x"},{"title":"b","scope_hint":"y"}]}]
}`,
		orderingID, ref(orderingRef),
		dupID, ref(dupA), ref(dupB),
		hygieneID, ref(hygieneRef), prose, label,
		decompID, ref(decompRef)))

	// INGESTION + DOMAIN DECODING — the production parser, not a test decoder.
	report, err := plan.ParseGroomingReport(doc)
	if err != nil {
		t.Fatalf("ParseGroomingReport: %v", err)
	}
	if fix := report.HygieneDefects[0].Fix; fix == nil || len(fix.Labels) != 1 || fix.Labels[0] != label {
		t.Fatalf("the structured fix did not survive serialization: %+v — a json tag or an unsynced schema mirror dropped it",
			report.HygieneDefects[0])
	}

	sink := &recordingSink{}
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, sink, workmgmt.GroomingApplyRequest{
		Target: workmgmt.Target{
			Scope:   forge.FromGitHubInstallationID(99),
			Repo:    workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"},
			Project: &workmgmt.Project{Owner: "kuhlman-labs", OwnerType: "user", Number: 7},
		},
		Report: report,
		Decisions: []workmgmt.GroomingDecision{
			{EntryID: hygieneID, Verdict: workmgmt.GroomingApproved},
			{EntryID: orderingID, Verdict: workmgmt.GroomingApproved},
			{EntryID: dupID, Verdict: workmgmt.GroomingRejected, CloseTarget: dupA.ID},
			{EntryID: decompID, Verdict: workmgmt.GroomingApproved},
		},
		Modes: map[string]workmgmt.GroomingMode{
			"hygiene":  workmgmt.GroomingModeAuto,
			"ordering": workmgmt.GroomingModeGated,
			"dedup":    workmgmt.GroomingModeAuto,
			// The I1 row: report mode on the class carrying the destructive
			// icebox kind, whose entry ALSO holds an explicit gate approval.
			"scoping": workmgmt.GroomingModeReport,
		},
		GateApproved: map[string]bool{decompID: true},
		States:       groomingStates,
		IceboxColumn: "Icebox",
	})
	if err != nil {
		t.Fatalf("ApplyGrooming: %v", err)
	}

	// THE FORGE REQUEST BODY — the far end of the seam. The label fix went out
	// on the ADDITIVE endpoint carrying EXACTLY the structured label name, and
	// ZERO PATCHes reached the forge (no wholesale label replacement, no
	// close). AC1 requires the assertion be against the labels REQUESTED OF
	// THE PROVIDER, not against the call merely succeeding.
	if len(fx.posts) != 1 {
		t.Fatalf("additive label POSTs = %v, want exactly one", fx.posts)
	}
	if !strings.Contains(fx.posts[0], "/repos/kuhlman-labs/fishhawk/issues/2237/labels") {
		t.Errorf("POST path = %q, want the hygiene item's labels endpoint", fx.posts[0])
	}
	if !strings.Contains(fx.posts[0], `{"labels":["`+label+`"]}`) {
		t.Errorf("POST body = %q, want ONLY the structured label — a union payload is the lost-update shape", fx.posts[0])
	}
	if len(fx.patches) != 0 {
		t.Errorf("PATCH calls = %v, want none: the label write is additive and the duplicate close was REJECTED", fx.patches)
	}

	// THE NEGATIVE ARM (#2847): NO request body the forge received — on any
	// route, by any method — carries the `suggested_fix` prose. This is what
	// makes the seam prove the prose never reaches the forge, rather than only
	// that the label route looked right.
	var proseWords []string
	for _, w := range strings.Fields(prose) {
		if len(w) >= 4 {
			proseWords = append(proseWords, w)
		}
	}
	for _, body := range fx.bodies {
		if strings.Contains(body, prose) {
			t.Errorf("a forge request carries the whole suggested_fix sentence: %s", body)
			continue
		}
		for _, w := range proseWords {
			if strings.Contains(body, w) {
				t.Errorf("a forge request carries the prose word %q — a value derived from suggested_fix reached the forge: %s", w, body)
			}
		}
	}

	// The report-mode entry is the only board move in the report, so ZERO
	// board writes proves report mode beat the gate approval (condition I1).
	if n := countOp(fx.graphql, "SetField"); n != 1 {
		t.Errorf("SetField calls = %d, want exactly 1 (the ordering rank write; the report-mode icebox must not move a card)", n)
	}

	// Outcome bookkeeping: hygiene + ordering applied, duplicate and
	// decomposition skipped, and EVERY candidate audited.
	if len(res.Applied) != 2 {
		t.Errorf("applied = %d (%+v), want 2", len(res.Applied), res.Applied)
	}
	if len(res.Failed) != 0 {
		t.Errorf("failed = %+v, want none", res.Failed)
	}
	if len(sink.records) != 4 {
		t.Errorf("audit records = %d, want one per candidate (4)", len(sink.records))
	}
	var sawReportMode, sawRejected bool
	for _, rec := range sink.records {
		switch rec.EntryID {
		case decompID:
			sawReportMode = true
			if rec.SkipReason != workmgmt.GroomingSkipReportMode {
				t.Errorf("decomposition skip reason = %q, want %q (report mode beats the gate approval)",
					rec.SkipReason, workmgmt.GroomingSkipReportMode)
			}
		case dupID:
			sawRejected = true
			if rec.SkipReason != workmgmt.GroomingSkipNotApproved {
				t.Errorf("duplicate skip reason = %q, want %q", rec.SkipReason, workmgmt.GroomingSkipNotApproved)
			}
		}
	}
	if !sawReportMode || !sawRejected {
		t.Error("the report-mode and rejected candidates were not both audited")
	}
}

func countOp(ops []string, want string) int {
	n := 0
	for _, op := range ops {
		if op == want {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// depends_on: additive amend + cross-layer membership agreement (#2860)
// ---------------------------------------------------------------------------

// dependsOnForge is a BODY-STATEFUL fake forge: a PATCH persists the body, so
// the next GET returns what the provider actually wrote. That is what makes the
// re-apply assertions below a real round trip rather than a canned reply — the
// same discipline TestApplyGroomingMutation_EpicLinkReapplyIsANoOp follows.
type dependsOnForge struct {
	bodies  map[int]string
	patches []string

	// Failure injectors for the #5225 transient re-settle. patch502 is the
	// number of PATCHes still to answer 502 WITHOUT applying (negative: every
	// PATCH). patch502AfterLanding is one-shot: the next PATCH APPLIES the body
	// and then answers 502, the write-landed-before-its-error shape.
	patch502             int
	patch502AfterLanding bool
}

// newDependsOnForge stands up the client + fake for a depends_on apply over one
// issue whose body is seeded by construction.
func newDependsOnForge(t *testing.T, number int, body string) (*githubclient.Client, *dependsOnForge) {
	t.Helper()
	fx := &dependsOnForge{bodies: map[int]string{number: body}}
	c := serveDependsOnForge(t, fx)
	c.HTTP = &http.Client{Timeout: 5 * time.Second}
	return c, fx
}

// serveDependsOnForge serves fx and returns a client built by githubclient.New
// with its PRODUCTION http.Client, retryTransport included (#5225 approval
// condition N3), so a PATCH count proves the transport did not also retry.
func serveDependsOnForge(t *testing.T, fx *dependsOnForge) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.PathValue("number"))
		enc, _ := json.Marshal(fx.bodies[n])
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(
			`{"number":%d,"node_id":"ISSUE_NODE","title":"t","body":%s,"state":"open","labels":[{"name":"type:feature"}]}`,
			n, enc))
	})
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.PathValue("number"))
		var params struct {
			Body *string `json:"body"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &params)
		fx.patches = append(fx.patches, string(raw))
		if fx.patch502 != 0 {
			if fx.patch502 > 0 {
				fx.patch502--
			}
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "bad gateway")
			return
		}
		if params.Body != nil {
			fx.bodies[n] = *params.Body
		}
		if fx.patch502AfterLanding {
			fx.patch502AfterLanding = false
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "bad gateway")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"number":%d,"state":"open","labels":[{"name":"type:feature"}]}`, n))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := githubclient.New(stubTokenProvider{token: "ghs_install"})
	c.BaseURL = srv.URL
	return c
}

// dependsOnApplyRequest builds a whole-report apply for ONE approved
// depends_on edge from `from` to `to`, driving the REAL core.
func dependsOnApplyRequest(from int, to string) (workmgmt.GroomingApplyRequest, string) {
	fromRef := groomingItemRef(from)
	toRef := plan.ItemRef{Type: "github_issue", ID: to}
	edge := plan.DependencyEdge{
		ID:    plan.GroomingEntryID(plan.GroomingClassDependency, "", fromRef, toRef),
		From:  fromRef,
		To:    toRef,
		Basis: "shared seam",
		Kind:  "depends_on",
	}
	report := &plan.GroomingReport{DependencyEdges: []plan.DependencyEdge{edge}}
	return workmgmt.GroomingApplyRequest{
		Target: workmgmt.Target{
			Scope: forge.FromGitHubInstallationID(99),
			Repo:  workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"},
		},
		Report:    report,
		Decisions: []workmgmt.GroomingDecision{{EntryID: edge.ID, Verdict: workmgmt.GroomingApproved}},
		Modes:     map[string]workmgmt.GroomingMode{"hygiene": workmgmt.GroomingModeAuto},
		States:    groomingStates,
	}, edge.ID
}

// dependsOnRecord finds the settled record for entryID in any bucket.
func dependsOnRecord(t *testing.T, res *workmgmt.GroomingApplyResult, entryID string) workmgmt.GroomingMutationRecord {
	t.Helper()
	for _, b := range [][]workmgmt.GroomingMutationRecord{res.Applied, res.Failed, res.Skipped, res.Refused} {
		for _, r := range b {
			if r.EntryID == entryID {
				return r
			}
		}
	}
	t.Fatalf("no record for %q in %+v", entryID, res)
	return workmgmt.GroomingMutationRecord{}
}

// TestApplyGroomingMutation_SecondDependsOnEdgeIsWrittenThenSettles is the
// #2860 done-means driven END TO END through the REAL core and the REAL
// provider over a body-stateful forge.
//
// BEFORE: ensureDependsOnMarker refused every write against a marker-bearing
// body, so an item recording three dependencies could never gain a fourth, and
// the refusal was audited as an ordinary skip — the measured 0/8 apply rate.
//
// NOW: the fourth ref is MERGED into the existing line by exactly ONE PATCH.
// Re-applying the SAME approved report then settles it through the CORE's
// membership diff (`already_applied`) with ZERO further PATCHes — the AC7
// zero-dispatch property, reached through membership rather than through a
// provider refusal.
func TestApplyGroomingMutation_SecondDependsOnEdgeIsWrittenThenSettles(t *testing.T) {
	const seeded = "## Summary\n\nWork item.\n\nDepends on: #1639, #1640, #1641\n"
	c, fx := newDependsOnForge(t, 1642, seeded)
	provider := New(c)
	req, entryID := dependsOnApplyRequest(1642, "kuhlman-labs/fishhawk#2032")

	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if rec := dependsOnRecord(t, res, entryID); rec.Outcome != workmgmt.GroomingOutcomeApplied {
		t.Fatalf("first apply outcome=%q skip=%q refuse=%q, want applied — the second edge is no longer refused",
			rec.Outcome, rec.SkipReason, rec.RefuseReason)
	}
	if len(fx.patches) != 1 {
		t.Fatalf("UpdateIssue calls = %d (%v), want exactly 1", len(fx.patches), fx.patches)
	}
	want := "## Summary\n\nWork item.\n\nDepends on: #1639, #1640, #1641, #2032\n"
	if got := fx.bodies[1642]; got != want {
		t.Errorf("persisted body =\n%q\nwant\n%q", got, want)
	}

	// RE-APPLY the same approved report against the now-mutated forge.
	fx.patches = nil
	res, err = workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeSkipped || rec.SkipReason != workmgmt.GroomingSkipAlreadyApplied {
		t.Errorf("re-apply outcome=%q reason=%q, want skipped/%s — the CORE's membership diff must settle it",
			rec.Outcome, rec.SkipReason, workmgmt.GroomingSkipAlreadyApplied)
	}
	if len(fx.patches) != 0 {
		t.Errorf("re-apply PATCHed the issue again: %v — AC7 requires ZERO dispatch", fx.patches)
	}
}

// TestApplyGroomingMutation_MembershipVerdictAgreesAcrossLayersForNonNumericRefs
// is the ONE-SHARED-NORMALIZER property asserted AT THE CORE/PROVIDER SEAM,
// over the ref shapes on which a second normalizer disagrees.
//
// WHAT IS AND IS NOT REACHABLE, verified against the shipped code rather than
// assumed. A non-numeric ref cannot be DISPATCHED through ApplyGrooming at all:
// groomingResolveItemRef refuses a depends_on target outside the apply's repo
// and emits `#N` for one inside it, so the After.Scalar reaching the provider
// is always bare-numeric. There is therefore no end-to-end apply whose OUTCOME
// turns on how a non-numeric PROPOSAL normalizes, and a test asserting one
// cannot be written. What IS reachable — and what actually broke — is a body
// that already CARRIES non-numeric refs (the filing path writes exactly those)
// being READ by both layers.
//
// So the seam this test pins is the MEMBERSHIP READ, on both sides of it, over
// the same bytes:
//
//   - the CORE's observed ref set, taken end to end out of the real
//     ApplyGrooming through the audited record's `Before.List` (which is what
//     groomingSatisfied tests membership against); and
//   - the PROVIDER's observed ref set, `dependsOnMarkerRefs`, which is what
//     appendDependsOnRef tests membership against before it splices.
//
// Both are asserted against ONE hard-coded literal — not against each other
// alone, and not against NormalizeIssueRef re-applied in the test, either of
// which could agree on a wrong answer — and then against each other, which is
// the seam claim itself.
//
// This is what makes the rows non-vacuous. Each seeded body carries BOTH
// collapsible shapes of the same cross-repo ref, `other/repo#1639` and
// `#other/repo#1639`. The rejected two-normalizer design — a provider-side
// normalizer that unconditionally prefixes `#` — maps those two DISTINCT refs
// onto the single value `#other/repo#1639`, so the provider's observed set
// stops equalling the core's and both rows go red. The outcome and persisted-
// body assertions alone would NOT catch that: the proposal is numeric, so the
// core's verdict is unchanged, and the splice preserves the surrounding bytes.
func TestApplyGroomingMutation_MembershipVerdictAgreesAcrossLayersForNonNumericRefs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		seededRefs  string
		proposedRef string
		// wantObserved is the normalized ref set BOTH layers must read out of
		// the seeded body, spelled literally. The two non-numeric entries are
		// distinct refs and must stay distinct.
		wantObserved []string
		wantOutcome  workmgmt.GroomingOutcome
		wantBody     string // "" means: byte-identical to the seeded body
	}{
		{
			name:         "numeric member of a mixed line is already applied",
			seededRefs:   "other/repo#1639, #other/repo#1639, #2032",
			proposedRef:  "kuhlman-labs/fishhawk#2032",
			wantObserved: []string{"other/repo#1639", "#other/repo#1639", "#2032"},
			wantOutcome:  workmgmt.GroomingOutcomeSkipped,
		},
		{
			name:         "numeric non-member is appended BESIDE the non-numeric refs, unmangled",
			seededRefs:   "other/repo#1639, #other/repo#1639",
			proposedRef:  "kuhlman-labs/fishhawk#2032",
			wantObserved: []string{"other/repo#1639", "#other/repo#1639"},
			wantOutcome:  workmgmt.GroomingOutcomeApplied,
			wantBody:     "## Summary\n\nDepends on: other/repo#1639, #other/repo#1639, #2032\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seeded := "## Summary\n\nDepends on: " + tc.seededRefs + "\n"
			c, fx := newDependsOnForge(t, 1642, seeded)
			provider := New(c)
			req, entryID := dependsOnApplyRequest(1642, tc.proposedRef)

			res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
			if err != nil {
				t.Fatalf("ApplyGrooming: %v", err)
			}
			rec := dependsOnRecord(t, res, entryID)

			// THE SEAM. coreRefs is the core's membership set, produced by the
			// REAL core inside the REAL apply; providerRefs is the provider's,
			// over the SAME seeded bytes. A second normalizer in either layer
			// separates them.
			coreRefs := rec.Before.List
			providerRefs := dependsOnMarkerRefs(seeded)
			if !slices.Equal(coreRefs, tc.wantObserved) {
				t.Errorf("CORE observed %q, want %q — the core normalized a non-numeric ref differently",
					coreRefs, tc.wantObserved)
			}
			if !slices.Equal(providerRefs, tc.wantObserved) {
				t.Errorf("PROVIDER observed %q, want %q — a second normalizer is deciding ref shape",
					providerRefs, tc.wantObserved)
			}
			if !slices.Equal(coreRefs, providerRefs) {
				t.Fatalf("the layers DISAGREE about membership over %q: core=%q provider=%q",
					seeded, coreRefs, providerRefs)
			}

			if rec.Outcome != tc.wantOutcome {
				t.Fatalf("outcome=%q skip=%q refuse=%q, want %q — the layers disagreed about membership",
					rec.Outcome, rec.SkipReason, rec.RefuseReason, tc.wantOutcome)
			}
			if tc.wantOutcome == workmgmt.GroomingOutcomeSkipped {
				if rec.SkipReason != workmgmt.GroomingSkipAlreadyApplied {
					t.Errorf("skip reason = %q, want %q", rec.SkipReason, workmgmt.GroomingSkipAlreadyApplied)
				}
				if len(fx.patches) != 0 {
					t.Errorf("an already-recorded ref still PATCHed: %v", fx.patches)
				}
				if got := fx.bodies[1642]; got != seeded {
					t.Errorf("body mutated:\n%q", got)
				}
				return
			}
			if len(fx.patches) != 1 {
				t.Fatalf("UpdateIssue calls = %d (%v), want exactly 1", len(fx.patches), fx.patches)
			}
			if got := fx.bodies[1642]; got != tc.wantBody {
				t.Errorf("persisted body =\n%q\nwant\n%q", got, tc.wantBody)
			}
		})
	}
}

// TestAppendDependsOnRef_DoesNotCollapseNonNumericShapes is the DISCRIMINATING
// unit for the one-shared-normalizer property, at the layer where a non-numeric
// ref is actually reachable: a marker line the FILING path wrote.
//
// A provider-side normalizer that unconditionally prefixed `#` — the rejected
// two-normalizer design — would map `other/repo#1639` and `#other/repo#1639`
// onto ONE value, so the second would be reported as already a member of a body
// carrying only the first, and an append would emit the mangled
// `#other/repo#1639`. Both directions are asserted on the resulting BYTES.
func TestAppendDependsOnRef_DoesNotCollapseNonNumericShapes(t *testing.T) {
	for _, tc := range []struct{ seeded, proposed, want string }{
		{"other/repo#1639", "#other/repo#1639", "Depends on: other/repo#1639, #other/repo#1639\n"},
		{"#other/repo#1639", "other/repo#1639", "Depends on: #other/repo#1639, other/repo#1639\n"},
	} {
		body := "Depends on: " + tc.seeded + "\n"
		got, changed := appendDependsOnRef(body, tc.proposed)
		if !changed {
			t.Errorf("appending %q to a line holding %q reported no change — the two shapes were collapsed",
				tc.proposed, tc.seeded)
		}
		if got != tc.want {
			t.Errorf("body =\n%q\nwant\n%q", got, tc.want)
		}
		// The same-shape control: appending the SEEDED ref to ITSELF must be a
		// no-op, so the assertion above cannot pass merely by never comparing.
		if got, changed := appendDependsOnRef(body, tc.seeded); changed || got != body {
			t.Errorf("appending %q to itself changed the body: changed=%t body=%q", tc.seeded, changed, got)
		}
	}
}

// ---------------------------------------------------------------------------
// CROSS-BOUNDARY: epic_link idempotence over read -> diff -> write (#2952)
// ---------------------------------------------------------------------------

// epicLinkForge is an httptest GitHub for the epic-link end-to-end: it serves
// the REST issue read (body + node id), the IssueParent GraphQL query, the
// AddSubIssue mutation, and any body PATCH — recording which mutations ran.
type epicLinkForge struct {
	patches     []string
	addSubCalls int
	parentCalls int
}

// newEpicLinkForge stands up the surface an epic-link apply touches over ONE
// issue whose body is seeded by construction. structuralParent > 0 makes
// IssueParent answer that parent; 0 makes it answer null. capError makes
// AddSubIssue reject with GitHub's own 100-sub-issue-cap message.
func newEpicLinkForge(t *testing.T, number int, body string, structuralParent int, capError bool) (*githubclient.Client, *epicLinkForge) {
	t.Helper()
	fx := &epicLinkForge{}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.PathValue("number"))
		bodyJSON := `""`
		if n == number {
			enc, _ := json.Marshal(body)
			bodyJSON = string(enc)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(
			`{"number":%d,"node_id":"NODE_%d","title":"t","body":%s,"state":"open","labels":[{"name":"type:feature"}]}`,
			n, n, bodyJSON))
	})
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		fx.patches = append(fx.patches, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":1,"state":"open"}`)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(b.Query, "IssueParent"):
			fx.parentCalls++
			if structuralParent > 0 {
				_, _ = io.WriteString(w, fmt.Sprintf(
					`{"data":{"repository":{"issue":{"parent":{"number":%d,"title":"epic"}}}}}`, structuralParent))
			} else {
				_, _ = io.WriteString(w, `{"data":{"repository":{"issue":{"parent":null}}}}`)
			}
		case strings.Contains(b.Query, "AddSubIssue"):
			fx.addSubCalls++
			if capError {
				_, _ = io.WriteString(w, `{"errors":[{"message":"Parent cannot have more than 100 sub-issues"}]}`)
			} else {
				_, _ = io.WriteString(w, `{"data":{"addSubIssue":{"issue":{"id":"X"}}}}`)
			}
		default:
			_, _ = io.WriteString(w, `{"data":{}}`)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := githubclient.New(stubTokenProvider{token: "ghs_install"})
	c.BaseURL = srv.URL
	c.HTTP = &http.Client{Timeout: 5 * time.Second}
	return c, fx
}

// epicLinkApplyRequest builds a whole-report apply for ONE approved epic-link
// hygiene defect against `number`, driving the REAL core.
func epicLinkApplyRequest(number int, parentEpic string) (workmgmt.GroomingApplyRequest, string) {
	itemRef := groomingItemRef(number)
	defect := plan.HygieneDefect{
		ID:      plan.GroomingEntryID(plan.GroomingClassHygiene, "unlinked_parent_epic", itemRef),
		ItemRef: itemRef,
		Defect:  "unlinked_parent_epic",
		Detail:  "no parent epic link recorded",
		Fix:     &plan.HygieneFix{ParentEpic: parentEpic},
	}
	report := &plan.GroomingReport{HygieneDefects: []plan.HygieneDefect{defect}}
	return workmgmt.GroomingApplyRequest{
		Target: workmgmt.Target{
			Scope: forge.FromGitHubInstallationID(99),
			Repo:  workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"},
		},
		Report:    report,
		Decisions: []workmgmt.GroomingDecision{{EntryID: defect.ID, Verdict: workmgmt.GroomingApproved}},
		Modes:     map[string]workmgmt.GroomingMode{"hygiene": workmgmt.GroomingModeAuto},
		States:    groomingStates,
	}, defect.ID
}

// TestApplyGrooming_EpicLinkBodyMarkedButUnlinkedFailsOnTheCap is the #2952
// cross-boundary done-means, driven END TO END through the REAL core, the REAL
// provider and a REAL *githubclient.Client against an httptest forge. Per-layer
// units would each pass while the read/diff/write seam disagreed — which is
// exactly the shipped defect: a body-marked-but-structurally-unlinked item read
// as already_applied.
//
// CAP ARM: body carries `Parent epic: #389`, IssueParent answers NULL, and
// addSubIssue rejects with GitHub's own 100-sub-issue-cap message. The audited
// row must be outcome=FAILED carrying that message, with the divergent
// before={scalar:"", list:["#389"]} — NOT skipped/already_applied.
//
// SIBLING ARM: IssueParent answers #389 (the parent IS linked). The row must be
// skipped/already_applied with ZERO forge writes.
func TestApplyGrooming_EpicLinkBodyMarkedButUnlinkedFailsOnTheCap(t *testing.T) {
	const markedBody = "## Summary\n\nWork item.\n\nParent epic: #389"

	// CAP ARM: marker present, no structural parent, addSubIssue hits the cap.
	c, fx := newEpicLinkForge(t, 819, markedBody, 0, true)
	provider := New(c)
	req, entryID := epicLinkApplyRequest(819, "#389")

	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("ApplyGrooming: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("outcome=%q skip=%q, want FAILED — a body-marked-but-unlinked item must ATTEMPT the write, not report already_applied",
			rec.Outcome, rec.SkipReason)
	}
	if !strings.Contains(rec.Error, "Parent cannot have more than 100 sub-issues") {
		t.Errorf("error = %q, want the forge's own 100-sub-issue-cap message", rec.Error)
	}
	// The DIVERGENCE is visible in the audited before: no structural parent, but
	// the body marker names #389.
	if rec.Before.Scalar != "" {
		t.Errorf("before.scalar = %q, want empty — there is no structural parent", rec.Before.Scalar)
	}
	if len(rec.Before.List) != 1 || rec.Before.List[0] != "#389" {
		t.Errorf("before.list = %v, want [#389] — the body marker, reported separately from the structural parent", rec.Before.List)
	}
	if fx.addSubCalls == 0 {
		t.Error("addSubIssue was never attempted; the marker-but-no-edge case must take the write path")
	}

	// SIBLING ARM: the parent IS structurally linked -> already_applied, ZERO writes.
	c2, fx2 := newEpicLinkForge(t, 819, markedBody, 389, false)
	provider2 := New(c2)
	req2, entryID2 := epicLinkApplyRequest(819, "#389")

	res2, err := workmgmt.ApplyGrooming(context.Background(), provider2, provider2, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("ApplyGrooming (sibling): %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID2)
	if rec2.Outcome != workmgmt.GroomingOutcomeSkipped || rec2.SkipReason != workmgmt.GroomingSkipAlreadyApplied {
		t.Fatalf("sibling outcome=%q reason=%q, want skipped/%s",
			rec2.Outcome, rec2.SkipReason, workmgmt.GroomingSkipAlreadyApplied)
	}
	if fx2.addSubCalls != 0 || len(fx2.patches) != 0 {
		t.Errorf("an already-linked epic still wrote: addSubIssue=%d patches=%v", fx2.addSubCalls, fx2.patches)
	}
	if rec2.Before.Scalar != "#389" {
		t.Errorf("sibling before.scalar = %q, want #389 — the structural parent is the authority", rec2.Before.Scalar)
	}
}

// ---------------------------------------------------------------------------
// #2810: convergence after a PARTIAL WRITE (epic-link + board-place)
//
// The headline coverage is TWO GENUINE TWO-APPLY SEQUENCES driven through the
// REAL workmgmt.ApplyGrooming core and the REAL Provider against a STATEFUL
// httptest forge that PERSISTS step one between the applies. Asserting only the
// first apply's error is exactly what let this defect ship: the tracker was left
// half-written and no test ever asked what the NEXT apply did with it.
// ---------------------------------------------------------------------------

// partialWriteForge is a STATE-BEARING GitHub: the board membership, the column,
// the issue body and the structural parent all PERSIST across requests, and each
// second-step write can be failed ONCE. That is what makes the second apply a
// real retry against the state the first apply actually left, rather than a
// canned reply chosen by the test.
type partialWriteForge struct {
	onBoard          bool
	column           string
	body             string
	structuralParent string // "#389" or ""

	// One-shot failure injectors for the SECOND step of each multi-step
	// mutation. Each fires at most once, so apply 2 runs against a healthy forge.
	failSetField bool
	failPatch    bool
	// failSubIssueAfterLanding is one-shot (#5225): AddSubIssue RECORDS the
	// structural parent and then answers 502, an edge that landed before its
	// error.
	failSubIssueAfterLanding bool
	// failSubIssueBeforeLanding is one-shot (#5454): AddSubIssue answers 502
	// WITHOUT recording the edge, a write that failed before it landed.
	failSubIssueBeforeLanding bool
	// failConfirmParentRead (#5454): when an AddSubIssue failure injector fires,
	// it ARMS a one-shot 502 of the NEXT IssueParent call. The pre-dispatch and
	// provider pre-reads precede the link, so they stay healthy and only the
	// provider's confirm read fails (the double-fault residual).
	failConfirmParentRead bool
	confirmReadArmed      bool
	// subIssueErrorEnvelopeAfterLanding is one-shot (#5454): AddSubIssue RECORDS
	// the edge and answers HTTP 200 with a GraphQL `errors` envelope, which
	// githubclient surfaces as ErrValidation, a deterministic refusal.
	subIssueErrorEnvelopeAfterLanding bool
	// subIssueRecordsParent, when non-empty, OVERRIDES the parent AddSubIssue
	// records ("#390"), modelling a DIFFERENT parent observed after the write.
	subIssueRecordsParent string
	// failParentLookupLinkedBy is one-shot (#5454 MM4): the GET of THIS issue
	// number (the proposed parent, e.g. "389") answers 502, and at that moment
	// ANOTHER ACTOR links the item under it, so structuralParent becomes
	// "#<number>" even though this system never issued an AddSubIssue.
	failParentLookupLinkedBy string

	// dropOption, when non-empty, OMITS that column from every subsequent
	// ProjectFields response — the renamed/removed-option induction the
	// live-validation walk in README.md recommends. It is a forge-side change,
	// so it can be flipped BETWEEN applies to model a human renaming the column
	// after this system left a card half-placed.
	dropOption string

	graphql []string // one operation name per GraphQL call
	patches int
}

// newPartialWriteForge stands up the REST + GraphQL surface both multi-step
// grooming mutations touch, over mutable state.
func newPartialWriteForge(t *testing.T, fx *partialWriteForge) *githubclient.Client {
	t.Helper()
	c := servePartialWriteForge(t, fx)
	c.HTTP = &http.Client{Timeout: 5 * time.Second}
	return c
}

// servePartialWriteForge serves fx through a client keeping githubclient.New's
// PRODUCTION http.Client, retryTransport included (#5225 approval condition N3).
func servePartialWriteForge(t *testing.T, fx *partialWriteForge) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	// The board options the two board tests use, and the reverse map SetField
	// needs to turn an option id back into the column name it persists.
	options := map[string]string{"Backlog": "OPT_BACKLOG", "In Progress": "OPT_IN_PROGRESS", "Icebox": "OPT_ICEBOX"}
	names := map[string]string{}
	for name, id := range options {
		names[id] = name
	}

	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		if fx.failParentLookupLinkedBy != "" && r.PathValue("number") == fx.failParentLookupLinkedBy {
			fx.structuralParent = "#" + fx.failParentLookupLinkedBy
			fx.failParentLookupLinkedBy = ""
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "bad gateway")
			return
		}
		enc, _ := json.Marshal(fx.body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(
			// The node id CARRIES the number, so AddSubIssue below can record
			// WHICH parent the edge was written against rather than a constant.
			`{"number":%s,"node_id":"NODE_%s","title":"t","body":%s,"state":"open","labels":[{"name":"type:feature"}]}`,
			r.PathValue("number"), r.PathValue("number"), enc))
	})
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		fx.patches++
		if fx.failPatch {
			fx.failPatch = false
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"injected marker write failure"}`)
			return
		}
		var params struct {
			Body *string `json:"body"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &params)
		if params.Body != nil {
			fx.body = *params.Body
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":1,"state":"open","labels":[{"name":"type:feature"}]}`)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string
			Variables map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "ProjectFields"):
			fx.graphql = append(fx.graphql, "ProjectFields")
			// Rendered from `options` (minus fx.dropOption) rather than a fixed
			// literal, so a column can disappear from the board mid-sequence.
			var opts []string
			for _, name := range sortedKeys(options) {
				if name == fx.dropOption {
					continue
				}
				opts = append(opts, `{"id":"`+options[name]+`","name":"`+name+`"}`)
			}
			_, _ = io.WriteString(w, `{"data":{"user":{"projectV2":{"id":"PROJ","field":{"id":"FIELD","options":[`+
				strings.Join(opts, ",")+`]}}}}}`)
		case strings.Contains(body.Query, "projectItems"):
			fx.graphql = append(fx.graphql, "ProjectItemStatus")
			if !fx.onBoard {
				_, _ = io.WriteString(w, `{"data":{"node":{"projectItems":{"nodes":[]}}}}`)
				return
			}
			// An UNSET column is a NULL fieldValueByName — the half-written
			// shape, distinct from a column whose value happens to be empty.
			field := "null"
			if fx.column != "" {
				field = `{"name":"` + fx.column + `"}`
			}
			_, _ = io.WriteString(w, `{"data":{"node":{"projectItems":{"nodes":[`+
				`{"id":"ITEM","project":{"id":"PROJ"},"fieldValueByName":`+field+`}]}}}}`)
		case strings.Contains(body.Query, "AddItem"):
			fx.graphql = append(fx.graphql, "AddItem")
			fx.onBoard = true
			_, _ = io.WriteString(w, `{"data":{"addProjectV2ItemById":{"item":{"id":"ITEM"}}}}`)
		case strings.Contains(body.Query, "SetField"):
			fx.graphql = append(fx.graphql, "SetField")
			if fx.failSetField {
				fx.failSetField = false
				_, _ = io.WriteString(w, `{"errors":[{"message":"injected column write failure"}]}`)
				return
			}
			if id, ok := body.Variables["optionId"].(string); ok {
				fx.column = names[id]
			}
			_, _ = io.WriteString(w, `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"ITEM"}}}}`)
		case strings.Contains(body.Query, "IssueParent"):
			fx.graphql = append(fx.graphql, "IssueParent")
			if fx.confirmReadArmed {
				fx.confirmReadArmed = false
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "bad gateway")
				return
			}
			if fx.structuralParent == "" {
				_, _ = io.WriteString(w, `{"data":{"repository":{"issue":{"parent":null}}}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"repository":{"issue":{"parent":{"number":`+
				strings.TrimPrefix(fx.structuralParent, "#")+`,"title":"epic"}}}}}`)
		case strings.Contains(body.Query, "AddSubIssue"):
			fx.graphql = append(fx.graphql, "AddSubIssue")
			if fx.failSubIssueBeforeLanding {
				fx.failSubIssueBeforeLanding = false
				fx.confirmReadArmed = fx.failConfirmParentRead
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "bad gateway")
				return
			}
			if v, ok := body.Variables["issueId"].(string); ok {
				fx.structuralParent = "#" + strings.TrimPrefix(v, "NODE_")
			}
			if fx.subIssueRecordsParent != "" {
				fx.structuralParent = fx.subIssueRecordsParent
			}
			if fx.failSubIssueAfterLanding {
				fx.failSubIssueAfterLanding = false
				fx.confirmReadArmed = fx.failConfirmParentRead
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "bad gateway")
				return
			}
			if fx.subIssueErrorEnvelopeAfterLanding {
				fx.subIssueErrorEnvelopeAfterLanding = false
				_, _ = io.WriteString(w, `{"errors":[{"message":"injected deterministic sub-issue refusal"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"addSubIssue":{"issue":{"id":"NODE_389"}}}}`)
		default:
			fx.graphql = append(fx.graphql, "unknown")
			_, _ = io.WriteString(w, `{"data":{}}`)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := githubclient.New(stubTokenProvider{token: "ghs_install"})
	c.BaseURL = srv.URL
	c.ProjectsToken = "pat_projects"
	return c
}

// partialWriteTarget is the apply target both #2810 sequences use.
func partialWriteTarget() workmgmt.Target {
	return workmgmt.Target{
		Scope:   forge.FromGitHubInstallationID(99),
		Repo:    workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"},
		Project: &workmgmt.Project{Owner: "kuhlman-labs", OwnerType: "user", Number: 7},
	}
}

// boardPlaceApply builds a whole-report apply for ONE approved board_place of
// item `number` into the CANONICAL state `column` (which resolveGroomingRequest
// maps through the States map to the board's own option), with the entry id
// RECOMPUTED through
// plan.GroomingEntryID — never a hand-copied string — so the run-over-run join
// the ledger depends on is EXERCISED rather than assumed.
func boardPlaceApply(number int, column string, prior map[string][]workmgmt.GroomingMutationStep) (workmgmt.GroomingApplyRequest, string) {
	ref := groomingItemRef(number)
	id := plan.GroomingEntryID(plan.GroomingClassHygiene, "unboarded", ref)
	report := &plan.GroomingReport{HygieneDefects: []plan.HygieneDefect{{
		ID: id, ItemRef: ref, Defect: "unboarded", Detail: "off board",
		SuggestedFix: "board it", Fix: &plan.HygieneFix{BoardState: column},
	}}}
	return workmgmt.GroomingApplyRequest{
		Target:     partialWriteTarget(),
		Report:     report,
		Decisions:  []workmgmt.GroomingDecision{{EntryID: id, Verdict: workmgmt.GroomingApproved}},
		Modes:      map[string]workmgmt.GroomingMode{"hygiene": workmgmt.GroomingModeAuto},
		States:     groomingStates,
		PriorSteps: prior,
	}, id
}

// epicLinkApply builds a whole-report apply for ONE approved epic_link, with the
// entry id likewise recomputed through plan.GroomingEntryID.
func epicLinkApply(number int, parent string, prior map[string][]workmgmt.GroomingMutationStep) (workmgmt.GroomingApplyRequest, string) {
	ref := groomingItemRef(number)
	id := plan.GroomingEntryID(plan.GroomingClassHygiene, "unlinked_parent_epic", ref)
	report := &plan.GroomingReport{HygieneDefects: []plan.HygieneDefect{{
		ID: id, ItemRef: ref, Defect: "unlinked_parent_epic", Detail: "no parent",
		SuggestedFix: "link it", Fix: &plan.HygieneFix{ParentEpic: parent},
	}}}
	return workmgmt.GroomingApplyRequest{
		Target:     partialWriteTarget(),
		Report:     report,
		Decisions:  []workmgmt.GroomingDecision{{EntryID: id, Verdict: workmgmt.GroomingApproved}},
		Modes:      map[string]workmgmt.GroomingMode{"hygiene": workmgmt.GroomingModeAuto},
		States:     groomingStates,
		PriorSteps: prior,
	}, id
}

// ledgerFromRecord builds the PriorSteps map from the FIRST apply's RECORDED
// audit row — not from a hand-written literal — so the evidence the second apply
// consumes is the evidence the first apply actually produced.
func ledgerFromRecord(rec workmgmt.GroomingMutationRecord) map[string][]workmgmt.GroomingMutationStep {
	return map[string][]workmgmt.GroomingMutationStep{rec.EntryID: rec.StepsLanded}
}

// TestApplyGrooming_BoardPlacePartialWriteConvergesOnRetry is #2810's board
// half, end to end: apply 1 lands AddItem and fails the column write, leaving an
// on-board column-less card; apply 2, holding the ledger apply 1 recorded,
// FINISHES it — and does so WITHOUT re-adding the card.
func TestApplyGrooming_BoardPlacePartialWriteConvergesOnRetry(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSetField: true}
	provider := New(newPartialWriteForge(t, fx))

	req1, entryID := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, nil)
	sink1 := &recordingSink{}
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, sink1, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if rec1.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("apply 1 outcome = %q, want failed (the column write was injected to fail)", rec1.Outcome)
	}
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepBoardItemAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s]", rec1.StepsLanded, workmgmt.GroomingStepBoardItemAdded)
	}
	// STATE READ-BACK, not error identity: the card IS on the board and the
	// column is STILL unset — the half-written shape the resume must recognize.
	if !fx.onBoard || fx.column != "" {
		t.Fatalf("after apply 1: onBoard=%t column=%q, want on-board with an unset column", fx.onBoard, fx.column)
	}

	adds := countOp(fx.graphql, "AddItem")
	req2, entryID2 := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, ledgerFromRecord(rec1))
	if entryID2 != entryID {
		t.Fatalf("entry id changed across runs (%q -> %q); the ledger join is not run-stable", entryID, entryID2)
	}
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeApplied {
		t.Fatalf("apply 2 outcome = %q (%+v), want applied — the half-written placement must converge", rec2.Outcome, rec2)
	}
	if fx.column != "Backlog" {
		t.Errorf("column after apply 2 = %q, want %q", fx.column, "Backlog")
	}
	// NO SECOND AddItem: the resume writes the column against the item id the
	// pre-write read returned, making no idempotence claim about
	// addProjectV2ItemById.
	if got := countOp(fx.graphql, "AddItem"); got != adds {
		t.Errorf("AddItem calls = %d, want %d (the resume must not re-add an already-boarded card)", got, adds)
	}
}

// TestApplyGrooming_EpicLinkPartialWriteConvergesOnRetry is #2810's epic half:
// apply 1 lands AddSubIssue and fails the marker PATCH; apply 2 stamps ONLY the
// marker, with no second AddSubIssue.
func TestApplyGrooming_EpicLinkPartialWriteConvergesOnRetry(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failPatch: true}
	provider := New(newPartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if rec1.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("apply 1 outcome = %q, want failed (the marker write was injected to fail)", rec1.Outcome)
	}
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepEpicEdgeAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s]", rec1.StepsLanded, workmgmt.GroomingStepEpicEdgeAdded)
	}
	// STATE READ-BACK: the structural edge landed and the body carries NO marker.
	if fx.structuralParent != "#389" {
		t.Fatalf("structural parent after apply 1 = %q, want #389", fx.structuralParent)
	}
	if strings.Contains(fx.body, "Parent epic:") {
		t.Fatalf("body after apply 1 = %q, want no marker (the PATCH was injected to fail)", fx.body)
	}

	links := countOp(fx.graphql, "AddSubIssue")
	req2, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeApplied {
		t.Fatalf("apply 2 outcome = %q (%+v), want applied — the half-written link must converge to a marker", rec2.Outcome, rec2)
	}
	if n := strings.Count(fx.body, "Parent epic:"); n != 1 {
		t.Errorf("marker lines after apply 2 = %d in %q, want exactly 1", n, fx.body)
	}
	if !strings.Contains(fx.body, "Parent epic: #389") {
		t.Errorf("body after apply 2 = %q, want the #389 marker", fx.body)
	}
	if got := countOp(fx.graphql, "AddSubIssue"); got != links {
		t.Errorf("AddSubIssue calls = %d, want %d (the resume must not re-link an existing edge)", got, links)
	}
}

// TestApplyGrooming_EpicLinkResumeRefusesADivergentMarker is the fix-up pass's
// control for the edge the resume newly made reachable: a body whose marker
// names a DIFFERENT parent.
//
// It is a GENUINE two-apply sequence over the stateful forge — apply 1 lands the
// edge and fails the marker PATCH, then a HUMAN stamps `Parent epic: #390`
// between the applies — because that is the only way this state arises.
//
// WHY IT MUST NOT RESUME. `!markerNames` is true of an absent marker AND of a
// divergent one, but ensureParentEpicMarker is idempotent on the MARKER, not on
// the parent: it would return the #390 body UNCHANGED, the PATCH would write the
// same bytes back, and the branch would report APPLIED over a body still
// claiming #390. The assertions are therefore the AUDIT OUTCOME plus the PATCH
// COUNT, not the body alone — the body is byte-identical either way, which is
// precisely the defect (a control whose effect is a write that changes nothing
// is invisible to a body diff).
func TestApplyGrooming_EpicLinkResumeRefusesADivergentMarker(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failPatch: true}
	provider := New(newPartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepEpicEdgeAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s]", rec1.StepsLanded, workmgmt.GroomingStepEpicEdgeAdded)
	}

	// A HUMAN records a DIFFERENT parent in the body between the two applies.
	const humanBody = "## Summary\n\nParent epic: #390"
	fx.body = humanBody
	patchesBefore := fx.patches

	req2, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Errorf("apply 2 outcome = %q (%+v), want failed: a divergent marker must not be resumed over",
			rec2.Outcome, rec2)
	}
	if !strings.Contains(rec2.Error, "#390") || !strings.Contains(rec2.Error, "already records parent epic") {
		t.Errorf("apply 2 error = %q, want the typed parent-epic conflict naming #390", rec2.Error)
	}
	if len(rec2.StepsLanded) != 0 {
		t.Errorf("apply 2 steps_landed = %v, want none: the refusal ERASES the stale evidence", rec2.StepsLanded)
	}
	// COMMITTED STATE: the human's marker is untouched, and no PATCH was sent at
	// all — the discriminator, since a resumed PATCH would have written these
	// same bytes back and audited itself as applied.
	if fx.body != humanBody {
		t.Errorf("body after apply 2 = %q, want the human's %q", fx.body, humanBody)
	}
	if fx.patches != patchesBefore {
		t.Errorf("body PATCHes = %d, want %d (the refusal must write nothing)", fx.patches, patchesBefore)
	}
	if n := countOp(fx.graphql, "AddSubIssue"); n != 1 {
		t.Errorf("AddSubIssue calls = %d, want 1 (only apply 1's edge)", n)
	}
}

// TestApplyGrooming_BoardPlaceWithoutLedgerEvidenceRefuses is COUNTERFACTUAL (a),
// and the case the whole design exists to protect: an on-board column-less card
// with NO ledger evidence is a HUMAN's placement, and must be left alone.
//
// It asserts COMMITTED STATE (the column is still unset when read back AFTER the
// call), not error identity — a control that fires and one that is rolled back
// return the same envelope.
func TestApplyGrooming_BoardPlaceWithoutLedgerEvidenceRefuses(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", onBoard: true, column: ""}
	provider := New(newPartialWriteForge(t, fx))

	req, entryID := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, nil) // NO evidence.
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeRefused || rec.RefuseReason != workmgmt.GroomingSkipManualPlacementPreserved {
		t.Errorf("outcome/reason = %q/%q, want refused/%s", rec.Outcome, rec.RefuseReason,
			workmgmt.GroomingSkipManualPlacementPreserved)
	}
	if fx.column != "" {
		t.Errorf("column after the refusal = %q, want it STILL unset — a human's placement was overwritten", fx.column)
	}
	if n := countOp(fx.graphql, "SetField"); n != 0 {
		t.Errorf("SetField calls = %d, want 0", n)
	}
}

// TestApplyGrooming_BoardPlaceResumeRequiresAnUnsetColumn is COUNTERFACTUAL (b):
// evidence present, but the card sits at a REAL column — so it is NOT the shape
// our half-write leaves, and the resume must not fire.
func TestApplyGrooming_BoardPlaceResumeRequiresAnUnsetColumn(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", onBoard: true, column: "In Progress"}
	provider := New(newPartialWriteForge(t, fx))

	req, entryID := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog,
		map[string][]workmgmt.GroomingMutationStep{})
	// Evidence keyed to the real entry id, present and correct.
	req.PriorSteps[entryID] = []workmgmt.GroomingMutationStep{workmgmt.GroomingStepBoardItemAdded}
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeRefused {
		t.Errorf("outcome = %q (%+v), want refused: a card at a real column is not a half-write", rec.Outcome, rec)
	}
	if fx.column != "In Progress" {
		t.Errorf("column after the call = %q, want it unchanged at %q", fx.column, "In Progress")
	}
}

// TestApplyGrooming_IceboxIsNotReroutedByLedgerEvidence is COUNTERFACTUAL (c):
// an ICEBOX candidate (a NON-empty expected-from set) sitting outside that set,
// with board_item_added evidence present, must STILL refuse. The icebox arm is a
// single-step move of an already-boarded card; it has no partial-write shape,
// and #2810 does not touch it.
//
// THE CARD IS DELIBERATELY COLUMN-UNSET, not parked at some other real column:
// an unset column is EXACTLY the shape the board resume arm matches, so the ONLY
// thing refusing here is the non-empty expected-from set. Seeding a real column
// instead would leave the test green under the deletion of that condition —
// refused by the unset-column check for an unrelated reason.
func TestApplyGrooming_IceboxIsNotReroutedByLedgerEvidence(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", onBoard: true, column: ""}
	provider := New(newPartialWriteForge(t, fx))

	ref := groomingItemRef(2241)
	id := plan.GroomingEntryID(plan.GroomingClassDecomposition, "", ref)
	report := &plan.GroomingReport{DecompositionSuggestions: []plan.DecompositionSuggestion{{
		ID: id, ItemRef: ref, Rationale: "too big",
		ProposedChildren: []plan.DecompositionChild{{Title: "a", ScopeHint: "x"}, {Title: "b", ScopeHint: "y"}},
	}}}
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{},
		workmgmt.GroomingApplyRequest{
			Target:       partialWriteTarget(),
			Report:       report,
			Decisions:    []workmgmt.GroomingDecision{{EntryID: id, Verdict: workmgmt.GroomingApproved}},
			Modes:        map[string]workmgmt.GroomingMode{"scoping": workmgmt.GroomingModeAuto},
			States:       groomingStates,
			IceboxColumn: "Icebox",
			PriorSteps: map[string][]workmgmt.GroomingMutationStep{
				id: {workmgmt.GroomingStepBoardItemAdded},
			},
		})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rec := dependsOnRecord(t, res, id)
	if rec.Outcome != workmgmt.GroomingOutcomeRefused {
		t.Errorf("outcome = %q (%+v), want refused: an icebox move must not be rerouted by board_item_added evidence",
			rec.Outcome, rec)
	}
	// COMMITTED STATE, not error identity: the card must not have been moved to
	// the icebox column behind the refusal.
	if fx.column != "" {
		t.Errorf("column after the call = %q, want it STILL unset", fx.column)
	}
}

// TestApplyGrooming_EpicLinkWithoutLedgerEvidenceSkips is COUNTERFACTUAL (d): a
// structurally-linked item with no marker and NO evidence settles as
// already_applied with ZERO body PATCHes — the fail-closed answer when a human
// could equally have removed the marker.
func TestApplyGrooming_EpicLinkWithoutLedgerEvidenceSkips(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", structuralParent: "#389"}
	provider := New(newPartialWriteForge(t, fx))

	req, entryID := epicLinkApply(2237, "#389", nil) // NO evidence.
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeSkipped || rec.SkipReason != workmgmt.GroomingSkipAlreadyApplied {
		t.Errorf("outcome/reason = %q/%q, want skipped/%s", rec.Outcome, rec.SkipReason,
			workmgmt.GroomingSkipAlreadyApplied)
	}
	if fx.patches != 0 {
		t.Errorf("body PATCHes = %d, want 0", fx.patches)
	}
	if strings.Contains(fx.body, "Parent epic:") {
		t.Errorf("body = %q, want the marker STILL absent", fx.body)
	}
}

// TestApplyGroomingMutation_ProviderResumeMirrorRequiresEvidence is
// COUNTERFACTUAL (e): the provider's OWN defence-in-depth mirror, called
// DIRECTLY (bypassing the core) with EMPTY ResumeSteps, must refuse.
func TestApplyGroomingMutation_ProviderResumeMirrorRequiresEvidence(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", onBoard: true, column: ""}
	provider := New(newPartialWriteForge(t, fx))

	req := groomingRequest(workmgmt.GroomingKindBoardPlace, workmgmt.GroomingValue{Scalar: "Backlog"})
	res, err := provider.ApplyGroomingMutation(context.Background(), req) // no ResumeSteps
	if err != nil {
		t.Fatalf("ApplyGroomingMutation: %v", err)
	}
	if res == nil || !res.Refused || res.RefuseReason != "manual_placement_preserved" {
		t.Fatalf("result = %+v, want a manual_placement_preserved refusal", res)
	}
	if fx.column != "" {
		t.Errorf("column after the refusal = %q, want it still unset", fx.column)
	}

	// The POSITIVE arm, so the mirror is shown to be evidence-gated rather than
	// simply broken: the SAME request carrying the evidence writes the column.
	req.ResumeSteps = []workmgmt.GroomingMutationStep{workmgmt.GroomingStepBoardItemAdded}
	res, err = provider.ApplyGroomingMutation(context.Background(), req)
	if err != nil {
		t.Fatalf("ApplyGroomingMutation (resuming): %v", err)
	}
	if res == nil || !res.Applied {
		t.Fatalf("result = %+v, want applied", res)
	}
	if fx.column != "Backlog" {
		t.Errorf("column = %q, want %q", fx.column, "Backlog")
	}
}

// TestApplyGrooming_BoardResumeRefusesAColumnMissingFromTheBoard is the fix-up
// pass's control for the resume write's option-id lookup.
//
// It is a GENUINE two-apply sequence over the stateful forge, with the board's
// option set changed BETWEEN the applies — the renamed-column induction the
// live-validation walk recommends — because that is how this state actually
// arises: apply 1 leaves the card on-board and column-unset against a board that
// HAS the column, and only then does the column go away.
//
// WHAT IT PINS. The resume write must not send an EMPTY option id: the resolved
// option is validated (and bound) BEFORE the resume arm, so a column absent from
// the board draws the named refusal and writes nothing. The assertions are the
// audit outcome, the SetField COUNT and the read-back column — not error
// identity alone, because an unguarded lookup would send `optionId: ""` and the
// forge would answer 200, leaving no error to identify.
func TestApplyGrooming_BoardResumeRefusesAColumnMissingFromTheBoard(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSetField: true}
	provider := New(newPartialWriteForge(t, fx))

	req1, entryID := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, nil)
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepBoardItemAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s]", rec1.StepsLanded, workmgmt.GroomingStepBoardItemAdded)
	}
	if !fx.onBoard || fx.column != "" {
		t.Fatalf("after apply 1: onBoard=%t column=%q, want on-board with an unset column", fx.onBoard, fx.column)
	}

	// A HUMAN renames the target column away between the applies.
	fx.dropOption = "Backlog"
	setsBefore := countOp(fx.graphql, "SetField")

	req2, _ := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Errorf("apply 2 outcome = %q (%+v), want failed: the target column is no longer on the board", rec2.Outcome, rec2)
	}
	if !strings.Contains(rec2.Error, `"Backlog" is not a Status option`) || !strings.Contains(rec2.Error, "available:") {
		t.Errorf("apply 2 error = %q, want the named unknown-column refusal listing the valid options", rec2.Error)
	}
	// COMMITTED STATE: no write was attempted at all. An unguarded lookup would
	// have called SetField with an empty option id.
	if got := countOp(fx.graphql, "SetField"); got != setsBefore {
		t.Errorf("SetField calls = %d, want %d (the refusal must write nothing)", got, setsBefore)
	}
	if fx.column != "" {
		t.Errorf("column after apply 2 = %q, want it STILL unset", fx.column)
	}
}

// TestApplyGrooming_BoardPlaceResumeWriteFailureStillConverges pins the board
// arm of the fix-up's second control: a RESUME write that itself fails must
// record the SAME landed step, so the ledger survives and a THIRD apply
// converges.
//
// WHY IT MATTERS. settleGroomingCandidate stamps steps_landed only from a
// *PartialGroomingWriteError, and priorGroomingPartialSteps is latest-record-
// wins — so a failed-WITHOUT-steps record here would settle the entry with an
// empty ledger and every later apply would take the permanent
// manual_placement_preserved refusal. One transient forge error during the
// resume would reintroduce exactly the non-convergence #2810 fixes.
//
// The THIRD apply is the discriminating assertion: apply 2's steps_landed alone
// could be read as bookkeeping, while a third apply that converges proves the
// evidence was still usable.
func TestApplyGrooming_BoardPlaceResumeWriteFailureStillConverges(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSetField: true}
	provider := New(newPartialWriteForge(t, fx))

	req1, entryID := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, nil)
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepBoardItemAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s]", rec1.StepsLanded, workmgmt.GroomingStepBoardItemAdded)
	}

	// The RESUME write fails too (a second transient forge error).
	fx.failSetField = true
	adds := countOp(fx.graphql, "AddItem")

	req2, _ := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("apply 2 outcome = %q (%+v), want failed (the resume write was injected to fail)", rec2.Outcome, rec2)
	}
	if len(rec2.StepsLanded) != 1 || rec2.StepsLanded[0] != workmgmt.GroomingStepBoardItemAdded {
		t.Fatalf("apply 2 steps_landed = %v, want [%s]: a failed resume must not erase the ledger",
			rec2.StepsLanded, workmgmt.GroomingStepBoardItemAdded)
	}
	// STATE READ-BACK: the half-written shape is unchanged, which is what makes
	// re-recording the same landed step the HONEST record rather than a guess.
	if !fx.onBoard || fx.column != "" {
		t.Fatalf("after apply 2: onBoard=%t column=%q, want the half-write unchanged", fx.onBoard, fx.column)
	}

	// APPLY 3 consumes apply 2's OWN record — not apply 1's — so the ledger
	// under test is the one the failed resume produced.
	req3, _ := boardPlaceApply(2237, workmgmt.CanonicalStateBacklog, ledgerFromRecord(rec2))
	res3, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req3)
	if err != nil {
		t.Fatalf("apply 3: %v", err)
	}
	rec3 := dependsOnRecord(t, res3, entryID)
	if rec3.Outcome != workmgmt.GroomingOutcomeApplied {
		t.Fatalf("apply 3 outcome = %q (%+v), want applied — a failed resume must not end convergence", rec3.Outcome, rec3)
	}
	if fx.column != "Backlog" {
		t.Errorf("column after apply 3 = %q, want %q", fx.column, "Backlog")
	}
	if got := countOp(fx.graphql, "AddItem"); got != adds {
		t.Errorf("AddItem calls = %d, want %d (no resume may re-add an already-boarded card)", got, adds)
	}
}

// TestApplyGrooming_EpicLinkResumeWriteFailureStillConverges is the epic mirror
// of the board case above: the marker PATCH fails on the RESUME too, and the
// third apply still stamps the marker. Without the typed error on that site the
// entry settles evidence-less and every later apply takes the already-linked
// skip, leaving the body permanently marker-less.
func TestApplyGrooming_EpicLinkResumeWriteFailureStillConverges(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failPatch: true}
	provider := New(newPartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepEpicEdgeAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s]", rec1.StepsLanded, workmgmt.GroomingStepEpicEdgeAdded)
	}

	// The RESUME marker write fails too.
	fx.failPatch = true
	links := countOp(fx.graphql, "AddSubIssue")

	req2, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("apply 2 outcome = %q (%+v), want failed (the resume PATCH was injected to fail)", rec2.Outcome, rec2)
	}
	if len(rec2.StepsLanded) != 1 || rec2.StepsLanded[0] != workmgmt.GroomingStepEpicEdgeAdded {
		t.Fatalf("apply 2 steps_landed = %v, want [%s]: a failed resume must not erase the ledger",
			rec2.StepsLanded, workmgmt.GroomingStepEpicEdgeAdded)
	}
	// STATE READ-BACK: the edge is still recorded and the marker still absent.
	if fx.structuralParent != "#389" || strings.Contains(fx.body, "Parent epic:") {
		t.Fatalf("after apply 2: parent=%q body=%q, want the half-write unchanged", fx.structuralParent, fx.body)
	}

	req3, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec2))
	res3, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req3)
	if err != nil {
		t.Fatalf("apply 3: %v", err)
	}
	rec3 := dependsOnRecord(t, res3, entryID)
	if rec3.Outcome != workmgmt.GroomingOutcomeApplied {
		t.Fatalf("apply 3 outcome = %q (%+v), want applied — a failed resume must not end convergence", rec3.Outcome, rec3)
	}
	if n := strings.Count(fx.body, "Parent epic:"); n != 1 || !strings.Contains(fx.body, "Parent epic: #389") {
		t.Errorf("body after apply 3 = %q, want exactly one #389 marker", fx.body)
	}
	if got := countOp(fx.graphql, "AddSubIssue"); got != links {
		t.Errorf("AddSubIssue calls = %d, want %d (no resume may re-link an existing edge)", got, links)
	}
}

// ---------------------------------------------------------------------------
// Transient classification (#5225)
// ---------------------------------------------------------------------------

// transportFault is the *url.Error http.Client.Do returns for a request that
// never got a response.
func transportFault() error {
	return &url.Error{Op: "Patch", URL: "https://api.github.com/x", Err: errors.New("connection reset by peer")}
}

// TestApplyGroomingMutation_ServerErrorIsMarkedTransient: a classifyStatus 5xx
// or 429 on each retry-safe kind's write is marked transient, and the mark
// leaves the error text unchanged.
func TestApplyGroomingMutation_ServerErrorIsMarkedTransient(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   workmgmt.GroomingMutationKind
		after  workmgmt.GroomingValue
		break_ func(*fakeAPI, error)
		cause  string
	}{
		{"depends_on 502", workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"},
			func(a *fakeAPI, e error) { a.updateIssueErr = e }, "githubclient: update issue: 502: bad gateway"},
		{"label 429", workmgmt.GroomingKindLabelSet, workmgmt.GroomingValue{List: []string{"area:api"}},
			func(a *fakeAPI, e error) { a.addLabelsErr = e }, "githubclient: add issue labels: 429: slow down"},
		{"close 503", workmgmt.GroomingKindCloseNotPlanned, workmgmt.GroomingValue{Scalar: "closed"},
			func(a *fakeAPI, e error) { a.updateIssueErr = e }, "githubclient: update issue: 503: "},
		{"depends_on read 500", workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"},
			func(a *fakeAPI, e error) { a.getIssueErr = e }, "githubclient: get issue: 500: oops"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := groomingAPI("Backlog", true)
			tc.break_(api, errors.New(tc.cause))
			_, err := New(api).ApplyGroomingMutation(context.Background(), groomingRequest(tc.kind, tc.after))
			if err == nil || !workmgmt.IsGroomingTransient(err) {
				t.Fatalf("err = %v, transient = %v; want a transient-marked failure", err, workmgmt.IsGroomingTransient(err))
			}
			if !strings.HasSuffix(err.Error(), tc.cause) || strings.Contains(err.Error(), "transient") {
				t.Errorf("err text = %q, want the provider's unchanged wrap of %q", err.Error(), tc.cause)
			}
		})
	}
}

// TestApplyGroomingMutation_ValidationErrorIsNotTransient: an ErrValidation
// (422) is deterministic, and the deny-list wins even when the chain ALSO
// wraps a transport fault.
func TestApplyGroomingMutation_ValidationErrorIsNotTransient(t *testing.T) {
	for name, e := range map[string]error{
		"plain 422":              fmt.Errorf("%w: update issue: body is too long", githubclient.ErrValidation),
		"422 beside a url fault": fmt.Errorf("%w: update issue: %w", githubclient.ErrValidation, transportFault()),
	} {
		t.Run(name, func(t *testing.T) {
			api := groomingAPI("Backlog", true)
			api.updateIssueErr = e
			_, err := New(api).ApplyGroomingMutation(context.Background(),
				groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"}))
			if err == nil || workmgmt.IsGroomingTransient(err) {
				t.Fatalf("err = %v transient=%v, want a NON-transient failure", err, workmgmt.IsGroomingTransient(err))
			}
		})
	}
}

// TestApplyGroomingMutation_DeterministicErrorsAreNotTransient: every 403
// (including a secondary-rate-limit 403, which classifyStatus cannot tell from
// a permission 403) and every 404 is denied, as are the typed refusals — each
// also paired with a transport fault so the deny arm, not the missing
// round-trip evidence, is what decides.
func TestApplyGroomingMutation_DeterministicErrorsAreNotTransient(t *testing.T) {
	cases := map[string]error{
		"403 permission":                fmt.Errorf("%w: update issue: 403: Resource not accessible by integration", githubclient.ErrForbidden),
		"403 secondary rate limit":      fmt.Errorf("%w: update issue: 403: You have exceeded a secondary rate limit", githubclient.ErrForbidden),
		"403 beside a url fault":        fmt.Errorf("%w: update issue: %w", githubclient.ErrForbidden, transportFault()),
		"404":                           fmt.Errorf("%w: update issue: Not Found", githubclient.ErrNotFound),
		"404 beside a url fault":        fmt.Errorf("%w: update issue: %w", githubclient.ErrNotFound, transportFault()),
		"parent conflict beside fault":  fmt.Errorf("%w: %w", &ParentEpicConflictError{Number: 1, Current: "#2", Proposed: "#3"}, transportFault()),
		"unsupported kind beside fault": fmt.Errorf("%w: %w", &UnsupportedGroomingKindError{Kind: "x"}, transportFault()),
		"unavailable with a url cause":  groomingUnavailable(workmgmt.ReasonForbidden, "refused", transportFault()),
		"partial write with a 502 cause": &workmgmt.PartialGroomingWriteError{
			Steps: []workmgmt.GroomingMutationStep{workmgmt.GroomingStepEpicEdgeAdded},
			Cause: errors.New("githubclient: update issue: 502: bad gateway")},
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			if groomingErrorTransient(context.Background(), e) {
				t.Errorf("groomingErrorTransient(%v) = true, want false", e)
			}
		})
	}
	t.Run("through the provider", func(t *testing.T) {
		api := groomingAPI("Backlog", true)
		api.updateIssueErr = cases["403 secondary rate limit"]
		_, err := New(api).ApplyGroomingMutation(context.Background(),
			groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"}))
		if err == nil || workmgmt.IsGroomingTransient(err) {
			t.Fatalf("err = %v transient=%v, want a NON-transient 403", err, workmgmt.IsGroomingTransient(err))
		}
	})
}

// TestApplyGroomingMutation_LocalClientErrorsAreNotTransient pins approval
// condition N1a: only an HTTP round trip is transient. githubclient's LOCAL
// failures — and non-5xx/429 statuses — are not, unless they wrap a transport
// fault.
func TestApplyGroomingMutation_LocalClientErrorsAreNotTransient(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"missing token provider", errors.New("githubclient: client missing TokenProvider"), false},
		{"marshal wrap", fmt.Errorf("githubclient: marshal issue update: %w", errors.New("json: unsupported value")), false},
		{"token mint refusal", fmt.Errorf("githubclient: get token: %w", errors.New("installation suspended")), false},
		{"build request (url.Parse)", fmt.Errorf("githubclient: build request: %w",
			&url.Error{Op: "parse", URL: "::bad", Err: errors.New("missing protocol scheme")}), false},
		{"decode after a 2xx", fmt.Errorf("githubclient: decode issue update: %w", errors.New("unexpected EOF")), false},
		{"untyped 400", errors.New("githubclient: update issue: 400: bad request"), false},
		{"untyped 409", errors.New("githubclient: update issue: 409: conflict"), false},
		{"502 text not at a link start", errors.New("workmgmt: wrapped githubclient: update issue: 502: x"), false},
		{"token mint over a transport fault", fmt.Errorf("githubclient: get token: %w", transportFault()), true},
		{"net.Error transport fault", fmt.Errorf("githubclient: update issue: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := groomingAPI("Backlog", true)
			api.updateIssueErr = tc.err
			_, err := New(api).ApplyGroomingMutation(context.Background(),
				groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"}))
			if err == nil {
				t.Fatal("err = nil, want the injected failure")
			}
			if got := workmgmt.IsGroomingTransient(err); got != tc.want {
				t.Errorf("transient = %v, want %v for %v", got, tc.want, err)
			}
		})
	}
}

// TestApplyGroomingMutation_EpicLinkErrorIsNotMarkedTransient: the provider's
// OWN kind gate never marks an epic_link failure, even a 502 the round-trip
// arm alone would call transient.
func TestApplyGroomingMutation_EpicLinkErrorIsNotMarkedTransient(t *testing.T) {
	for name, brk := range map[string]func(*fakeAPI){
		"sub-issue 502":   func(a *fakeAPI) { a.subErr = errors.New("githubclient: graphql: 502: bad gateway") },
		"node id 502":     func(a *fakeAPI) { a.nodeIDErr = errors.New("githubclient: get issue: 502: bad gateway") },
		"sub-issue fault": func(a *fakeAPI) { a.subErr = fmt.Errorf("githubclient: graphql request: %w", transportFault()) },
	} {
		t.Run(name, func(t *testing.T) {
			api := groomingAPI("Backlog", true)
			brk(api)
			_, err := New(api).ApplyGroomingMutation(context.Background(),
				groomingRequest(workmgmt.GroomingKindEpicLink, workmgmt.GroomingValue{Scalar: "#1437"}))
			if err == nil || workmgmt.IsGroomingTransient(err) {
				t.Fatalf("err = %v transient=%v, want an UNMARKED epic_link failure", err, workmgmt.IsGroomingTransient(err))
			}
		})
	}
}

// TestApplyGroomingMutation_BoardAndFieldErrorsAreNotMarkedTransient: board and
// field kinds are never marked either.
func TestApplyGroomingMutation_BoardAndFieldErrorsAreNotMarkedTransient(t *testing.T) {
	for _, tc := range []struct {
		kind    workmgmt.GroomingMutationKind
		after   string
		onBoard bool
		brk     func(*fakeAPI)
	}{
		{workmgmt.GroomingKindBoardPlace, "Backlog", false, func(a *fakeAPI) { a.fieldsErr = errors.New("githubclient: graphql: 502: bad gateway") }},
		{workmgmt.GroomingKindIcebox, "Icebox", true, func(a *fakeAPI) { a.fieldsErr = errors.New("githubclient: graphql: 502: bad gateway") }},
		{workmgmt.GroomingKindRankSet, "3", true, func(a *fakeAPI) { a.setErr = errors.New("githubclient: graphql: 502: bad gateway") }},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			api := groomingAPI("Backlog", tc.onBoard)
			tc.brk(api)
			_, err := New(api).ApplyGroomingMutation(context.Background(),
				groomingRequest(tc.kind, workmgmt.GroomingValue{Scalar: tc.after}))
			if err == nil || workmgmt.IsGroomingTransient(err) {
				t.Fatalf("err = %v transient=%v, want an UNMARKED %s failure", err, workmgmt.IsGroomingTransient(err), tc.kind)
			}
		})
	}
}

// clientTimeout is the shape of a per-request client timeout: a *url.Error
// whose chain satisfies errors.Is(context.DeadlineExceeded), as net/http's
// timeoutError does, while the APPLY ctx is still live.
func clientTimeout() error {
	return &url.Error{Op: "Patch", URL: "https://api.github.com/x", Err: context.DeadlineExceeded}
}

// TestApplyGroomingMutation_ClientTimeoutIsTransientWhileApplyCtxLive pins M3:
// the classifier keys on the APPLY ctx, never on the error's DeadlineExceeded,
// so a per-request timeout under a live budget stays retryable.
func TestApplyGroomingMutation_ClientTimeoutIsTransientWhileApplyCtxLive(t *testing.T) {
	fixture := clientTimeout()
	if !errors.Is(fixture, context.DeadlineExceeded) {
		t.Fatal("fixture precondition: errors.Is(err, context.DeadlineExceeded) must hold")
	}
	api := groomingAPI("Backlog", true)
	api.updateIssueErr = fmt.Errorf("githubclient: update issue: %w", fixture)
	_, err := New(api).ApplyGroomingMutation(context.Background(),
		groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"}))
	if err == nil || !workmgmt.IsGroomingTransient(err) {
		t.Fatalf("err = %v transient=%v, want transient while the apply ctx is live", err, workmgmt.IsGroomingTransient(err))
	}
}

// TestApplyGroomingMutation_ExpiredApplyCtxIsNotTransient: the same error under
// an already-cancelled APPLY ctx is not transient — the budget arm owns it.
func TestApplyGroomingMutation_ExpiredApplyCtxIsNotTransient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	api := groomingAPI("Backlog", true)
	api.updateIssueErr = fmt.Errorf("githubclient: update issue: %w", clientTimeout())
	_, err := New(api).ApplyGroomingMutation(ctx,
		groomingRequest(workmgmt.GroomingKindDependsOnAdd, workmgmt.GroomingValue{Scalar: "#2236"}))
	if err == nil || workmgmt.IsGroomingTransient(err) {
		t.Fatalf("err = %v transient=%v, want NOT transient under an expired apply ctx", err, workmgmt.IsGroomingTransient(err))
	}
}

// ---------------------------------------------------------------------------
// Transient re-settle END TO END (#5225): real ApplyGrooming -> real Provider ->
// real githubclient with its PRODUCTION retryTransport -> httptest forge.
// ---------------------------------------------------------------------------

// zeroBackoff is the RetryPolicy the end-to-end tests run under, so no real
// time is spent between re-settles.
var zeroBackoff = &workmgmt.GroomingRetryPolicy{Retries: 2, Backoff: 0}

// TestApplyGrooming_DependsOn502OnceIsAppliedOnRetryEndToEnd: the first PATCH
// answers 502 without applying; the re-settle re-reads, re-dispatches and
// applies. Exactly 2 PATCHes reach the forge, which also proves the production
// retryTransport did not retry the PATCH itself.
func TestApplyGrooming_DependsOn502OnceIsAppliedOnRetryEndToEnd(t *testing.T) {
	fx := &dependsOnForge{bodies: map[int]string{1642: "## Summary\n"}, patch502: 1}
	provider := New(serveDependsOnForge(t, fx))
	req, entryID := dependsOnApplyRequest(1642, "kuhlman-labs/fishhawk#2032")
	req.RetryPolicy = zeroBackoff
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("ApplyGrooming: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeApplied || rec.Attempts != 2 || !strings.Contains(rec.FirstError, "502") {
		t.Fatalf("record = %q attempts=%d first_error=%q, want applied / 2 / naming 502", rec.Outcome, rec.Attempts, rec.FirstError)
	}
	if len(fx.patches) != 2 {
		t.Errorf("PATCHes = %d, want 2 — one per settle, none from the transport", len(fx.patches))
	}
	if !strings.Contains(fx.bodies[1642], "Depends on:") {
		t.Errorf("forge body = %q, want the depends_on marker", fx.bodies[1642])
	}
}

// TestApplyGrooming_DependsOn502AfterWriteLandedSettlesAlreadyAppliedEndToEnd:
// the first PATCH APPLIES and then answers 502; the re-settle's fresh read sees
// the marker and settles already_applied with no second PATCH.
func TestApplyGrooming_DependsOn502AfterWriteLandedSettlesAlreadyAppliedEndToEnd(t *testing.T) {
	fx := &dependsOnForge{bodies: map[int]string{1642: "## Summary\n"}, patch502AfterLanding: true}
	provider := New(serveDependsOnForge(t, fx))
	req, entryID := dependsOnApplyRequest(1642, "kuhlman-labs/fishhawk#2032")
	req.RetryPolicy = zeroBackoff
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("ApplyGrooming: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeSkipped || rec.SkipReason != workmgmt.GroomingSkipAlreadyApplied || rec.Attempts != 2 {
		t.Fatalf("record = %q/%q attempts=%d, want skipped/already_applied / 2", rec.Outcome, rec.SkipReason, rec.Attempts)
	}
	if len(fx.patches) != 1 {
		t.Errorf("PATCHes = %d, want exactly 1 — a landed write is never duplicated", len(fx.patches))
	}
}

// TestApplyGrooming_EpicLinkEdgeLandedThen502IsNotSettledAlreadyApplied (M2):
// AddSubIssue records the edge and answers 502. The epic_link is NOT
// re-settled, so it stays failed rather than re-reading as already_applied
// with no `Parent epic:` marker ever written. What the NEXT groom does with
// that failure (it converges on ledger evidence, #5454) is pinned by
// TestApplyGrooming_EpicLinkEdgeLandedThen502ConvergesOnNextGroom.
func TestApplyGrooming_EpicLinkEdgeLandedThen502IsNotSettledAlreadyApplied(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSubIssueAfterLanding: true}
	provider := New(servePartialWriteForge(t, fx))
	req, entryID := epicLinkApply(1, "#389", nil)
	req.RetryPolicy = zeroBackoff
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("ApplyGrooming: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeFailed || rec.Attempts != 0 {
		t.Fatalf("record = %q/%q attempts=%d, want failed with no retry — never already_applied", rec.Outcome, rec.SkipReason, rec.Attempts)
	}
	if !strings.Contains(rec.Error, "502") {
		t.Errorf("error = %q, want it naming the 502", rec.Error)
	}
	if n := countOp(fx.graphql, "AddSubIssue"); n != 1 {
		t.Errorf("AddSubIssue calls = %d, want 1", n)
	}
	if fx.structuralParent != "#389" {
		t.Errorf("structural parent = %q, want #389 — the edge landed", fx.structuralParent)
	}
	if strings.Contains(fx.body, "Parent epic:") {
		t.Errorf("body = %q, want no marker", fx.body)
	}
}

// TestApplyGrooming_ForgeOutageHitsThePerApplyRetryCapEndToEnd pins approval
// condition N1b through the real stack: every PATCH answers 502 across five
// retry-safe candidates. The first GroomingTransientRetryCandidateCap are
// re-settled 3 times; the rest settle on their first error, recorded
// retry_suppressed, and nothing is apply_budget_exhausted.
func TestApplyGrooming_ForgeOutageHitsThePerApplyRetryCapEndToEnd(t *testing.T) {
	fx := &dependsOnForge{bodies: map[int]string{}, patch502: -1}
	var edges []plan.DependencyEdge
	for n := 1; n <= 5; n++ {
		fx.bodies[n] = "## Summary\n"
		from, to := groomingItemRef(n), plan.ItemRef{Type: "github_issue", ID: "kuhlman-labs/fishhawk#99"}
		edges = append(edges, plan.DependencyEdge{ID: plan.GroomingEntryID(plan.GroomingClassDependency, "", from, to),
			From: from, To: to, Basis: "shared seam", Kind: "depends_on"})
	}
	provider := New(serveDependsOnForge(t, fx))
	report := &plan.GroomingReport{DependencyEdges: edges}
	var decisions []workmgmt.GroomingDecision
	for _, e := range edges {
		decisions = append(decisions, workmgmt.GroomingDecision{EntryID: e.ID, Verdict: workmgmt.GroomingApproved})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := workmgmt.ApplyGrooming(ctx, provider, provider, &recordingSink{}, workmgmt.GroomingApplyRequest{
		Target:      workmgmt.Target{Scope: forge.FromGitHubInstallationID(99), Repo: workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"}},
		Report:      report,
		Decisions:   decisions,
		Modes:       map[string]workmgmt.GroomingMode{"hygiene": workmgmt.GroomingModeAuto},
		States:      groomingStates,
		RetryPolicy: zeroBackoff,
	})
	if err != nil {
		t.Fatalf("ApplyGrooming: %v", err)
	}
	if res.Summary.BudgetExhausted != 0 || res.Summary.Failed != len(edges) {
		t.Fatalf("summary = %+v, want every candidate failed and none budget-exhausted", res.Summary)
	}
	for i, e := range edges {
		rec := dependsOnRecord(t, res, e.ID)
		retried := i < workmgmt.GroomingTransientRetryCandidateCap
		if retried && (rec.Attempts != 3 || rec.RetrySuppressed) {
			t.Errorf("edge %d attempts=%d suppressed=%v, want 3 / false", i, rec.Attempts, rec.RetrySuppressed)
		}
		if !retried && (rec.Attempts != 0 || !rec.RetrySuppressed) {
			t.Errorf("edge %d attempts=%d suppressed=%v, want 0 / true", i, rec.Attempts, rec.RetrySuppressed)
		}
	}
	if want := 3*workmgmt.GroomingTransientRetryCandidateCap + (len(edges) - workmgmt.GroomingTransientRetryCandidateCap); len(fx.patches) != want {
		t.Errorf("PATCHes = %d, want %d", len(fx.patches), want)
	}
}

// ---------------------------------------------------------------------------
// #5454: an epic_link whose AddSubIssue LANDS and then answers 502 converges
// on the NEXT groom. The provider confirms the edge with one IssueParent read
// and records GroomingStepEpicEdgeAdded as #2810 ledger evidence; every
// failure mode of that confirmation records NO evidence. Each test is a genuine
// two-apply sequence (or pins the read order) through the real core, the real
// Provider and the stateful forge.
// ---------------------------------------------------------------------------

// opsAfterFirst counts the `want` ops logged AFTER the first `first` op, or
// returns -1 when `first` never ran. The core's pre-dispatch read and the
// provider's pre-read both precede the link, so an IssueParent after the first
// AddSubIssue can only be the provider's confirm read.
func opsAfterFirst(ops []string, first, want string) int {
	for i, op := range ops {
		if op == first {
			return countOp(ops[i+1:], want)
		}
	}
	return -1
}

// TestApplyGrooming_EpicLinkEdgeLandedThen502ConvergesOnNextGroom is #5454's
// done-means: AddSubIssue records the edge and answers 502. Apply 1 stays
// failed (the #5225 pin) but records steps_landed [epic_edge_added]; apply 2,
// holding the ledger apply 1 RECORDED, stamps ONLY the marker and settles
// applied, never already_applied, and never re-links.
func TestApplyGrooming_EpicLinkEdgeLandedThen502ConvergesOnNextGroom(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSubIssueAfterLanding: true}
	provider := New(servePartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	req1.RetryPolicy = zeroBackoff
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if rec1.Outcome != workmgmt.GroomingOutcomeFailed || rec1.Attempts != 0 {
		t.Fatalf("apply 1 = %q/%q attempts=%d, want failed with no in-apply retry", rec1.Outcome, rec1.SkipReason, rec1.Attempts)
	}
	if !strings.Contains(rec1.Error, "502") {
		t.Errorf("apply 1 error = %q, want it naming the 502", rec1.Error)
	}
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepEpicEdgeAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s] — the confirm read proved the edge landed",
			rec1.StepsLanded, workmgmt.GroomingStepEpicEdgeAdded)
	}
	// STATE READ-BACK: the edge landed and the body carries NO marker.
	if fx.structuralParent != "#389" {
		t.Fatalf("structural parent after apply 1 = %q, want #389", fx.structuralParent)
	}
	if strings.Contains(fx.body, "Parent epic:") {
		t.Fatalf("body after apply 1 = %q, want no marker (apply 1 must not write it)", fx.body)
	}

	req2, entryID2 := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	if entryID2 != entryID {
		t.Fatalf("entry id changed across runs (%q -> %q); the ledger join is not run-stable", entryID, entryID2)
	}
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeApplied {
		t.Fatalf("apply 2 = %q/%q (%+v), want applied — not already_applied without a marker", rec2.Outcome, rec2.SkipReason, rec2)
	}
	if n := strings.Count(fx.body, "Parent epic: #389"); n != 1 {
		t.Errorf("`Parent epic: #389` lines after apply 2 = %d in %q, want exactly 1", n, fx.body)
	}
	if n := countOp(fx.graphql, "AddSubIssue"); n != 1 {
		t.Errorf("AddSubIssue calls = %d, want 1 (the resume must never re-link)", n)
	}
}

// TestApplyGrooming_EpicLinkBranch4EdgeLandedThen502SettlesOnNextGroom is the
// branch-4 shape of #5454 (approval condition MM3): the body ALREADY carries
// `Parent epic: #389` and the edge is missing, so the write path issues only
// AddSubIssue, which lands and answers 502. Apply 1 still records the evidence;
// there is no second step, so apply 2 sees edge plus matching marker and
// settles already_applied with ZERO body PATCHes across both applies.
func TestApplyGrooming_EpicLinkBranch4EdgeLandedThen502SettlesOnNextGroom(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary\n\nParent epic: #389", failSubIssueAfterLanding: true}
	provider := New(servePartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	req1.RetryPolicy = zeroBackoff
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if rec1.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("apply 1 outcome = %q, want failed", rec1.Outcome)
	}
	if len(rec1.StepsLanded) != 1 || rec1.StepsLanded[0] != workmgmt.GroomingStepEpicEdgeAdded {
		t.Fatalf("apply 1 steps_landed = %v, want [%s]", rec1.StepsLanded, workmgmt.GroomingStepEpicEdgeAdded)
	}
	if fx.structuralParent != "#389" {
		t.Fatalf("structural parent after apply 1 = %q, want #389", fx.structuralParent)
	}

	req2, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeSkipped || rec2.SkipReason != workmgmt.GroomingSkipAlreadyApplied {
		t.Fatalf("apply 2 = %q/%q, want skipped/%s (edge and matching marker both present)",
			rec2.Outcome, rec2.SkipReason, workmgmt.GroomingSkipAlreadyApplied)
	}
	if fx.patches != 0 {
		t.Errorf("body PATCHes = %d, want 0 (branch 4's marker was already correct)", fx.patches)
	}
	if n := strings.Count(fx.body, "Parent epic:"); n != 1 {
		t.Errorf("marker lines = %d in %q, want exactly the seeded one", n, fx.body)
	}
	if n := countOp(fx.graphql, "AddSubIssue"); n != 1 {
		t.Errorf("AddSubIssue calls = %d, want 1", n)
	}
}

// TestApplyGrooming_EpicLink502BeforeLandingRecordsNoEvidence (failure mode a):
// AddSubIssue answers 502 WITHOUT landing the edge. The confirm read finds no
// parent, so apply 1 records NO evidence, and apply 2 takes the ordinary write
// path: a second AddSubIssue plus the marker, settling applied.
func TestApplyGrooming_EpicLink502BeforeLandingRecordsNoEvidence(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSubIssueBeforeLanding: true}
	provider := New(servePartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	req1.RetryPolicy = zeroBackoff
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if rec1.Outcome != workmgmt.GroomingOutcomeFailed || len(rec1.StepsLanded) != 0 {
		t.Fatalf("apply 1 = %q steps_landed=%v, want failed with no evidence (the edge never landed)", rec1.Outcome, rec1.StepsLanded)
	}
	if fx.structuralParent != "" {
		t.Fatalf("structural parent after apply 1 = %q, want none", fx.structuralParent)
	}

	req2, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeApplied {
		t.Fatalf("apply 2 = %q/%q, want applied through the ordinary write path", rec2.Outcome, rec2.SkipReason)
	}
	if n := countOp(fx.graphql, "AddSubIssue"); n != 2 {
		t.Errorf("AddSubIssue calls = %d, want 2 (apply 2 re-links the edge that never landed)", n)
	}
	if fx.structuralParent != "#389" || !strings.Contains(fx.body, "Parent epic: #389") {
		t.Errorf("after apply 2: structural=%q body=%q, want #389 and its marker", fx.structuralParent, fx.body)
	}
}

// TestApplyGrooming_EpicLinkConfirmReadFailureRecordsNoEvidence (failure mode
// b, the stated double-fault residual): AddSubIssue lands and answers 502, and
// the confirm read ALSO answers 502. Apply 1 records NO evidence and keeps the
// ORIGINAL link error, and apply 2 fails closed to already_applied with zero
// PATCHes.
//
// The confirm-read guard's `err != nil` half has no counterfactual of its own:
// it is MASKED, because IssueParent returns a nil parent alongside its error,
// so `landed == nil` alone already returns false. This test pins the
// observable outcome of that guard instead.
func TestApplyGrooming_EpicLinkConfirmReadFailureRecordsNoEvidence(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSubIssueAfterLanding: true, failConfirmParentRead: true}
	provider := New(servePartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	req1.RetryPolicy = zeroBackoff
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if rec1.Outcome != workmgmt.GroomingOutcomeFailed || len(rec1.StepsLanded) != 0 {
		t.Fatalf("apply 1 = %q steps_landed=%v, want failed with no evidence (the confirm read failed)", rec1.Outcome, rec1.StepsLanded)
	}
	if !strings.Contains(rec1.Error, "link parent epic #389") || !strings.Contains(rec1.Error, "502") {
		t.Errorf("apply 1 error = %q, want the ORIGINAL link 502, not the confirm-read error", rec1.Error)
	}
	if n := opsAfterFirst(fx.graphql, "AddSubIssue", "IssueParent"); n != 1 {
		t.Fatalf("IssueParent reads after AddSubIssue = %d, want exactly the 1 (failed) confirm read", n)
	}
	if fx.structuralParent != "#389" {
		t.Fatalf("structural parent after apply 1 = %q, want #389", fx.structuralParent)
	}

	req2, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeSkipped || rec2.SkipReason != workmgmt.GroomingSkipAlreadyApplied {
		t.Fatalf("apply 2 = %q/%q, want skipped/%s (no evidence: fail closed)",
			rec2.Outcome, rec2.SkipReason, workmgmt.GroomingSkipAlreadyApplied)
	}
	if fx.patches != 0 || strings.Contains(fx.body, "Parent epic:") {
		t.Errorf("patches=%d body=%q, want zero PATCHes and no marker", fx.patches, fx.body)
	}
}

// TestApplyGrooming_EpicLinkDeterministicLinkErrorIsNotConfirmed (failure mode
// c): AddSubIssue lands the edge and answers HTTP 200 with a GraphQL `errors`
// envelope, which githubclient surfaces as ErrValidation. That is a
// deterministic refusal, so no confirm read is issued and NO evidence is
// recorded even though the edge is really there.
func TestApplyGrooming_EpicLinkDeterministicLinkErrorIsNotConfirmed(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", subIssueErrorEnvelopeAfterLanding: true}
	provider := New(servePartialWriteForge(t, fx))

	req, entryID := epicLinkApply(2237, "#389", nil)
	req.RetryPolicy = zeroBackoff
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("outcome = %q, want failed", rec.Outcome)
	}
	if n := opsAfterFirst(fx.graphql, "AddSubIssue", "IssueParent"); n != 0 {
		t.Errorf("IssueParent reads after AddSubIssue = %d (ops %v), want 0 — a deterministic refusal issues no confirm read", n, fx.graphql)
	}
	if len(rec.StepsLanded) != 0 {
		t.Errorf("steps_landed = %v, want none for a deterministic refusal", rec.StepsLanded)
	}
	if fx.structuralParent != "#389" {
		t.Errorf("structural parent = %q, want #389 (the fixture landed the edge)", fx.structuralParent)
	}
}

// TestApplyGrooming_EpicLinkConfirmReadNamingAnotherParentRecordsNoEvidence
// (failure mode d): AddSubIssue answers 502 and the confirm read shows a
// DIFFERENT parent (#390). Only an edge naming the PROPOSED parent is evidence.
func TestApplyGrooming_EpicLinkConfirmReadNamingAnotherParentRecordsNoEvidence(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failSubIssueAfterLanding: true, subIssueRecordsParent: "#390"}
	provider := New(servePartialWriteForge(t, fx))

	req, entryID := epicLinkApply(2237, "#389", nil)
	req.RetryPolicy = zeroBackoff
	res, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rec := dependsOnRecord(t, res, entryID)
	if rec.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("outcome = %q, want failed", rec.Outcome)
	}
	// The confirm read RAN, so the parent comparison is what rejected it.
	if n := opsAfterFirst(fx.graphql, "AddSubIssue", "IssueParent"); n != 1 {
		t.Fatalf("IssueParent reads after AddSubIssue = %d, want 1 confirm read", n)
	}
	if len(rec.StepsLanded) != 0 {
		t.Errorf("steps_landed = %v, want none — the confirm read named #390, not the proposed #389", rec.StepsLanded)
	}
	if fx.structuralParent != "#390" {
		t.Errorf("structural parent = %q, want #390", fx.structuralParent)
	}
}

// TestApplyGrooming_EpicLinkParentLookupFailureRecordsNoEvidence (approval
// condition MM4): linkEpic's parent IssueNodeID lookup answers 502, and in that
// window ANOTHER ACTOR links the item under the proposed parent. This system
// never issued an AddSubIssue, so the edge is not its half-write: no evidence
// is stamped, and apply 2 fails closed to already_applied with zero PATCHes.
//
// It uses the NON-retrying client (newPartialWriteForge): the production
// retryTransport would replay the failed GET and hide the lookup failure.
func TestApplyGrooming_EpicLinkParentLookupFailureRecordsNoEvidence(t *testing.T) {
	fx := &partialWriteForge{body: "## Summary", failParentLookupLinkedBy: "389"}
	provider := New(newPartialWriteForge(t, fx))

	req1, entryID := epicLinkApply(2237, "#389", nil)
	res1, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req1)
	if err != nil {
		t.Fatalf("apply 1: %v", err)
	}
	rec1 := dependsOnRecord(t, res1, entryID)
	if rec1.Outcome != workmgmt.GroomingOutcomeFailed {
		t.Fatalf("apply 1 outcome = %q, want failed", rec1.Outcome)
	}
	if !strings.Contains(rec1.Error, "resolve parent epic #389") || !strings.Contains(rec1.Error, "502") {
		t.Errorf("apply 1 error = %q, want the parent-lookup 502", rec1.Error)
	}
	if len(rec1.StepsLanded) != 0 {
		t.Fatalf("apply 1 steps_landed = %v, want none — the lookup failed before any AddSubIssue was issued", rec1.StepsLanded)
	}
	if n := countOp(fx.graphql, "AddSubIssue"); n != 0 {
		t.Fatalf("AddSubIssue calls = %d, want 0", n)
	}
	if fx.structuralParent != "#389" {
		t.Fatalf("structural parent after apply 1 = %q, want #389 (linked by another actor)", fx.structuralParent)
	}

	req2, _ := epicLinkApply(2237, "#389", ledgerFromRecord(rec1))
	res2, err := workmgmt.ApplyGrooming(context.Background(), provider, provider, &recordingSink{}, req2)
	if err != nil {
		t.Fatalf("apply 2: %v", err)
	}
	rec2 := dependsOnRecord(t, res2, entryID)
	if rec2.Outcome != workmgmt.GroomingOutcomeSkipped || rec2.SkipReason != workmgmt.GroomingSkipAlreadyApplied {
		t.Fatalf("apply 2 = %q/%q, want skipped/%s (no evidence: fail closed)",
			rec2.Outcome, rec2.SkipReason, workmgmt.GroomingSkipAlreadyApplied)
	}
	if fx.patches != 0 {
		t.Errorf("body PATCHes = %d, want 0", fx.patches)
	}
}
