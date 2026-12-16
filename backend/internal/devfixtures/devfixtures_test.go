package devfixtures_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures/catalog"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spendalert"
)

// TestEmbeddedScenarios_AllParseAndValidate loads every catalog scenario
// through the real Load path (embed → Parse → Validate) and additionally
// checks that every plan / grooming_report artifact the scenarios carry is
// a document the plan package's kind-routed validator accepts — a fixture
// the product itself would refuse is not a useful fixture.
func TestEmbeddedScenarios_AllParseAndValidate(t *testing.T) {
	for _, name := range catalog.Names() {
		t.Run(name, func(t *testing.T) {
			s, err := devfixtures.Load(name)
			if err != nil {
				t.Fatalf("Load(%q): %v", name, err)
			}
			if s.Name != name {
				t.Fatalf("Name = %q, want %q", s.Name, name)
			}
			if catalog.Description(name) == "" {
				t.Fatalf("catalog.Description(%q) is empty", name)
			}
			for _, a := range s.Artifacts {
				switch artifact.Kind(a.Kind) {
				case artifact.KindPlan, artifact.KindGroomingReport:
					if err := plan.ValidateArtifact([]byte(a.Content)); err != nil {
						t.Errorf("artifact %q (%s) rejected by plan.ValidateArtifact: %v", a.Key, a.Kind, err)
					}
				}
			}
		})
	}
}

// TestEmbeddedScenarios_DeclaredShapes pins the shape each scenario
// promises to its consumers (the acceptance prompt and the classifier
// describe them by these properties), so a YAML edit that changes the
// done-means shape fails here rather than in a preview.
func TestEmbeddedScenarios_DeclaredShapes(t *testing.T) {
	t.Run("grooming-confirm-gate", func(t *testing.T) {
		s := mustLoad(t, "grooming-confirm-gate")
		if len(s.Runs) != 1 || s.Runs[0].WorkflowID != "backlog_grooming" {
			t.Fatalf("want one backlog_grooming run, got %+v", s.Runs)
		}
		var sawPlanSucceeded, sawHumanReviewParked bool
		for _, st := range s.Stages {
			if st.Type == "implement" {
				t.Fatalf("grooming-confirm-gate must carry no implement stage, got %+v", st)
			}
			if st.Type == "plan" && st.ExecutorKind == "agent" && st.State == "succeeded" {
				sawPlanSucceeded = true
			}
			if st.Type == "review" && st.ExecutorKind == "human" && st.RequiresApproval && st.State == "awaiting_approval" {
				sawHumanReviewParked = true
			}
		}
		if !sawPlanSucceeded || !sawHumanReviewParked {
			t.Fatalf("want plan/agent succeeded + review/human awaiting_approval, got %+v", s.Stages)
		}
		if len(s.Artifacts) != 1 || s.Artifacts[0].Kind != "grooming_report" {
			t.Fatalf("want exactly one grooming_report artifact, got %+v", s.Artifacts)
		}
		if len(s.Approvals) != 1 || s.Approvals[0].Decision != "approve" {
			t.Fatalf("want exactly one approve approval, got %+v", s.Approvals)
		}
	})
	t.Run("plan-gate-parked", func(t *testing.T) {
		s := mustLoad(t, "plan-gate-parked")
		if len(s.Stages) != 1 || s.Stages[0].Type != "plan" || s.Stages[0].State != "awaiting_approval" {
			t.Fatalf("want a single plan stage at awaiting_approval, got %+v", s.Stages)
		}
		if len(s.Artifacts) != 1 || s.Artifacts[0].Kind != "plan" || s.Artifacts[0].SchemaVersion != "standard_v1" {
			t.Fatalf("want one standard_v1 plan artifact, got %+v", s.Artifacts)
		}
	})
	// plan-gate-criteria (#3181): the plan gate parked over a plan carrying
	// >= 2 DRIVABLE acceptance criteria, with an acceptance stage at pending
	// so the amend channel is drivable and the acceptance prompt renderable.
	t.Run("plan-gate-criteria", func(t *testing.T) {
		s := mustLoad(t, "plan-gate-criteria")
		if len(s.Runs) != 1 || s.Runs[0].WorkflowID != "feature_change" || s.Runs[0].State != "running" {
			t.Fatalf("want one running feature_change run, got %+v", s.Runs)
		}
		got := map[string]string{}
		for _, st := range s.Stages {
			got[st.Type] = st.State
			if st.Type == "plan" && !st.RequiresApproval {
				t.Fatalf("plan stage must require approval, got %+v", st)
			}
		}
		want := map[string]string{"plan": "awaiting_approval", "implement": "pending", "review": "pending", "acceptance": "pending"}
		if len(s.Stages) != len(want) {
			t.Fatalf("want %d stages, got %+v", len(want), s.Stages)
		}
		for typ, state := range want {
			if got[typ] != state {
				t.Fatalf("stage %s state = %q, want %q (all: %v)", typ, got[typ], state, got)
			}
		}
		if len(s.Artifacts) != 1 || s.Artifacts[0].Kind != "plan" || s.Artifacts[0].SchemaVersion != "standard_v1" {
			t.Fatalf("want one standard_v1 plan artifact, got %+v", s.Artifacts)
		}
		var p plan.Plan
		if err := json.Unmarshal([]byte(s.Artifacts[0].Content), &p); err != nil {
			t.Fatalf("plan artifact does not decode into plan.Plan: %v", err)
		}
		if n := len(p.Verification.AcceptanceCriteria); n != 2 {
			t.Fatalf("plan carries %d acceptance_criteria, want 2", n)
		}
		for _, c := range p.Verification.AcceptanceCriteria {
			if c.SkipExpected {
				t.Fatalf("acceptance criterion %q is skip_expected; the fixture's criteria must be DRIVABLE", c.ID)
			}
		}
		if len(s.Approvals) != 0 {
			t.Fatalf("the plan gate must be unapproved, got %+v", s.Approvals)
		}
	})
	// acceptance-dispatched (E72.5 / #3329): the first scenario past the
	// plan stage — exactly one acceptance stage at dispatched, an
	// acceptance_dispatched row on it, and a pull_request_opened row carrying
	// head_sha that PRECEDES the anchor, so acceptanceValidatedHeadSHA
	// resolves and a shipped verdict is not clamped to undecidable.
	t.Run("acceptance-dispatched", func(t *testing.T) {
		s := mustLoad(t, "acceptance-dispatched")
		if len(s.Runs) != 1 || s.Runs[0].WorkflowID != "feature_change" || s.Runs[0].State != "running" {
			t.Fatalf("want one running feature_change run, got %+v", s.Runs)
		}
		var acceptanceKey string
		acceptanceStages := 0
		for _, st := range s.Stages {
			if st.Type == "acceptance" {
				acceptanceStages++
				acceptanceKey = st.Key
				if st.State != "dispatched" || st.ExecutorKind != "agent" {
					t.Fatalf("acceptance stage must be agent/dispatched, got %+v", st)
				}
			} else if st.State != "succeeded" {
				t.Fatalf("non-acceptance stage %q must be succeeded, got %s", st.Key, st.State)
			}
		}
		if acceptanceStages != 1 {
			t.Fatalf("want exactly one acceptance stage, got %d", acceptanceStages)
		}
		prIdx, anchorIdx := -1, -1
		for i, row := range s.Audit {
			switch row.Category {
			case "pull_request_opened":
				var p struct {
					HeadSHA string `json:"head_sha"`
				}
				if err := json.Unmarshal([]byte(row.Payload), &p); err != nil || len(p.HeadSHA) != 40 {
					t.Fatalf("pull_request_opened payload must carry a 40-hex head_sha: %s (%v)", row.Payload, err)
				}
				prIdx = i
			case "acceptance_dispatched":
				if row.Stage != acceptanceKey {
					t.Fatalf("acceptance_dispatched must sit on the acceptance stage, got %q", row.Stage)
				}
				anchorIdx = i
			}
		}
		if prIdx < 0 || anchorIdx < 0 || prIdx > anchorIdx {
			t.Fatalf("want pull_request_opened (idx %d) BEFORE acceptance_dispatched (idx %d)", prIdx, anchorIdx)
		}
		// #3397: the drivable post-approval artifact set. Exactly one plan
		// artifact decoding into a plan.Plan with >=2 acceptance criteria, none
		// skip_expected (so the acceptance prompt serves real, drivable ids);
		// exactly one pull_request artifact on the implement stage whose head_sha
		// equals the pull_request_opened head; and exactly one approve approval on
		// the plan stage.
		var planArtifacts, prArtifacts int
		var prArtifactHead string
		for _, a := range s.Artifacts {
			switch artifact.Kind(a.Kind) {
			case artifact.KindPlan:
				planArtifacts++
				var p plan.Plan
				if err := json.Unmarshal([]byte(a.Content), &p); err != nil {
					t.Fatalf("plan artifact %q does not decode into plan.Plan: %v", a.Key, err)
				}
				if n := len(p.Verification.AcceptanceCriteria); n < 2 {
					t.Fatalf("plan artifact %q carries %d acceptance_criteria, want >= 2", a.Key, n)
				}
				for _, c := range p.Verification.AcceptanceCriteria {
					if c.SkipExpected {
						t.Fatalf("acceptance criterion %q is skip_expected; the fixture's criteria must be DRIVABLE", c.ID)
					}
				}
			case artifact.KindPullRequest:
				prArtifacts++
				if a.Stage != "implement" {
					t.Fatalf("pull_request artifact must sit on the implement stage, got %q", a.Stage)
				}
				var pr struct {
					HeadSHA string `json:"head_sha"`
				}
				if err := json.Unmarshal([]byte(a.Content), &pr); err != nil {
					t.Fatalf("pull_request artifact %q does not decode: %v", a.Key, err)
				}
				prArtifactHead = pr.HeadSHA
			}
		}
		if planArtifacts != 1 {
			t.Fatalf("want exactly one plan artifact, got %d", planArtifacts)
		}
		if prArtifacts != 1 {
			t.Fatalf("want exactly one pull_request artifact, got %d", prArtifacts)
		}
		var openedHead string
		if err := json.Unmarshal([]byte(s.Audit[prIdx].Payload), &struct {
			HeadSHA *string `json:"head_sha"`
		}{HeadSHA: &openedHead}); err != nil {
			t.Fatalf("decode pull_request_opened head: %v", err)
		}
		if prArtifactHead != openedHead {
			t.Fatalf("pull_request artifact head_sha %q != pull_request_opened head %q", prArtifactHead, openedHead)
		}
		if len(s.Approvals) != 1 || s.Approvals[0].Decision != "approve" || s.Approvals[0].Stage != "plan" {
			t.Fatalf("want exactly one approve approval on the plan stage, got %+v", s.Approvals)
		}
	})
	// acceptance-rebased-head (#4874): three runs, each with an acceptance
	// stage dispatched and its audit rows in the declared order, the anchor
	// newest on each run, so the server resolves the ADVANCED head.
	t.Run("acceptance-rebased-head", func(t *testing.T) {
		s := mustLoad(t, "acceptance-rebased-head")
		wantRuns := map[string][]string{
			"rebased-run":             {"pull_request_opened", "branch_rebased", "acceptance_dispatched"},
			"rebased-parent":          {"integration_commit_recorded", "branch_rebased", "acceptance_dispatched"},
			"late-integration-parent": {"fixup_pushed", "integration_commit_recorded", "acceptance_dispatched"},
		}
		if len(s.Runs) != len(wantRuns) {
			t.Fatalf("want %d runs, got %d", len(wantRuns), len(s.Runs))
		}
		stageType := map[string]string{}
		stageRun := map[string]string{}
		for _, st := range s.Stages {
			stageType[st.Key] = st.Type
			stageRun[st.Key] = st.Run
			if st.Type == "acceptance" && (st.State != "dispatched" || st.ExecutorKind != "agent") {
				t.Fatalf("acceptance stage %q must be agent/dispatched, got %+v", st.Key, st)
			}
		}
		for _, r := range s.Runs {
			want, ok := wantRuns[r.Key]
			if !ok || r.WorkflowID != "feature_change" || r.State != "running" {
				t.Fatalf("unexpected run %+v", r)
			}
			var got []string
			for _, row := range s.Audit {
				if row.Run != r.Key {
					continue
				}
				got = append(got, row.Category)
				if row.Category == "acceptance_dispatched" && stageType[row.Stage] != "acceptance" {
					t.Fatalf("run %s: acceptance_dispatched must sit on the acceptance stage, got %q", r.Key, row.Stage)
				}
				if stageRun[row.Stage] != r.Key {
					t.Fatalf("run %s: audit row %s names stage %q of another run", r.Key, row.Category, row.Stage)
				}
				if row.Category == "branch_rebased" {
					var p struct {
						PriorHeadSHA    string `json:"prior_head_sha"`
						MergeCommitSHA  string `json:"merge_commit_sha"`
						NewHeadSHA      string `json:"new_head_sha"`
						AlreadyUpToDate bool   `json:"already_up_to_date"`
						CleanVerified   *bool  `json:"clean_verified"`
					}
					if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
						t.Fatalf("run %s: branch_rebased payload: %v", r.Key, err)
					}
					if p.AlreadyUpToDate || p.CleanVerified == nil || !*p.CleanVerified || p.MergeCommitSHA == "" || p.NewHeadSHA != p.MergeCommitSHA || len(p.PriorHeadSHA) != 40 {
						t.Fatalf("run %s: branch_rebased must be a CLEAN advance, got %s", r.Key, row.Payload)
					}
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("run %s: audit order = %v, want %v (the anchor newest)", r.Key, got, want)
			}
		}
	})
	// acceptance-vouched-head (#4874): five runs, each with an acceptance stage
	// dispatched and its audit rows in the declared order. Every verified vouch
	// row carries exactly the key set #4856's vouch-commit handler writes, and
	// the legacy row carries none of the advance keys, so the server walk's
	// verified predicate is what separates them.
	t.Run("acceptance-vouched-head", func(t *testing.T) {
		s := mustLoad(t, "acceptance-vouched-head")
		wantRuns := map[string][]string{
			"vouched-run":                {"pull_request_opened", "operator_commit_vouched", "acceptance_dispatched"},
			"vouched-then-rebased-run":   {"pull_request_opened", "operator_commit_vouched", "branch_rebased", "acceptance_dispatched"},
			"unverified-vouch-run":       {"pull_request_opened", "operator_commit_vouched", "acceptance_dispatched"},
			"vouched-parent":             {"integration_commit_recorded", "operator_commit_vouched", "acceptance_dispatched"},
			"vouched-after-dispatch-run": {"pull_request_opened", "acceptance_dispatched", "operator_commit_vouched"},
		}
		verifiedKeys := []string{"head_advance_verified", "prior_head_sha", "reason", "run_id", "vouched_sha"}
		legacyKeys := []string{"reason", "run_id", "vouched_sha"}
		if len(s.Runs) != len(wantRuns) {
			t.Fatalf("want %d runs, got %d", len(wantRuns), len(s.Runs))
		}
		stageType := map[string]string{}
		stageRun := map[string]string{}
		for _, st := range s.Stages {
			stageType[st.Key] = st.Type
			stageRun[st.Key] = st.Run
			if st.Type == "acceptance" && (st.State != "dispatched" || st.ExecutorKind != "agent") {
				t.Fatalf("acceptance stage %q must be agent/dispatched, got %+v", st.Key, st)
			}
		}
		for _, r := range s.Runs {
			want, ok := wantRuns[r.Key]
			if !ok || r.WorkflowID != "feature_change" || r.State != "running" {
				t.Fatalf("unexpected run %+v", r)
			}
			var got []string
			for _, row := range s.Audit {
				if row.Run != r.Key {
					continue
				}
				got = append(got, row.Category)
				if row.Category == "acceptance_dispatched" && stageType[row.Stage] != "acceptance" {
					t.Fatalf("run %s: acceptance_dispatched must sit on the acceptance stage, got %q", r.Key, row.Stage)
				}
				if stageRun[row.Stage] != r.Key {
					t.Fatalf("run %s: audit row %s names stage %q of another run", r.Key, row.Category, row.Stage)
				}
				if row.Category != "operator_commit_vouched" {
					continue
				}
				var p map[string]any
				if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
					t.Fatalf("run %s: vouch payload: %v", r.Key, err)
				}
				keys := make([]string, 0, len(p))
				for k := range p {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				wantKeys := verifiedKeys
				if r.Key == "unverified-vouch-run" {
					wantKeys = legacyKeys
				}
				if !slices.Equal(keys, wantKeys) {
					t.Fatalf("run %s: vouch payload keys = %v, want %v", r.Key, keys, wantKeys)
				}
				if v, ok := p["vouched_sha"].(string); !ok || len(v) != 40 {
					t.Fatalf("run %s: vouched_sha must be a 40-hex sha, got %v", r.Key, p["vouched_sha"])
				}
				if r.Key != "unverified-vouch-run" {
					prior, _ := p["prior_head_sha"].(string)
					if p["head_advance_verified"] != true || len(prior) != 40 {
						t.Fatalf("run %s: verified vouch must carry head_advance_verified true and a 40-hex prior, got %s", r.Key, row.Payload)
					}
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("run %s: audit order = %v, want %v", r.Key, got, want)
			}
		}
	})
	t.Run("implement-running", func(t *testing.T) {
		s := mustLoad(t, "implement-running")
		// Keep the #4426 first attempt independent of both #5762 triggers.
		runs := map[string]string{}
		for _, r := range s.Runs {
			runs[r.Key] = r.WorkflowID + "/" + r.State
		}
		if len(runs) != 3 || runs["target-run"] != "feature_change/running" ||
			runs["with-running-fixup"] != "feature_change/running" || runs["with-queued-fixup"] != "feature_change/running" {
			t.Fatalf("want three running feature_change runs, got %v; %s", runs, fixupFixtureDocs)
		}
		type shape struct {
			run, typ, executor, state string
			sequence                  int
			requiresApproval          bool
		}
		want := map[string]shape{
			"plan":          {"target-run", "plan", "agent", "succeeded", 1, true},
			"implement":     {"target-run", "implement", "agent", "running", 2, false},
			"acceptance":    {"target-run", "acceptance", "agent", "pending", 3, false},
			"review":        {"target-run", "review", "human", "pending", 4, true},
			"fixup-running": {"with-running-fixup", "implement", "agent", "running", 1, true},
			"fixup-queued":  {"with-queued-fixup", "implement", "agent", "pending", 1, true},
		}
		got := map[string]shape{}
		for _, st := range s.Stages {
			got[st.Key] = shape{st.Run, st.Type, st.ExecutorKind, st.State, st.Sequence, st.RequiresApproval}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stages = %+v, want %+v; %s", got, want, fixupFixtureDocs)
		}
		if len(s.Artifacts) != 0 || len(s.Approvals) != 0 || len(s.Audit) != 2 {
			t.Fatalf("want no artifacts or approvals and two triggers, got %d / %d / %d; %s",
				len(s.Artifacts), len(s.Approvals), len(s.Audit), fixupFixtureDocs)
		}
		for _, route := range previewFixups() {
			i := slices.IndexFunc(s.Audit, func(row devfixtures.AuditRow) bool { return row.Run == route.runKey })
			if i < 0 {
				t.Fatalf("%s missing trigger; %s", route.runKey, fixupFixtureDocs)
			}
			row := s.Audit[i]
			if row.Stage != route.stageKey || row.Category != "stage_fixup_triggered" ||
				row.ActorKind != string(route.kind) || row.ActorSubject != route.subject {
				t.Fatalf("%s trigger = %+v; %s", route.runKey, row, fixupFixtureDocs)
			}
			route.checkPayload(t, []byte(row.Payload))
		}
		for key := range runs {
			if !strings.Contains(catalog.Description("implement-running"), key) {
				t.Errorf("GET /v0/dev/fixtures description missing %s; %s", key, fixupFixtureDocs)
			}
		}
		// The target's implement stage walks to running. Acceptance and review stay pending.
		f, deps := newFakes(time.Now())
		res, err := devfixtures.NewApplier(deps).Apply(context.Background(), "implement-running")
		if err != nil {
			t.Fatalf("Apply(implement-running): %v", err)
		}
		stages := res.Runs["target-run"].Stages
		if len(stages) != 4 {
			t.Fatalf("applied stages = %v, want 4", stages)
		}
		if trs := f.runs.transitionsFor(stages["implement"]); len(trs) == 0 || string(trs[len(trs)-1].To) != "running" {
			t.Fatalf("implement transitions = %+v, want a walk ending at running", trs)
		}
		for _, k := range []string{"acceptance", "review"} {
			if trs := f.runs.transitionsFor(stages[k]); len(trs) != 0 {
				t.Fatalf("%s transitions = %+v, want none (pending)", k, trs)
			}
		}
		if len(f.artifacts.created) != 0 {
			t.Fatalf("want no artifact writes, got %d", len(f.artifacts.created))
		}
		for _, row := range f.audit.appended {
			if row.RunID == res.Runs["target-run"].ID {
				t.Fatalf("target-run needs empty park history, got %s", row.Category)
			}
		}
	})
	t.Run("trace-upload-target", func(t *testing.T) {
		s := mustLoad(t, "trace-upload-target")
		if len(s.Stages) != 1 || s.Stages[0].Type != "plan" || s.Stages[0].State != "dispatched" {
			t.Fatalf("want a single plan stage at dispatched, got %+v", s.Stages)
		}
		var ages []string
		for _, row := range s.Audit {
			if row.Category != "cost_recorded" {
				t.Fatalf("every audit row must be cost_recorded, got %q", row.Category)
			}
			ages = append(ages, row.Age)
		}
		if want := []string{"1h5m", "2h", "3h", "4h"}; !slices.Equal(ages, want) {
			t.Fatalf("ages = %v, want %v", ages, want)
		}
	})
	// split-parent-linked (E72.3 / #3327): two runs on stub/parent-close,
	// two split_children_filed rows, EXACTLY one per parent_forge family,
	// each naming parent #100 and contract child #103 — the shape the
	// E50.6 watcher's resolveSplitParentLinkage keys on, so a stub-forge
	// issues.closed delivery for #103 resolves exactly one parent per family.
	t.Run("split-parent-linked", func(t *testing.T) {
		s := mustLoad(t, "split-parent-linked")
		if len(s.Runs) != 2 {
			t.Fatalf("want two runs (one per forge family), got %+v", s.Runs)
		}
		for _, r := range s.Runs {
			if r.Repo != "stub/parent-close" || r.WorkflowID != "feature_change" {
				t.Fatalf("run %q = repo %q workflow %q, want stub/parent-close feature_change", r.Key, r.Repo, r.WorkflowID)
			}
		}
		if len(s.Stages) != 2 {
			t.Fatalf("want one plan stage per run, got %+v", s.Stages)
		}
		for _, st := range s.Stages {
			if st.Type != "plan" || st.State != "succeeded" {
				t.Fatalf("stage %q = %s/%s, want plan/succeeded", st.Key, st.Type, st.State)
			}
		}
		if len(s.Artifacts) != 0 || len(s.Approvals) != 0 {
			t.Fatalf("want no artifacts and no approvals, got %d / %d", len(s.Artifacts), len(s.Approvals))
		}
		if len(s.Audit) != 2 {
			t.Fatalf("want exactly two audit rows, got %+v", s.Audit)
		}
		forges := map[string]int{}
		runs := map[string]int{}
		for _, row := range s.Audit {
			if row.Category != "split_children_filed" {
				t.Fatalf("every audit row must be split_children_filed, got %q", row.Category)
			}
			p := linkagePayload(t, row.Payload)
			if p.ParentRepo != "stub/parent-close" || p.ParentIssue != 100 || p.ContractChildNumber != 103 || p.ContractClassification != "contract" {
				t.Fatalf("linkage payload = %+v, want parent stub/parent-close#100, contract child #103, classification contract", p)
			}
			if len(p.Children) != 0 {
				t.Fatalf("children = %v, want an empty list", p.Children)
			}
			forges[p.ParentForge]++
			runs[row.Run]++
		}
		if forges["github"] != 1 || forges["gitlab"] != 1 || len(forges) != 2 {
			t.Fatalf("parent_forge counts = %v, want exactly one github and one gitlab row", forges)
		}
		if len(runs) != 2 {
			t.Fatalf("linkage rows span runs %v, want one row per run", runs)
		}
	})
}

const fixupFixtureDocs = "check devfixtures/README.md, catalog/catalog.go, docs/acceptance-preview.md and docs/api/v0.md"

type previewFixup struct {
	runKey, stageKey           string
	state                      run.StageState
	kind                       audit.ActorKind
	subject, delegated, prefix string
	order                      []int
}

func previewFixups() []previewFixup {
	return []previewFixup{
		{"with-running-fixup", "fixup-running", run.StageStateRunning, audit.ActorAgent,
			"operator-agent/campaign", "convergent_concerns", "57620001", []int{11, 2, 3, 4, 5, 6, 7, 8, 9, 10, 1}},
		{"with-queued-fixup", "fixup-queued", run.StageStatePending, audit.ActorUser,
			"github:preview-operator", "", "57620002", []int{10, 2, 3, 4, 5, 6, 7, 8, 9, 1}},
	}
}

// Compare JSON values across the JSONB round trip. Only the envelope carries
// the minted stage ID, and the manual route must omit delegated entirely.
func (r previewFixup) checkPayload(t *testing.T, payload []byte) {
	t.Helper()
	ids := make([]any, len(r.order))
	for i, n := range r.order {
		ids[i] = fmt.Sprintf("%s-0000-4000-8000-%012d", r.prefix, n)
	}
	want := map[string]any{"prior_state": "awaiting_approval", "pass_ordinal": float64(1), "concern_ids": ids}
	if r.delegated != "" {
		want["delegated"] = r.delegated
	}
	var got map[string]any
	if err := json.Unmarshal(payload, &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s payload = %s (%v), want %v; %s", r.runKey, payload, err, want, fixupFixtureDocs)
	}
}

func TestApply_ImplementRunningFixupRoutes(t *testing.T) {
	repos := newPGRepos(pgtest.NewPool(t))
	applier := devfixtures.NewApplier(repos.deps(time.Now))
	ctx := t.Context()
	var previous devfixtures.Result
	lastSequence := map[string]int64{}
	for range 2 {
		res, err := applier.Apply(ctx, "implement-running")
		if err != nil {
			t.Fatal(err)
		}
		target := res.Runs["target-run"]
		stages := stagesByKey(t, repos, target)
		if len(stages) != 4 || stages["implement"] == nil || stages["implement"].State != run.StageStateRunning {
			t.Fatalf("target-run lost first attempt: %+v", stages)
		}
		for key, st := range stages {
			if arts, err := repos.artifacts.ListForStage(ctx, st.ID); err != nil || len(arts) != 0 {
				t.Fatalf("target-run %s artifacts = %v, err %v", key, arts, err)
			}
		}
		if rows, err := repos.audit.ListForRun(ctx, target.ID); err != nil || len(rows) != 0 {
			t.Fatalf("target-run park history = %v, err %v", rows, err)
		}
		for _, route := range previewFixups() {
			t.Run(route.runKey, func(t *testing.T) {
				rr := res.Runs[route.runKey]
				st := stagesByKey(t, repos, rr)[route.stageKey]
				if st == nil || st.Type != run.StageTypeImplement || st.State != route.state || st.RunID != rr.ID {
					t.Fatalf("%s stage = %+v, want implement %s on %s", route.stageKey, st, route.state, rr.ID)
				}
				old := previous.Runs[route.runKey]
				if rr.ID == old.ID || st.ID == old.Stages[route.stageKey] {
					t.Fatalf("expected fresh run and stage IDs, got %+v again", rr)
				}
				rows, err := repos.audit.ListForRun(ctx, rr.ID)
				if err != nil || len(rows) != 1 {
					t.Fatalf("want one trigger, got %d rows, err %v", len(rows), err)
				}
				e := rows[0]
				if e.Category != "stage_fixup_triggered" || e.Sequence <= lastSequence[route.runKey] ||
					e.RunID == nil || *e.RunID != rr.ID || e.StageID == nil || *e.StageID != st.ID {
					t.Fatalf("want trigger after %d on %s/%s, got %+v", lastSequence[route.runKey], rr.ID, st.ID, e)
				}
				lastSequence[route.runKey] = e.Sequence
				if e.ActorKind == nil || *e.ActorKind != route.kind || e.ActorSubject == nil || *e.ActorSubject != route.subject {
					t.Fatalf("want trigger actor %s %s, got %+v", route.kind, route.subject, e)
				}
				route.checkPayload(t, e.Payload)
			})
		}
		previous = res
	}
}

// linkagePayloadShape mirrors the fields of server.splitChildrenFiledPayload
// the E50.6 watcher reads (json tags verbatim), so the scenario's rows are
// asserted in the vocabulary the consumer decodes rather than as opaque JSON.
type linkagePayloadShape struct {
	ContractClassification string `json:"contract_classification"`
	Children               []any  `json:"children"`
	ContractChildNumber    int    `json:"contract_child_number"`
	ParentRepo             string `json:"parent_repo"`
	ParentIssue            int    `json:"parent_issue"`
	ParentForge            string `json:"parent_forge"`
}

func linkagePayload(t *testing.T, payload string) linkagePayloadShape {
	t.Helper()
	var p linkagePayloadShape
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	return p
}

// TestNames_MatchesEmbeddedScenarioSet is the TWO-WAY binding between the
// stdlib-only catalog and the embedded YAML set: every catalog name has a
// file and every file has a catalog name. Counterfactuals: append a
// phantom name to catalog → RED (missing file); add a YAML the catalog
// does not name → RED (extra file).
func TestNames_MatchesEmbeddedScenarioSet(t *testing.T) {
	names := devfixtures.Names()
	if !slices.Equal(names, catalog.Names()) {
		t.Fatalf("devfixtures.Names() = %v, catalog.Names() = %v", names, catalog.Names())
	}
	if !slices.IsSorted(names) {
		t.Fatalf("Names() not sorted: %v", names)
	}
	embedded, err := devfixtures.EmbeddedNames()
	if err != nil {
		t.Fatalf("EmbeddedNames: %v", err)
	}
	for _, n := range names {
		if !slices.Contains(embedded, n) {
			t.Errorf("catalog names %q but no scenarios/%s.yaml is embedded", n, n)
		}
		if !catalog.Known(n) {
			t.Errorf("catalog.Known(%q) = false for a catalog name", n)
		}
	}
	for _, n := range embedded {
		if !catalog.Known(n) {
			t.Errorf("scenarios/%s.yaml is embedded but the catalog does not name it", n)
		}
	}
	if catalog.Known("not-a-scenario") || catalog.Description("not-a-scenario") != "" {
		t.Fatalf("catalog admits an unknown name")
	}
	// Names() must hand back a fresh slice — a caller must not be able to
	// mutate the catalog.
	names[0] = "mutated"
	if catalog.Names()[0] == "mutated" {
		t.Fatalf("catalog.Names() shares its backing array with callers")
	}
}

func TestLoad_UnknownScenarioNamesKnownSet(t *testing.T) {
	_, err := devfixtures.Load("not-a-scenario")
	if !errors.Is(err, devfixtures.ErrUnknownScenario) {
		t.Fatalf("err = %v, want ErrUnknownScenario", err)
	}
	for _, n := range catalog.Names() {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("error %q does not name known scenario %q", err, n)
		}
	}
	if !strings.Contains(err.Error(), `"not-a-scenario"`) {
		t.Errorf("error %q does not name the requested scenario", err)
	}
}

func TestParse_RefusesUnknownYAMLKeys(t *testing.T) {
	_, err := devfixtures.Parse([]byte("runs: []\nbogus: 1\n"))
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("err = %v, want an unknown-field refusal naming bogus", err)
	}
	if _, err := devfixtures.Parse([]byte("runs: [")); err == nil {
		t.Fatalf("malformed YAML accepted")
	}
}

func TestAuditRow_AgeDuration(t *testing.T) {
	d, err := devfixtures.AuditRow{}.AgeDuration()
	if err != nil || d != 0 {
		t.Fatalf("absent age: d=%v err=%v, want 0,nil", d, err)
	}
	d, err = devfixtures.AuditRow{Age: "1h5m"}.AgeDuration()
	if err != nil || d != 65*time.Minute {
		t.Fatalf("1h5m: d=%v err=%v", d, err)
	}
	if _, err := (devfixtures.AuditRow{Age: "soon"}).AgeDuration(); err == nil {
		t.Fatalf("unparseable age accepted")
	}
}

// goodScenario is the known-good base every refusal row mutates: the
// grooming-confirm-gate scenario plus one valid backdated audit row so
// audit-side mutations have something to corrupt. It is asserted valid
// (the control) before any row runs.
func goodScenario(t *testing.T) *devfixtures.Scenario {
	t.Helper()
	s := mustLoad(t, "grooming-confirm-gate")
	s.Audit = append(s.Audit, devfixtures.AuditRow{
		Run: "groom-run", Stage: "groom", Category: "cost_recorded",
		ActorKind: "system", ActorSubject: "devfixtures",
		Payload: `{"usd":0.001}`, Age: "1h",
	})
	if err := s.Validate(); err != nil {
		t.Fatalf("control: goodScenario does not validate: %v", err)
	}
	return s
}

// TestValidate_Refusals carries one row per refusal branch in Validate.
// Each row mutates the known-good base by construction and asserts the
// error names the offending handle (or index) and the defect.
func TestValidate_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *devfixtures.Scenario)
		want   []string // every substring must appear in the error
	}{
		{"no runs", func(s *devfixtures.Scenario) { s.Runs = nil }, []string{"no runs"}},
		{"run empty key", func(s *devfixtures.Scenario) { s.Runs[0].Key = "" }, []string{"runs[0]", "key required"}},
		{"run duplicate key", func(s *devfixtures.Scenario) { s.Runs = append(s.Runs, s.Runs[0]) }, []string{`run "groom-run"`, "duplicate key"}},
		{"unknown run state", func(s *devfixtures.Scenario) { s.Runs[0].State = "parked" }, []string{`run "groom-run"`, `unknown run state "parked"`}},
		{"unparseable workflow_spec", func(s *devfixtures.Scenario) { s.Runs[0].WorkflowSpec = "version: \"2\"\nworkflows: 7\n" }, []string{`run "groom-run"`, "workflow_spec"}},
		{"empty workflow_spec", func(s *devfixtures.Scenario) { s.Runs[0].WorkflowSpec = "" }, []string{`run "groom-run"`, "workflow_spec"}},
		{"workflow_id not declared by spec", func(s *devfixtures.Scenario) { s.Runs[0].WorkflowID = "release" }, []string{`run "groom-run"`, `does not declare workflow_id "release"`}},
		{"stage empty key", func(s *devfixtures.Scenario) { s.Stages[0].Key = "" }, []string{"stages[0]", "key required"}},
		{"stage duplicate key", func(s *devfixtures.Scenario) { s.Stages[1].Key = s.Stages[0].Key }, []string{`stage "groom"`, "duplicate key"}},
		{"stage unknown run handle", func(s *devfixtures.Scenario) { s.Stages[1].Run = "ghost-run" }, []string{`stage "confirm"`, `unknown run handle "ghost-run"`}},
		{"unknown stage type", func(s *devfixtures.Scenario) { s.Stages[0].Type = "groom" }, []string{`stage "groom"`, `unknown stage type "groom"`}},
		{"unknown executor kind", func(s *devfixtures.Scenario) { s.Stages[0].ExecutorKind = "robot" }, []string{`stage "groom"`, `unknown executor kind "robot"`}},
		{"unreachable stage state awaiting_input", func(s *devfixtures.Scenario) { s.Stages[1].State = "awaiting_input" }, []string{`stage "confirm"`, `"awaiting_input"`, "not reachable"}},
		{"unreachable stage state cancelled", func(s *devfixtures.Scenario) { s.Stages[1].State = "cancelled" }, []string{`stage "confirm"`, `"cancelled"`, "not reachable"}},
		{"unknown stage state", func(s *devfixtures.Scenario) { s.Stages[1].State = "done" }, []string{`stage "confirm"`, `"done"`, "not reachable"}},
		{"failed without category", func(s *devfixtures.Scenario) { s.Stages[1].State = "failed" }, []string{`stage "confirm"`, "failure_category"}},
		{"failed with bogus category", func(s *devfixtures.Scenario) { s.Stages[1].State = "failed"; s.Stages[1].FailureCategory = "Z" }, []string{`stage "confirm"`, "failure_category", `"Z"`}},
		{"artifact empty key", func(s *devfixtures.Scenario) { s.Artifacts[0].Key = "" }, []string{"artifacts[0]", "key required"}},
		{"artifact duplicate key", func(s *devfixtures.Scenario) { s.Artifacts = append(s.Artifacts, s.Artifacts[0]) }, []string{`artifact "report"`, "duplicate key"}},
		{"artifact unknown stage handle", func(s *devfixtures.Scenario) { s.Artifacts[0].Stage = "ghost" }, []string{`artifact "report"`, `unknown stage handle "ghost"`}},
		{"unknown artifact kind", func(s *devfixtures.Scenario) { s.Artifacts[0].Kind = "diagram" }, []string{`artifact "report"`, `unknown artifact kind "diagram"`}},
		{"artifact invalid JSON", func(s *devfixtures.Scenario) { s.Artifacts[0].Content = "{not json" }, []string{`artifact "report"`, "not valid JSON"}},
		{"approval unknown stage handle", func(s *devfixtures.Scenario) { s.Approvals[0].Stage = "ghost" }, []string{"approvals[0]", `unknown stage handle "ghost"`}},
		{"approval unknown decision", func(s *devfixtures.Scenario) { s.Approvals[0].Decision = "maybe" }, []string{"approvals[0]", `stage "groom"`, `unknown decision "maybe"`}},
		{"approval unknown surface", func(s *devfixtures.Scenario) { s.Approvals[0].Surface = "carrier-pigeon" }, []string{"approvals[0]", `stage "groom"`, `unknown surface "carrier-pigeon"`}},
		{"audit unknown run handle", func(s *devfixtures.Scenario) { s.Audit[0].Run = "ghost-run" }, []string{"audit[0]", `unknown run handle "ghost-run"`}},
		{"audit unknown stage handle", func(s *devfixtures.Scenario) { s.Audit[0].Stage = "ghost" }, []string{"audit[0]", `unknown stage handle "ghost"`}},
		{"audit unknown category", func(s *devfixtures.Scenario) { s.Audit[0].Category = "money_spent" }, []string{"audit[0]", `unknown audit category "money_spent"`}},
		{"audit unknown actor kind", func(s *devfixtures.Scenario) { s.Audit[0].ActorKind = "bot" }, []string{"audit[0]", `unknown actor kind "bot"`}},
		{"audit invalid payload JSON", func(s *devfixtures.Scenario) { s.Audit[0].Payload = "usd=1" }, []string{"audit[0]", "cost_recorded", "not valid JSON"}},
		{"audit bad age", func(s *devfixtures.Scenario) { s.Audit[0].Age = "an hour" }, []string{"audit[0]", "cost_recorded", `age "an hour"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := goodScenario(t)
			tc.mutate(s)
			err := s.Validate()
			if err == nil {
				t.Fatalf("Validate accepted the %s mutation", tc.name)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

// TestValidate_AcceptsReachableShapes is the positive edge of the
// refusal table: the shapes Validate must ADMIT so a refusal row cannot
// be green merely because the branch rejects everything.
func TestValidate_AcceptsReachableShapes(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *devfixtures.Scenario)
	}{
		{"failed stage with category", func(s *devfixtures.Scenario) {
			s.Stages[1].State = "failed"
			s.Stages[1].FailureCategory = "A"
			s.Stages[1].FailureReason = "seeded"
		}},
		{"audit row without stage", func(s *devfixtures.Scenario) { s.Audit[0].Stage = "" }},
		{"audit row without age", func(s *devfixtures.Scenario) { s.Audit[0].Age = "" }},
		{"every reachable stage state", func(s *devfixtures.Scenario) {
			for i, st := range []string{"pending", "dispatched", "running", "succeeded", "awaiting_approval"} {
				s.Stages = append(s.Stages, devfixtures.Stage{
					Key: "extra-" + st, Run: "groom-run", Sequence: 10 + i,
					Type: "review", ExecutorKind: "human", State: st,
				})
			}
		}},
		{"every run state", func(s *devfixtures.Scenario) {
			for _, st := range []string{"pending", "succeeded", "failed", "cancelled"} {
				r := s.Runs[0]
				r.Key = "run-" + st
				r.State = st
				s.Runs = append(s.Runs, r)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := goodScenario(t)
			tc.mutate(s)
			if err := s.Validate(); err != nil {
				t.Fatalf("Validate refused an admissible shape: %v", err)
			}
		})
	}
}

// TestScenario_TraceUploadTarget_BaselineSurvivesHourBoundary is binding
// condition 1 from the 4a7fa6bc approval, verbatim: with the seed clock
// pinned at 10:59:59Z the four backdated cost_recorded rows land in
// buckets 09/08/07/06 UTC; for BOTH the same-hour upload clock (10:59:59Z)
// and the post-crossing one (11:00:01Z) a $5 sample trips spend_alert,
// the YOUNGEST POPULATED PRIOR bucket is seed-hour minus one (09:00Z),
// carries USD > 0, and lies inside spendalert's 24h Window. It does NOT
// assert a bucket adjacent to the upload hour — that is unachievable by
// seeding once the upload slips an hour.
//
// Counterfactuals (run by hand against the YAML, reported in the PR):
// drop the 1h5m row → youngest becomes 08:00Z → RED; drop all four rows →
// PriorHours 0 / Tripped false → RED.
func TestScenario_TraceUploadTarget_BaselineSurvivesHourBoundary(t *testing.T) {
	s := mustLoad(t, "trace-upload-target")
	seedClock := time.Date(2026, 1, 1, 10, 59, 59, 0, time.UTC)
	wantYoungest := seedClock.Truncate(time.Hour).Add(-time.Hour) // 09:00Z

	var baseline []spendalert.Sample
	wantBuckets := []int{9, 8, 7, 6}
	var gotBuckets []int
	for _, row := range s.Audit {
		age, err := row.AgeDuration()
		if err != nil {
			t.Fatalf("age %q: %v", row.Age, err)
		}
		usd := costUSD(t, row.Payload)
		at := seedClock.Add(-age)
		gotBuckets = append(gotBuckets, at.Hour())
		t.Logf("row age=%s → %s (bucket %02d:00Z) usd=%g", row.Age, at.Format(time.RFC3339), at.Hour(), usd)
		baseline = append(baseline, spendalert.Sample{Time: at, USD: usd})
	}
	if !slices.Equal(gotBuckets, wantBuckets) {
		t.Fatalf("rows landed in buckets %v, want %v", gotBuckets, wantBuckets)
	}

	for _, clock := range []time.Time{
		seedClock, // same hour as the seed
		time.Date(2026, 1, 1, 11, 0, 1, 0, time.UTC), // hour boundary crossed
	} {
		t.Run(clock.Format("15:04:05"), func(t *testing.T) {
			samples := append(slices.Clone(baseline), spendalert.Sample{Time: clock, USD: 5})
			d := spendalert.Evaluate(samples, clock, 0)
			t.Logf("clock=%s tripped=%v prior=%d avg=%g ratio=%g", clock.Format(time.RFC3339), d.Tripped, d.PriorHours, d.RollingAvgUSD, d.Ratio)
			if !d.Tripped {
				t.Fatalf("spend alert did not trip at %s: %+v", clock.Format(time.RFC3339), d)
			}
			if d.PriorHours < 1 {
				t.Fatalf("PriorHours = %d, want ≥ 1", d.PriorHours)
			}
			if d.PriorHours != len(baseline) {
				t.Fatalf("PriorHours = %d, want %d (every row in its own prior bucket)", d.PriorHours, len(baseline))
			}

			// Youngest POPULATED prior bucket: the latest hour bucket
			// strictly before the upload hour carrying spend.
			uploadHour := clock.Truncate(time.Hour)
			var youngest time.Time
			var youngestUSD float64
			byBucket := map[time.Time]float64{}
			for _, smp := range baseline {
				b := smp.Time.Truncate(time.Hour)
				if !b.Before(uploadHour) {
					continue
				}
				byBucket[b] += smp.USD
				if b.After(youngest) {
					youngest = b
				}
			}
			youngestUSD = byBucket[youngest]
			if !youngest.Equal(wantYoungest) {
				t.Fatalf("youngest populated prior bucket = %s, want %s (seed hour − 1h)", youngest.Format(time.RFC3339), wantYoungest.Format(time.RFC3339))
			}
			if youngestUSD <= 0 {
				t.Fatalf("youngest prior bucket %s carries usd %g, want > 0", youngest.Format(time.RFC3339), youngestUSD)
			}
			if gap := uploadHour.Sub(youngest); gap >= spendalert.Window {
				t.Fatalf("youngest prior bucket is %s before the upload hour, outside the %s window", gap, spendalert.Window)
			}
		})
	}
}

// TestScenario_TraceUploadTarget_EarlyHourSeedSharesBucket is the early-hour
// sibling of the boundary test above (#3326 fix-up, review concern 53854d82):
// with the seed clock pinned at 10:02:00Z the 1h5m row lands at 08:57Z and
// SHARES bucket 08 with the 2h row (08:02Z), so the four rows populate only
// THREE distinct prior buckets (08/07/06), the youngest populated prior
// bucket is seed-hour MINUS TWO, and that bucket sums both rows' spend. This
// pins what the YAML header and docs/acceptance-preview.md now state as the
// clock-independent guarantee: three distinct prior buckets inside the 24h
// Window and a tripped alert at both the same-hour and post-crossing upload
// clocks — NOT four distinct buckets, which holds only for a seed at or past
// :05. The boundary test's 10:59:59 pin is unchanged.
//
// COUNTERFACTUAL (run against the YAML, observed): drop the 2h row → RED
// ("rows landed in buckets [8 7 6], want [8 8 7 6]"); had the bucket list
// matched, the shared-bucket sum and PriorHours == 3 assertions each fail
// independently on a missing 1h5m / 2h row.
func TestScenario_TraceUploadTarget_EarlyHourSeedSharesBucket(t *testing.T) {
	s := mustLoad(t, "trace-upload-target")
	seedClock := time.Date(2026, 1, 1, 10, 2, 0, 0, time.UTC)
	wantYoungest := seedClock.Truncate(time.Hour).Add(-2 * time.Hour) // 08:00Z

	var baseline []spendalert.Sample
	wantBuckets := []int{8, 8, 7, 6}
	var gotBuckets []int
	var sharedBucketUSD float64
	for _, row := range s.Audit {
		age, err := row.AgeDuration()
		if err != nil {
			t.Fatalf("age %q: %v", row.Age, err)
		}
		usd := costUSD(t, row.Payload)
		at := seedClock.Add(-age)
		gotBuckets = append(gotBuckets, at.Hour())
		if at.Truncate(time.Hour).Equal(wantYoungest) {
			sharedBucketUSD += usd
		}
		t.Logf("row age=%s → %s (bucket %02d:00Z) usd=%g", row.Age, at.Format(time.RFC3339), at.Hour(), usd)
		baseline = append(baseline, spendalert.Sample{Time: at, USD: usd})
	}
	if !slices.Equal(gotBuckets, wantBuckets) {
		t.Fatalf("rows landed in buckets %v, want %v (1h5m and 2h share bucket 08 at a :02 seed)", gotBuckets, wantBuckets)
	}
	if sharedBucketUSD <= costUSD(t, s.Audit[0].Payload) {
		t.Fatalf("shared bucket %s sums usd %g, want the 1h5m AND 2h rows folded together", wantYoungest.Format(time.RFC3339), sharedBucketUSD)
	}

	for _, clock := range []time.Time{
		seedClock, // same hour as the seed
		time.Date(2026, 1, 1, 11, 0, 1, 0, time.UTC), // hour boundary crossed
	} {
		t.Run(clock.Format("15:04:05"), func(t *testing.T) {
			samples := append(slices.Clone(baseline), spendalert.Sample{Time: clock, USD: 5})
			d := spendalert.Evaluate(samples, clock, 0)
			t.Logf("clock=%s tripped=%v prior=%d avg=%g ratio=%g", clock.Format(time.RFC3339), d.Tripped, d.PriorHours, d.RollingAvgUSD, d.Ratio)
			if !d.Tripped {
				t.Fatalf("spend alert did not trip at %s: %+v", clock.Format(time.RFC3339), d)
			}
			if d.PriorHours != 3 {
				t.Fatalf("PriorHours = %d, want 3 (four rows in three distinct prior buckets)", d.PriorHours)
			}
			uploadHour := clock.Truncate(time.Hour)
			var youngest time.Time
			for _, smp := range baseline {
				if b := smp.Time.Truncate(time.Hour); b.Before(uploadHour) && b.After(youngest) {
					youngest = b
				}
			}
			if !youngest.Equal(wantYoungest) {
				t.Fatalf("youngest populated prior bucket = %s, want %s (seed hour − 2h at an early-hour seed)", youngest.Format(time.RFC3339), wantYoungest.Format(time.RFC3339))
			}
			if gap := uploadHour.Sub(youngest); gap >= spendalert.Window {
				t.Fatalf("youngest prior bucket is %s before the upload hour, outside the %s window", gap, spendalert.Window)
			}
		})
	}
}

func mustLoad(t *testing.T, name string) *devfixtures.Scenario {
	t.Helper()
	s, err := devfixtures.Load(name)
	if err != nil {
		t.Fatalf("Load(%q): %v", name, err)
	}
	return s
}

func costUSD(t *testing.T, payload string) float64 {
	t.Helper()
	var p struct {
		USD float64 `json:"usd"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		t.Fatalf("payload %q: %v", payload, err)
	}
	return p.USD
}
