package devfixtures_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures/catalog"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spendalert"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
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
	t.Run("plan-defect-ready", func(t *testing.T) {
		s := mustLoad(t, "plan-defect-ready")
		want := map[string]string{
			"plan": "target-run/plan/succeeded", "implement": "target-run/implement/running",
			"review": "review-run/review/running", "ungated-plan": "gateless-run/plan/succeeded",
			"ungated-implement": "gateless-run/implement/running",
		}
		if len(s.Runs) != 3 || len(s.Stages) != len(want) || len(s.Artifacts) != 2 || len(s.Audit) != 0 {
			t.Fatal("wrong plan-defect-ready shape, check " + defectDocs)
		}
		for _, r := range s.Runs {
			doc, err := spec.ParseBytes([]byte(r.WorkflowSpec))
			previewOK(t, err)
			stages := doc.Workflows[r.WorkflowID].Stages
			if doc.Version != "2" || r.State != "running" || r.WorkflowID != "feature_change" {
				t.Fatal("expected running feature_change v2")
			}
			n := 0
			for _, st := range s.Stages {
				if st.Run != r.Key {
					continue
				}
				n++
				if want[st.Key] != st.Run+"/"+st.Type+"/"+st.State || st.ExecutorKind != "agent" || st.RequiresApproval != (st.Key == "plan") {
					t.Fatalf("unexpected stage %s, check %s", st.Key, defectDocs)
				}
				delete(want, st.Key)
				if st.Sequence < 1 || st.Sequence > len(stages) {
					t.Fatal("stage sequence outside workflow")
				}
				ws := stages[st.Sequence-1]
				gates := 0
				if st.RequiresApproval {
					gates = 1
				}
				if ws.ID != st.Type || string(ws.Type) != st.Type || ws.Executor.Agent != st.ExecutorRef || len(ws.Gates) != gates {
					t.Fatal("stage disagrees with cached workflow")
				}
				if st.RequiresApproval {
					g := ws.Gates[0]
					if g.Type != spec.GateTypeApproval || !reflect.DeepEqual(g.Approvals, &spec.Approvals{Count: new(1), Not: []string{"agent"}}) {
						t.Fatal("want count-one human gate")
					}
				}
			}
			if len(stages) != n {
				t.Fatal("workflow stage count mismatch")
			}
		}
		vote := devfixtures.Approval{Stage: "plan", ApproverSubject: "github:preview-reviewer", Decision: "approve", Surface: "api"}
		if len(want) != 0 || !slices.Equal(s.Approvals, []devfixtures.Approval{vote}) {
			t.Fatal("expected one eligible API vote")
		}
		for i, a := range s.Artifacts {
			p, err := plan.Parse([]byte(a.Content))
			previewOK(t, err)
			c := p.Verification.AcceptanceCriteria
			if a.Stage != []string{"plan", "ungated-plan"}[i] || a.Kind != "plan" || a.SchemaVersion != "standard_v1" ||
				len(p.Approach) != 1 || p.Approach[0].Step != 1 ||
				len(c) != 1 || c[0].ID != "run-readable" || c[0].SkipExpected {
				t.Fatal("missing preview plan target, check " + defectDocs)
			}
		}
	})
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

const defectDocs = "backend/internal/devfixtures/README.md, docs/acceptance-preview.md and docs/ARCHITECTURE.md"

func previewOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestPlanDefectSeedHintMembership(t *testing.T) {
	for _, name := range []string{"plan-defect-ready", "plan-defect-ready-extra"} {
		t.Run(name, func(t *testing.T) {
			v := plan.Verification{AcceptanceCriteria: []plan.AcceptanceCriterion{{
				ID: "a1", Statement: "a live MCP client drives the seeded plan stage to awaiting_approval",
				Source: plan.CriterionSourceExplicit, SourceRef: "#3326", VerifyHint: "seed " + name + " via POST /v0/dev/fixtures, then drive the plan stage",
			}}}
			found := slices.ContainsFunc(plan.EvaluateAcceptanceCriteria(v), func(f plan.AcceptanceFinding) bool { return f.Rule == plan.RuleUndecidableCriterion })
			if found != (name != "plan-defect-ready") {
				t.Fatalf("undecidable_criterion = %t for %s", found, name)
			}
		})
	}
}

// Trace real repository calls. Return usable rows alongside injected
// create/submit errors so ignoring the error can actually advance the walk.
type previewStores struct {
	devfixtures.RunStore
	devfixtures.ArtifactStore
	devfixtures.ApprovalStore
	devfixtures.AuditStore
	names map[uuid.UUID]string
	calls []string
	fail  string
	fault error
}

func (p *previewStores) record(name string) error {
	p.calls = append(p.calls, name)
	if name == p.fail {
		return p.fault
	}
	return nil
}

func (p *previewStores) CreateRun(ctx context.Context, arg run.CreateRunParams) (*run.Run, error) {
	row, err := p.RunStore.CreateRun(ctx, arg)
	if err == nil {
		p.names[row.ID] = []string{"target", "review", "gateless"}[len(p.names)]
	}
	return row, err
}

func (p *previewStores) CreateStage(ctx context.Context, arg run.CreateStageParams) (*run.Stage, error) {
	key := p.names[arg.RunID] + "/" + string(arg.Type)
	if err := p.record(key + "/create"); err != nil {
		return nil, err
	}
	row, err := p.RunStore.CreateStage(ctx, arg)
	if err == nil {
		p.names[row.ID] = key
	}
	return row, err
}

func (p *previewStores) TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	if err := p.record(p.names[id] + "/" + string(to)); err != nil {
		return nil, err
	}
	return p.RunStore.TransitionStage(ctx, id, to, c)
}

func (p *previewStores) Create(ctx context.Context, arg artifact.CreateParams) (*artifact.Artifact, error) {
	fault := p.record(p.names[arg.StageID] + "/artifact")
	row, err := p.ArtifactStore.Create(ctx, arg)
	return row, errors.Join(err, fault)
}

func (p *previewStores) Submit(ctx context.Context, arg approval.SubmitParams) (*approval.SubmitResult, error) {
	fault := p.record(p.names[arg.StageID] + "/submit")
	result, err := p.ApprovalStore.Submit(ctx, arg)
	if err == nil && p.fail == "duplicate" {
		return p.ApprovalStore.Submit(ctx, arg)
	}
	return result, errors.Join(err, fault)
}

func (p *previewStores) AppendChained(ctx context.Context, arg audit.ChainAppendParams) (*audit.Entry, error) {
	if err := p.record(p.names[*arg.StageID] + "/" + arg.Category); err != nil {
		return nil, err
	}
	return p.AuditStore.AppendChained(ctx, arg)
}

func TestApply_PlanDefectReadyApprovalOrder(t *testing.T) {
	repos := newPGRepos(pgtest.NewPool(t))
	s := mustLoad(t, "plan-defect-ready")
	var want []string
	steps := func(stage, ops string) {
		for op := range strings.FieldsSeq(ops) {
			want = append(want, stage+"/"+op)
		}
	}
	const walk = "create dispatched running"
	steps("target/plan", walk+" artifact plan_generated awaiting_approval submit approval_submitted succeeded")
	steps("review/review", walk)
	steps("gateless/plan", walk+" artifact plan_generated succeeded")
	steps("target/implement", walk)
	steps("gateless/implement", walk)
	fault := errors.New("injected preview write failure")
	apply := func(t *testing.T, fail string) (devfixtures.Result, []string, error) {
		p := &previewStores{
			RunStore: repos.runs, ArtifactStore: repos.artifacts, ApprovalStore: repos.approvals, AuditStore: repos.audit,
			names: map[uuid.UUID]string{}, fail: fail, fault: fault,
		}
		res, err := devfixtures.Apply(t.Context(), devfixtures.Deps{Runs: p, Artifacts: p, Approvals: p, Audit: p}, s)
		return res, p.calls, err
	}
	t.Run("ordinary", func(t *testing.T) {
		unnamed := *s
		unnamed.Name = ""
		res, err := devfixtures.Apply(t.Context(), repos.deps(time.Now), &unnamed)
		previewOK(t, err)
		rr := res.Runs["target-run"]
		rows, err := repos.audit.ListForRun(t.Context(), rr.ID)
		previewOK(t, err)
		if len(rows) != 0 {
			t.Fatal("ordinary scenario acquired plan evidence")
		}
	})
	t.Run("ordered", func(t *testing.T) {
		seen := map[uuid.UUID]bool{}
		fresh := func(id uuid.UUID) {
			if id == uuid.Nil || seen[id] {
				t.Fatal("missing or reused preview UUID")
			}
			seen[id] = true
		}
		for range 2 {
			res, calls, err := apply(t, "")
			if !slices.Equal(calls, want) {
				t.Fatalf("wrong write order: %v", calls)
			}
			previewOK(t, err)
			for _, r := range s.Runs {
				rr := res.Runs[r.Key]
				fresh(rr.ID)
				row, err := repos.runs.GetRun(t.Context(), rr.ID)
				previewOK(t, err)
				if row.AccountID != "" || row.State != run.StateRunning || string(row.WorkflowSpec) != r.WorkflowSpec || row.WorkflowID != r.WorkflowID {
					t.Fatal("wrong seeded run")
				}
				stages := stagesByKey(t, repos, rr)
				for _, decl := range s.Stages {
					if decl.Run != r.Key {
						continue
					}
					st := stages[decl.Key]
					if st == nil || st.RunID != rr.ID || string(st.State) != decl.State ||
						st.RequiresApproval != decl.RequiresApproval || st.Sequence != decl.Sequence ||
						string(st.Type) != decl.Type || st.ExecutorKind != run.ExecutorAgent || run.StageAttemptToken(st.DispatchedAt) == "" {
						t.Fatalf("wrong stored stage %s", decl.Key)
					}
					fresh(st.ID)
				}
				entries, err := repos.audit.ListForRun(t.Context(), rr.ID)
				previewOK(t, err)
				for _, e := range entries {
					fresh(e.ID)
				}
				switch r.Key {
				case "target-run":
					checkPreviewGeneration(t, repos, stages["plan"], stages["implement"], s.Artifacts[0], entries, fresh)
				case "gateless-run":
					checkPreviewGeneration(t, repos, stages["ungated-plan"], stages["ungated-implement"], s.Artifacts[1], entries, fresh)
				case "review-run":
					if len(entries) != 0 || len(stages) != 1 {
						t.Fatal("review run must be independent")
					}
				}
			}
		}
	})
	for i, op := range want {
		t.Run("failure/"+op, func(t *testing.T) {
			_, calls, err := apply(t, op)
			if !errors.Is(err, fault) || !slices.Equal(calls, want[:i+1]) {
				t.Fatalf("did not stop at %s: %v, %v", op, calls, err)
			}
		})
	}
	t.Run("duplicate", func(t *testing.T) {
		_, calls, err := apply(t, "duplicate")
		if err == nil || !strings.Contains(err.Error(), "vote was not inserted") || !slices.Equal(calls, want[:slices.Index(want, "target/plan/submit")+1]) {
			t.Fatalf("duplicate submission did not stop the walk: %v", err)
		}
	})
}

func previewJSON(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if json.Unmarshal(data, &obj) != nil {
		t.Fatal("invalid preview JSON")
	}
	return obj
}

func checkPreviewGeneration(t *testing.T, repos pgRepos, gate, impl *run.Stage, decl devfixtures.Artifact, entries []*audit.Entry, fresh func(uuid.UUID)) {
	t.Helper()
	arts, err := repos.artifacts.ListForStage(t.Context(), gate.ID)
	previewOK(t, err)
	votes, err := repos.approvals.ListForStage(t.Context(), gate.ID)
	previewOK(t, err)
	if len(arts) != 1 || len(entries) != len(votes)+1 || (gate.RequiresApproval && len(votes) != 1) || (!gate.RequiresApproval && len(votes) != 0) {
		t.Fatal("wrong generation or approval count")
	}
	a := arts[0]
	fresh(a.ID)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(decl.Content)))
	if a.StageID != gate.ID || a.Kind != artifact.KindPlan || a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" ||
		a.ContentHash != hash || !reflect.DeepEqual(previewJSON(t, a.Content), previewJSON(t, []byte(decl.Content))) ||
		!gate.DispatchedAt.Before(a.CreatedAt) || !a.CreatedAt.Before(*impl.DispatchedAt) {
		t.Fatal("artifact or database dispatch order mismatch")
	}
	for _, e := range entries {
		if e.RunID == nil || *e.RunID != gate.RunID || e.StageID == nil || *e.StageID != gate.ID ||
			e.ActorKind == nil {
			t.Fatal("wrong plan audit envelope")
		}
	}
	g := entries[0]
	generated := map[string]any{"run_id": gate.RunID.String(), "stage_id": gate.ID.String(), "artifact_id": a.ID.String(),
		"content_hash": hash, "schema_version": "standard_v1", "size_bytes": float64(len(decl.Content))}
	if g.Category != "plan_generated" || *g.ActorKind != audit.ActorSystem || g.ActorSubject != nil || !reflect.DeepEqual(previewJSON(t, g.Payload), generated) {
		t.Fatal("plan_generated does not match uploaded bytes")
	}
	if !gate.RequiresApproval {
		return
	}
	v, d := votes[0], entries[1]
	fresh(v.ID)
	if v.StageID != gate.ID || v.ApproverSubject != "github:preview-reviewer" ||
		v.Decision != approval.DecisionApprove || v.Surface != approval.SurfaceAPI ||
		!a.CreatedAt.Before(v.SubmittedAt) || !v.SubmittedAt.Before(*impl.DispatchedAt) {
		t.Fatal("wrong vote or database approval order")
	}
	identity := map[string]any{"provider": "github", "subject": v.ApproverSubject}
	decision := map[string]any{"stage_id": gate.ID.String(), "approver": v.ApproverSubject, "decision": "approve", "surface": "api",
		"identity": identity, "channel": "api", "predicate_snapshot": map[string]any{
			"count_required": float64(1), "count_eligible": float64(1), "quorum_reached": true, "identity": identity, "channel": "api", "submitter_class": "eligible",
		}}
	if d.Category != "approval_submitted" || *d.ActorKind != audit.ActorUser || d.ActorSubject == nil ||
		*d.ActorSubject != v.ApproverSubject || d.Sequence <= g.Sequence || d.PrevHash == nil || *d.PrevHash != g.EntryHash ||
		!reflect.DeepEqual(previewJSON(t, d.Payload), decision) {
		t.Fatal("decision does not match eligible count-one API vote")
	}
}

const (
	previewReport = `{"step":1,"criterion_id":"run-readable","assumption":"The example exists","remedy":"contract","evidence":[{"kind":"path","path":"README.md","start_line":1,"end_line":1,"lines":"Widget"}]}`
	previewSHA    = "0123456789abcdef0123456789abcdef01234567"
)

type defectPreview struct {
	pgRepos
	pool *pgxpool.Pool
	cfg  server.Config
	peer *httptest.Server
}

func newDefectPreview(t *testing.T) *defectPreview {
	pool := pgtest.NewPool(t)
	repos := newPGRepos(pool)
	cfg := server.Config{
		Addr: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DevFixtures: devfixtures.NewApplier(repos.deps(time.Now)), RunRepo: repos.runs, ArtifactRepo: repos.artifacts,
		ApprovalRepo: repos.approvals, AuditRepo: repos.audit, SigningRepo: signing.NewPostgresRepository(pool),
		MCPTokenRepo: mcptoken.NewPostgresRepository(pool), APITokenRepo: apitoken.NewPostgresRepository(pool), AuthRepo: auth.NewPostgresRepository(pool),
	}
	peer := httptest.NewServer(server.New(cfg).Handler())
	t.Cleanup(peer.Close)
	return &defectPreview{pgRepos: repos, pool: pool, cfg: cfg, peer: peer}
}

// Keep disposable keys, bearer values and report contents out of diagnostics.
func (p *defectPreview) request(t *testing.T, path, body, header, value string, status int, code string) []byte {
	t.Helper()
	method := http.MethodPost
	if body == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(t.Context(), method, p.peer.URL+path, strings.NewReader(body))
	previewOK(t, err)
	req.Header.Set("Content-Type", "application/json")
	if header != "" {
		req.Header.Set(header, value)
	}
	resp, err := p.peer.Client().Do(req)
	if err != nil {
		t.Fatalf("loopback %s %s failed", method, path)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	previewOK(t, err)
	var out struct{ Error struct{ Code string } }
	if json.Unmarshal(data, &out) != nil || resp.StatusCode != status || out.Error.Code != code {
		t.Fatalf("%s %s returned HTTP %d %s, want %d %s", method, path, resp.StatusCode, out.Error.Code, status, code)
	}
	if status >= 400 {
		if _, present := previewJSON(t, data)["sequence"]; present {
			t.Fatal("refusal leaked receipt")
		}
	}
	return data
}

func (p *defectPreview) seed(t *testing.T, scenario string) map[string]devfixtures.RunResult {
	t.Helper()
	data := p.request(t, "/v0/dev/fixtures", `{"scenario":"`+scenario+`"}`, "", "", 201, "")
	var res devfixtures.Result
	previewOK(t, json.Unmarshal(data, &res))
	return res.Runs
}

func (p *defectPreview) seedPlanID(t *testing.T, rr devfixtures.RunResult) uuid.UUID {
	t.Helper()
	arts, err := p.artifacts.ListForStage(t.Context(), rr.Stages["plan"])
	previewOK(t, err)
	if len(arts) != 1 {
		t.Fatal("missing approved plan")
	}
	return arts[0].ID
}

func previewPath(id uuid.UUID) string { return "/v0/runs/" + id.String() }

func (p *defectPreview) signed(t *testing.T, id uuid.UUID, route, body string, status int, code string) []byte {
	t.Helper()
	path := previewPath(id)
	var key struct {
		Private string `json:"private_key"`
	}
	previewOK(t, json.Unmarshal(p.request(t, path+"/signing-key", "{}", "", "", 201, ""), &key))
	var sig struct{ Signature string }
	previewOK(t, json.Unmarshal(p.request(t, "/v0/dev/sign", body, "X-Fishhawk-Dev-Private-Key", key.Private, 200, ""), &sig))
	return p.request(t, path+route, body, "X-Fishhawk-Signature", sig.Signature, status, code)
}

func (p *defectPreview) binding(t *testing.T, rr devfixtures.RunResult, key string) mcptoken.Binding {
	t.Helper()
	id := rr.Stages[key]
	var st struct {
		ID           uuid.UUID
		RunID        uuid.UUID  `json:"run_id"`
		DispatchedAt *time.Time `json:"dispatched_at"`
		Type, State  string
	}
	previewOK(t, json.Unmarshal(p.request(t, "/v0/stages/"+id.String(), "", "", "", 200, ""), &st))
	wantState := "running"
	if key == "plan" {
		wantState = "dispatched"
	}
	if st.ID != id || st.RunID != rr.ID || st.Type != strings.TrimPrefix(key, "ungated-") || st.State != wantState ||
		st.DispatchedAt == nil || st.DispatchedAt.IsZero() {
		t.Fatal("stage lookup did not return the executing preview attempt")
	}
	return mcptoken.Binding{StageID: id, StageAttempt: st.DispatchedAt.UTC().Format(time.RFC3339Nano), BaseSHA: previewSHA}
}

func bindingBody(b mcptoken.Binding) string {
	return fmt.Sprintf(`{"stage_id":%q,"stage_attempt":%q,"base_sha":%q}`, b.StageID, b.StageAttempt, b.BaseSHA)
}

func (p *defectPreview) mint(t *testing.T, id uuid.UUID, b *mcptoken.Binding) string {
	t.Helper()
	body := "{}"
	if b != nil {
		body = bindingBody(*b)
	}
	data := p.signed(t, id, "/mcp-token", body, 201, "")
	var reply struct {
		Token string
		ID    uuid.UUID `json:"token_id"`
	}
	if json.Unmarshal(data, &reply) != nil || reply.Token == "" {
		t.Fatal("missing mint response")
	}
	row, err := p.cfg.MCPTokenRepo.Authenticate(t.Context(), reply.Token)
	previewOK(t, err)
	if row.ID != reply.ID || row.RunID != id || !reflect.DeepEqual(row.Binding, b) ||
		!slices.Contains(row.Scopes, "mcp:read") || slices.Contains(row.Scopes, "write:plan-defects") != (b != nil) {
		t.Fatal("persisted grant differs from signed request")
	}
	if b == nil && !slices.Contains(row.Scopes, "write:messages") || b != nil && !slices.Contains(row.Scopes, "write:scope-amendments") {
		t.Fatal("lost ordinary stage grant")
	}
	return reply.Token
}

func (p *defectPreview) post(t *testing.T, id uuid.UUID, token string, status int, code string) []byte {
	t.Helper()
	return p.request(t, previewPath(id)+"/plan-defects", previewReport, "Authorization", "Bearer "+token, status, code)
}

func (p *defectPreview) counts(t *testing.T, id uuid.UUID, want int) *audit.Entry {
	t.Helper()
	entries, err := p.audit.ListForRun(t.Context(), id)
	previewOK(t, err)
	var source *audit.Entry
	n := 0
	var previous *string
	for _, e := range entries {
		hash, err := audit.ComputeEntryHash(audit.HashInputs{
			RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp, Category: e.Category,
			ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload, PrevHash: previous,
		})
		previewOK(t, err)
		if !reflect.DeepEqual(e.PrevHash, previous) || hash != e.EntryHash {
			t.Fatal("invalid preview audit chain")
		}
		previous = &e.EntryHash
		if e.Category == "plan_defect" {
			source = e
			n++
		}
	}
	var projections int
	previewOK(t, p.pool.QueryRow(t.Context(), "SELECT count(*) FROM plan_defects WHERE run_id=$1", id).Scan(&projections))
	if n != want || projections != want {
		t.Fatalf("committed sources=%d projections=%d, want %d each", n, projections, want)
	}
	return source
}

func (p *defectPreview) accepted(t *testing.T, id, artifactID uuid.UUID, b mcptoken.Binding, data []byte) {
	t.Helper()
	e := p.counts(t, id, 1)
	if e.RunID == nil || *e.RunID != id || e.StageID == nil || *e.StageID != b.StageID ||
		e.ActorKind == nil || *e.ActorKind != audit.ActorAgent || e.ActorSubject == nil || *e.ActorSubject != "mcp:run:"+id.String() {
		t.Fatal("report envelope lost reporter identity")
	}
	expected := map[string]any{"stage_id": b.StageID.String(), "stage_attempt": b.StageAttempt, "base_sha": b.BaseSHA,
		"plan_artifact_id": artifactID.String(), "sequence": float64(e.Sequence)}
	if !reflect.DeepEqual(previewJSON(t, data), expected) {
		t.Fatal("receipt differs from signed pins or approved artifact")
	}
	delete(expected, "sequence")
	expected["run_id"] = id.String()
	expected["report"] = previewJSON(t, []byte(previewReport))
	if !reflect.DeepEqual(previewJSON(t, e.Payload), expected) {
		t.Fatal("audit lost report or authoritative pins")
	}
	var matches bool
	previewOK(t, p.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM plan_defects
		WHERE run_id=$1 AND stage_id=$2 AND stage_attempt=$3 AND base_sha=$4 AND plan_artifact_id=$5
		AND account_id IS NULL AND source_sequence=$6 AND source_entry_hash=$7)`,
		id, b.StageID, b.StageAttempt, b.BaseSHA, artifactID, e.Sequence, e.EntryHash).Scan(&matches))
	if !matches {
		t.Fatal("projection differs from chain")
	}
	stage, err := p.runs.GetStage(t.Context(), b.StageID)
	previewOK(t, err)
	if stage.State != run.StageStateRunning || run.StageAttemptToken(stage.DispatchedAt) != b.StageAttempt {
		t.Fatal("report advanced the attempt")
	}
}

func TestPlanDefectPreviewPostgres(t *testing.T) {
	p := newDefectPreview(t)
	t.Run("runner", p.runner)
	t.Run("target-run", func(t *testing.T) {
		rr := p.seed(t, "plan-defect-ready")["target-run"]
		b := p.binding(t, rr, "implement")
		token := p.mint(t, rr.ID, &b)
		planID := p.seedPlanID(t, rr)
		receipt := p.post(t, rr.ID, token, 201, "")
		p.accepted(t, rr.ID, planID, b, receipt)
		p.post(t, rr.ID, token, 422, "plan_defect_budget_exhausted")
		p.accepted(t, rr.ID, planID, b, receipt)
		var feed struct{ Items []json.RawMessage }
		previewOK(t, json.Unmarshal(p.request(t, previewPath(rr.ID)+"/audit?category=plan_defect", "", "", "", 200, ""), &feed))
		if feed.Items == nil || len(feed.Items) != 0 {
			t.Fatal("anonymous preview exposed restricted evidence")
		}
		reader, err := p.cfg.APITokenRepo.Issue(t.Context(), "github:preview-auditor", []string{"read:audit"})
		previewOK(t, err)
		type auditRow struct {
			Sequence  int64
			Category  string
			EntryHash string `json:"entry_hash"`
			Payload   json.RawMessage
		}
		var chain struct{ Items []auditRow }
		previewOK(t, json.Unmarshal(p.request(t, previewPath(rr.ID)+"/audit?chain=true", "", "Authorization", "Bearer "+reader.PlainText, 200, ""), &chain))
		source := p.counts(t, rr.ID, 1)
		if !slices.ContainsFunc(chain.Items, func(e auditRow) bool {
			return e.Sequence == source.Sequence && e.Category == "plan_defect" && e.EntryHash == source.EntryHash &&
				reflect.DeepEqual(previewJSON(t, e.Payload), previewJSON(t, source.Payload))
		}) {
			t.Fatal("authorized chain lost the committed defect")
		}
	})
	t.Run("redispatch", func(t *testing.T) {
		rr := p.seed(t, "plan-defect-ready")["target-run"]
		first := p.binding(t, rr, "implement")
		stale := p.mint(t, rr.ID, &first)
		p.move(t, first.StageID, run.StageStateAwaitingInput, run.StageStatePending, run.StageStateDispatched, run.StageStateRunning)
		current := p.binding(t, rr, "implement")
		if current.StageAttempt == first.StageAttempt {
			t.Fatal("redispatch did not replace the attempt")
		}
		p.signed(t, rr.ID, "/mcp-token", bindingBody(first), 409, "plan_defect_attempt_mismatch")
		p.post(t, rr.ID, stale, 409, "plan_defect_attempt_mismatch")
		p.counts(t, rr.ID, 0)
		planID := p.seedPlanID(t, rr)
		token := p.mint(t, rr.ID, &current)
		p.accepted(t, rr.ID, planID, current, p.post(t, rr.ID, token, 201, ""))
	})
	t.Run("cross-run", func(t *testing.T) {
		from := p.seed(t, "plan-defect-ready")["target-run"]
		to := p.seed(t, "plan-defect-ready")["target-run"]
		b := p.binding(t, from, "implement")
		p.post(t, to.ID, p.mint(t, from.ID, &b), 403, "cross_run_plan_defect")
		p.counts(t, from.ID, 0)
		p.counts(t, to.ID, 0)
	})
	for _, tc := range []struct{ scenario, run, key string }{
		{"trace-upload-target", "target-run", "plan"}, {"plan-defect-ready", "review-run", "review"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			rr := p.seed(t, tc.scenario)[tc.run]
			b := p.binding(t, rr, tc.key)
			p.signed(t, rr.ID, "/mcp-token", bindingBody(b), 409, "plan_defect_attempt_mismatch")
			var issued int
			previewOK(t, p.pool.QueryRow(t.Context(), "SELECT count(*) FROM mcp_tokens WHERE run_id=$1", rr.ID).Scan(&issued))
			if issued != 0 {
				t.Fatal("ineligible mint issued a token")
			}
			rows, err := p.audit.ListForRun(t.Context(), rr.ID)
			previewOK(t, err)
			for _, e := range rows {
				if e.Category == "mcp_token_issued" {
					t.Fatal("refused mint recorded issuance")
				}
			}
			p.post(t, rr.ID, p.mint(t, rr.ID, nil), 403, "insufficient_scope")
			p.counts(t, rr.ID, 0)
		})
	}
	t.Run("gateless-run", func(t *testing.T) {
		rr := p.seed(t, "plan-defect-ready")["gateless-run"]
		b := p.binding(t, rr, "ungated-implement")
		p.post(t, rr.ID, p.mint(t, rr.ID, &b), 409, "plan_defect_plan_unavailable")
		p.counts(t, rr.ID, 0)
	})
	for _, mode := range []string{"local", "revised", "retry", "fanout", "legacy", "two-fresh"} {
		for _, skew := range []string{"early", "late"} {
			t.Run(mode+"/"+skew, func(t *testing.T) { p.approvalWalk(t, mode, skew) })
		}
	}
	for _, mode := range []string{"marked", "old-vote", "mixed"} {
		t.Run(mode, func(t *testing.T) { p.approvalWalk(t, mode, "") })
	}
}

func (p *defectPreview) move(t *testing.T, id uuid.UUID, states ...run.StageState) {
	t.Helper()
	for _, to := range states {
		_, err := p.runs.TransitionStage(t.Context(), id, to, nil)
		previewOK(t, err)
	}
}

func (p *defectPreview) expectState(t *testing.T, id uuid.UUID, want run.StageState) *run.Stage {
	t.Helper()
	stage, err := p.runs.GetStage(t.Context(), id)
	previewOK(t, err)
	if stage.State != want {
		t.Fatalf("stage state %s, want %s", stage.State, want)
	}
	return stage
}

// Stop before the generation and use the actual signed plan upload,
// revision and approval routes. Every case starts with an empty stage.
func (p *defectPreview) approvalWalk(t *testing.T, mode, skew string) {
	ctx := t.Context()
	s := mustLoad(t, "plan-defect-ready")
	workflow := s.Runs[0]
	body := s.Artifacts[0].Content
	switch mode {
	case "legacy":
		workflow.WorkflowSpec = strings.NewReplacer(
			`version: "2"`, "version: \"0.3\"\nroles:\n  reviewer:\n    members: [\"@preview/leads\"]",
			"autonomy: low", "", "approvals: {count: 1, not: [agent]}", "approvers: {any_of: [reviewer]}",
		).Replace(workflow.WorkflowSpec)
	case "mixed", "old-vote", "two-fresh":
		workflow.WorkflowSpec = strings.Replace(workflow.WorkflowSpec, "count: 1", "count: 2", 1)
	case "fanout":
		obj := previewJSON(t, []byte(body))
		obj["decomposition"] = planfixture.Decomposed()["decomposition"]
		raw, err := json.Marshal(obj)
		previewOK(t, err)
		body = string(raw)
	}
	decl := s.Stages[0]
	decl.State = "pending"
	res, err := devfixtures.Apply(ctx, p.deps(time.Now), &devfixtures.Scenario{Runs: []devfixtures.Run{workflow}, Stages: []devfixtures.Stage{decl}})
	previewOK(t, err)
	rr := res.Runs["target-run"]
	ownerID, gateID := rr.ID, rr.Stages["plan"]
	stagePath := "/v0/stages/" + gateID.String()
	generate := func(content string) uuid.UUID {
		t.Helper()
		p.move(t, gateID, run.StageStateDispatched, run.StageStateRunning)
		var reply struct {
			ID         uuid.UUID
			Idempotent bool
		}
		previewOK(t, json.Unmarshal(p.signed(t, ownerID, "/plan?stage_id="+gateID.String(), content, 201, ""), &reply))
		if reply.ID == uuid.Nil || reply.Idempotent {
			t.Fatal("expected a new plan generation")
		}
		p.expectState(t, gateID, run.StageStateAwaitingApproval)
		return reply.ID
	}
	approver := func(subject string) string {
		t.Helper()
		token, err := p.cfg.APITokenRepo.Issue(ctx, subject, []string{"write:approvals"})
		previewOK(t, err)
		return "Bearer " + token.PlainText
	}
	operator := approver("github:preview-reviewer")
	approve := func(auth string) {
		t.Helper()
		p.request(t, stagePath+"/approvals", `{"decision":"approve"}`, "Authorization", auth, 200, "")
	}
	if mode == "revised" || mode == "mixed" || mode == "old-vote" {
		generate(strings.Replace(body, "Document how", "Describe how", 1))
		if mode != "revised" {
			approve(approver("github:discarded"))
			p.expectState(t, gateID, run.StageStateAwaitingApproval)
		}
		p.request(t, stagePath+"/revise", `{"constraint":"Keep the example and clarify the run identifier."}`, "Authorization", operator, 200, "")
		p.expectState(t, gateID, run.StageStatePending)
	}
	approvedID := generate(body)
	switch mode {
	case "marked", "old-vote":
		// Deliberately leave the new generation without an approving vote.
		p.move(t, gateID, run.StageStateSucceeded)
	default:
		if mode == "two-fresh" {
			approve(approver("github:second-reviewer"))
			p.expectState(t, gateID, run.StageStateAwaitingApproval)
		}
		approve(operator)
	}
	gate := p.expectState(t, gateID, run.StageStateSucceeded)
	entries, err := p.audit.ListForRun(ctx, ownerID)
	previewOK(t, err)
	var history []string
	var last map[string]any
	for _, e := range entries {
		switch e.Category {
		case "plan_generated", "plan_revised", "approval_submitted":
			history = append(history, e.Category)
			last = previewJSON(t, e.Payload)
		}
	}
	want := "plan_generated approval_submitted"
	switch mode {
	case "marked":
		want = "plan_generated"
	case "old-vote":
		want += " plan_revised plan_generated"
	case "revised":
		want = "plan_generated plan_revised " + want
	case "mixed":
		want += " plan_revised " + want
	case "two-fresh":
		want += " approval_submitted"
	}
	if strings.Join(history, " ") != want {
		t.Fatalf("unexpected decision history %v", history)
	}
	if mode != "marked" && mode != "old-vote" {
		raw, present := last["predicate_snapshot"]
		snapshot, ok := raw.(map[string]any)
		if last["approver"] != "github:preview-reviewer" || present != (mode != "legacy") ||
			present && (!ok || snapshot["quorum_reached"] != true) {
			t.Fatal("missing production approval or unexpected predicate")
		}
		if (mode == "mixed" || mode == "two-fresh") && (snapshot["count_required"] != float64(2) ||
			snapshot["count_eligible"] != float64(2)) {
			t.Fatal("expected a reached stage-wide 2-of-2 decision")
		}
	}

	if mode == "retry" || mode == "fanout" {
		owner, err := p.runs.TransitionRun(ctx, ownerID, run.StateFailed)
		previewOK(t, err)
		params := run.ChildParamsFrom(owner)
		if mode == "fanout" {
			params.DecomposedFrom = &ownerID
			params.SliceIndex = new(1)
		}
		child, err := p.runs.CreateRun(ctx, params)
		previewOK(t, err)
		_, err = p.runs.TransitionRun(ctx, child.ID, run.StateRunning)
		previewOK(t, err)
		rr = devfixtures.RunResult{ID: child.ID, Stages: map[string]uuid.UUID{}}
	}
	impl, err := p.runs.CreateStage(ctx, run.CreateStageParams{
		RunID: rr.ID, Sequence: 2, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	previewOK(t, err)
	rr.Stages["implement"] = impl.ID
	p.move(t, impl.ID, run.StageStateDispatched, run.StageStateRunning)
	impl = p.expectState(t, impl.ID, run.StageStateRunning)
	b := p.binding(t, rr, "implement")
	token := p.mint(t, rr.ID, &b)
	if skew == "" {
		p.post(t, rr.ID, token, 409, "plan_defect_plan_unavailable")
		p.counts(t, rr.ID, 0)
		return
	}
	// Offset only the daemon clock from a persisted DB stamp. Neither
	// assertion nor product may order ended_at against database time.
	end := gate.DispatchedAt.UTC().Add(-time.Hour)
	if skew == "late" {
		end = impl.DispatchedAt.UTC().Add(time.Hour)
	}
	tag, err := p.pool.Exec(ctx, "UPDATE stages SET ended_at=$2 WHERE id=$1", gateID, end)
	previewOK(t, err)
	if tag.RowsAffected() != 1 {
		t.Fatal("terminal clock perturbation missed owner")
	}
	p.accepted(t, rr.ID, approvedID, b, p.post(t, rr.ID, token, 201, ""))
	if rr.ID != ownerID {
		p.counts(t, ownerID, 0)
	}
}

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

// Use a private origin with two different tips. The runner must seed
// its isolated worktree from main, not the operator checkout's old HEAD.
func previewCheckout(t *testing.T, ctx context.Context, dir string, env []string) (string, string) {
	t.Helper()
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(input)
		out, err := cmd.Output()
		previewOK(t, err)
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--bare", "--initial-branch=main", "origin")
	git(`commit refs/heads/initial
mark :1
committer Preview <fixture@example.invalid> 1700000000 +0000
data 3
old
M 100644 inline README.md
data 4
Old

commit refs/heads/main
committer Preview <fixture@example.invalid> 1700000001 +0000
data 3
new
from :1
M 100644 inline README.md
data 7
Widget

done
`, "-C", "origin", "fast-import", "--quiet")
	git("", "clone", "--branch", "initial", "origin", "operator")
	prepared := git("", "-C", "origin", "rev-parse", "main")
	if prepared == git("", "-C", "operator", "rev-parse", "HEAD") {
		t.Fatal("checkout must start behind main")
	}
	return filepath.Join(dir, "operator"), prepared
}

// A dev server intentionally refuses runner launches. Use the same
// freshly seeded database behind the normal handler without dev routes.
// Observe only the attempt, token ID and metadata receipt, in memory.
func (p *defectPreview) runner(t *testing.T) {
	rr := p.seed(t, "plan-defect-ready")["target-run"]
	b := p.binding(t, rr, "implement")
	planID := p.seedPlanID(t, rr)
	cfg := p.cfg
	cfg.DevFixtures = nil
	handler := server.New(cfg).Handler()
	var mu sync.Mutex
	var calls []string
	var prompt struct {
		Attempt string `json:"stage_attempt"`
	}
	var minted struct {
		ID uuid.UUID `json:"token_id"`
	}
	var receipt, signedBody []byte
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := filepath.Base(r.URL.Path)
		switch path {
		case "prompt", "mcp-token", "plan-defects":
		default:
			handler.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		var wire bytes.Buffer
		if path == "mcp-token" {
			r.Body = io.NopCloser(io.TeeReader(r.Body, &wire))
		}
		handler.ServeHTTP(rec, r)
		mu.Lock()
		calls = append(calls, fmt.Sprintf("%s/%d", path, rec.Code))
		switch path {
		case "prompt":
			_ = json.Unmarshal(rec.Body.Bytes(), &prompt)
		case "mcp-token":
			signedBody = bytes.Clone(wire.Bytes())
			_ = json.Unmarshal(rec.Body.Bytes(), &minted)
		case "plan-defects":
			receipt = bytes.Clone(rec.Body.Bytes())
		}
		mu.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer peer.Close()

	dir := t.TempDir()
	binary := filepath.Join(dir, "fishhawk-runner")
	buildCtx, stop := context.WithTimeout(t.Context(), timescale.D(2*time.Minute))
	defer stop()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", binary, "github.com/kuhlman-labs/fishhawk/runner/cmd/fishhawk-runner")
	build.Dir = pkgSrcDir
	if err := build.Run(); err != nil {
		t.Fatalf("build runner: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Minute))
	defer cancel()
	global := filepath.Join(dir, "gitconfig")
	previewOK(t, os.WriteFile(global, []byte("[maintenance]\n auto = false\n"), 0600))
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir,
		"GIT_CONFIG_SYSTEM=" + os.DevNull, "GIT_CONFIG_GLOBAL=" + global, "GIT_ALLOW_PROTOCOL=file"}
	checkout, prepared := previewCheckout(t, ctx, dir, env)
	b.BaseSHA = prepared
	// The fake model uses only the runner's env. Pass the generated
	// Authorization header on stdin so it never appears in argv.
	model := filepath.Join(dir, "claude")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo 2.1.5; exit 0; fi
git rev-parse HEAD > "$0.head"
printf 'Authorization: Bearer %s\n' "$FISHHAWK_API_TOKEN" |
  curl -q -fs -H @- -H 'Content-Type: application/json' -o /dev/null \
    --data-binary '` + previewReport + `' "$FISHHAWK_BACKEND_URL/v0/runs/` + rr.ID.String() + `/plan-defects"
echo '{"type":"result"}'
`
	previewOK(t, os.WriteFile(model, []byte(script), 0700))
	cmd := exec.CommandContext(ctx, binary, "--run-id", rr.ID.String(), "--backend-url", peer.URL,
		"--workflow", "feature_change", "--stage", "implement", "--stage-id", b.StageID.String(), "--fetch-prompt",
		"--working-dir", checkout, "--no-pr")
	cmd.Dir, cmd.Env = dir, append(env, "FISHHAWK_AGENT_BIN="+model)
	err := cmd.Run()
	mu.Lock()
	defer mu.Unlock()
	if err != nil || !slices.Equal(calls, []string{"prompt/200", "mcp-token/201", "plan-defects/201"}) {
		var reports, projections int
		previewOK(t, p.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM audit_entries WHERE run_id=$1 AND category='plan_defect'),
			(SELECT count(*) FROM plan_defects WHERE run_id=$1)`, rr.ID).Scan(&reports, &projections))
		t.Fatalf("runner %v, observed %v, sources=%d projections=%d", err, calls, reports, projections)
	}
	head, err := os.ReadFile(model + ".head")
	previewOK(t, err)
	if strings.TrimSpace(string(head)) != prepared || prompt.Attempt != b.StageAttempt {
		t.Fatal("model HEAD or prompt dispatch differs from prepared attempt")
	}
	if !reflect.DeepEqual(previewJSON(t, signedBody), previewJSON(t, []byte(bindingBody(b)))) {
		t.Fatal("signed mint body differs from prepared HEAD or prompt attempt")
	}
	token, err := p.cfg.MCPTokenRepo.GetByID(t.Context(), minted.ID)
	previewOK(t, err)
	if token.RunID != rr.ID || token.Binding == nil || *token.Binding != b || !slices.Contains(token.Scopes, "write:plan-defects") {
		t.Fatal("signed runner mint lost prepared HEAD or prompt attempt")
	}
	p.accepted(t, rr.ID, planID, b, receipt)
}
