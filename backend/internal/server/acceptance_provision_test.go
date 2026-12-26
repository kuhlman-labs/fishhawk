package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// updateAcceptanceProvisionGolden regenerates
// testdata/wire/acceptance_provision_prompt.json from the REAL signed /prompt
// render of the entitled target.provision fixture (ADR-160 / #5989):
//
//	go test ./backend/internal/server/ -run '^TestPromptResponse_AcceptanceProvision$' -update-acceptance-provision-golden
var updateAcceptanceProvisionGolden = flag.Bool("update-acceptance-provision-golden", false,
	"regenerate testdata/wire/acceptance_provision_prompt.json from the real /prompt render")

// Fixed ids for the acceptance_provision wire golden, so stage_id renders
// deterministically.
var (
	provisionGoldenRunID        = uuid.MustParse("59890000-0000-4000-8000-000000000001")
	provisionGoldenPlanStageID  = uuid.MustParse("59890000-0000-4000-8000-000000000002")
	provisionGoldenAcceptanceID = uuid.MustParse("59890000-0000-4000-8000-000000000003")
	provisionGoldenCreatedAt    = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
)

// provisionGoldenKeys is the wire subset the shared golden pins: the fields
// the runner's spec-declared provisioner path consumes.
var provisionGoldenKeys = []string{"stage_id", "stage_type", "egress_target_hosts", "acceptance_provision"}

// provisionRunnerCapabilities is the header value a runner carrying ADR-160
// D7's spec-declared provisioner sends: every current token plus
// capabilitySpecProvisioner.
const provisionRunnerCapabilities = stageEnvRunnerCapabilities + "," + capabilitySpecProvisioner

// provisionArgvSentinel is an argv element distinctive enough that its
// presence in a refusal body or a log line proves argv was echoed.
const provisionArgvSentinel = "provision-argv-sentinel-5989"

// Target blocks for acceptanceProvisionTestSpec.
const (
	provisionTargetBlock = "        target:\n" +
		"          provision:\n" +
		"            argv: [\"scripts/dev\", \"preview\", \"" + provisionArgvSentinel + "\"]\n" +
		"            teardown_argv: [\"scripts/dev\", \"preview-down\"]\n" +
		"            timeout_secs: 900\n" +
		"            ready_timeout_secs: 120\n"
	provisionStageEnvTargetBlock = provisionTargetBlock + "          stage_environment: true\n"
	namedProvisionerTargetBlock  = "        target:\n          provisioner: dev_preview\n"
)

// acceptanceProvisionTestSpec is a v2 spec whose acceptance stage declares
// targetBlock and the one egress target host localhost:8090. It is run
// through spec.ParseBytes AND spec.Validate, failing the test on any error,
// so the fixture is one the validators actually admit.
func acceptanceProvisionTestSpec(t *testing.T, targetBlock string) []byte {
	t.Helper()
	src := []byte(`version: "2"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
        executor: {agent: claude-code}
      - id: acceptance
        type: acceptance
        executor: {agent: claude-code}
` + targetBlock + `        egress:
          target_hosts: ["localhost:8090"]
`)
	parsed, err := spec.ParseBytes(src)
	if err != nil {
		t.Fatalf("acceptance provision fixture does not parse: %v\n%s", err, src)
	}
	if err := spec.Validate(parsed); err != nil {
		t.Fatalf("acceptance provision fixture does not validate: %v\n%s", err, src)
	}
	return src
}

// TestAcceptanceProvisionFromSpec is the pure table for the ADR-160 resolver:
// the declared block of the workflow's first acceptance stage, nil on every
// degrade.
func TestAcceptanceProvisionFromSpec(t *testing.T) {
	declared := acceptanceProvisionTestSpec(t, provisionTargetBlock)
	got := acceptanceProvisionFromSpec(&run.Run{WorkflowID: "feature_change", WorkflowSpec: declared})
	if got == nil {
		t.Fatal("acceptanceProvisionFromSpec(declared) = nil, want the block")
	}
	if want := []string{"scripts/dev", "preview", provisionArgvSentinel}; !reflect.DeepEqual(got.Argv, want) {
		t.Errorf("Argv = %v, want %v", got.Argv, want)
	}
	if want := []string{"scripts/dev", "preview-down"}; !reflect.DeepEqual(got.TeardownArgv, want) {
		t.Errorf("TeardownArgv = %v, want %v", got.TeardownArgv, want)
	}
	if got.TimeoutSecs == nil || *got.TimeoutSecs != 900 || got.ReadyTimeoutSecs == nil || *got.ReadyTimeoutSecs != 120 {
		t.Errorf("budgets = %v / %v, want 900 / 120", got.TimeoutSecs, got.ReadyTimeoutSecs)
	}
	for _, c := range []struct {
		name   string
		runRow *run.Run
	}{
		{"named provisioner", &run.Run{WorkflowID: "feature_change", WorkflowSpec: acceptanceProvisionTestSpec(t, namedProvisionerTargetBlock)}},
		{"no target", &run.Run{WorkflowID: "feature_change", WorkflowSpec: []byte(acceptanceProvisionerSpec(""))}},
		{"nil run", nil},
		{"nil spec", &run.Run{WorkflowID: "feature_change"}},
		{"unparseable spec", &run.Run{WorkflowID: "feature_change", WorkflowSpec: []byte("version: [")}},
		{"unknown workflow", &run.Run{WorkflowID: "other", WorkflowSpec: declared}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := acceptanceProvisionFromSpec(c.runRow); got != nil {
				t.Errorf("acceptanceProvisionFromSpec = %+v, want nil", got)
			}
		})
	}
}

// TestAcceptanceSpecProvisionerEntitled pins ADR-160 D3's match: the run
// record's repo against the configured list, case-folded, nothing for an
// empty list or an empty repo.
func TestAcceptanceSpecProvisionerEntitled(t *testing.T) {
	for _, c := range []struct {
		name string
		list []string
		repo string
		want bool
	}{
		{"exact match", []string{"acme/widgets", "kuhlman-labs/fishhawk"}, "kuhlman-labs/fishhawk", true},
		{"case-only difference", []string{"Kuhlman-Labs/FishHawk"}, "kuhlman-labs/fishhawk", true},
		{"different repo", []string{"kuhlman-labs/other"}, "kuhlman-labs/fishhawk", false},
		{"empty list", []string{}, "kuhlman-labs/fishhawk", false},
		{"nil list", nil, "kuhlman-labs/fishhawk", false},
		// An in-process Config can carry an empty entry (fishhawkd's parser
		// drops them), so the empty-repo guard is the only thing stopping
		// EqualFold("", "") from entitling a run with no recorded repo.
		{"empty repo against an empty entry", []string{"", "kuhlman-labs/fishhawk"}, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{cfg: Config{AcceptanceSpecProvisionerRepos: c.list}}
			if got := s.acceptanceSpecProvisionerEntitled(c.repo); got != c.want {
				t.Errorf("acceptanceSpecProvisionerEntitled(%q) with %v = %v, want %v", c.repo, c.list, got, c.want)
			}
		})
	}
}

// provisionPromptHarness is the REAL signed /prompt and /prompt-render
// handlers over newAcceptancePromptServerWithIDs, with the run's spec and the
// server's entitlement list set per case and a JSON log capture.
type provisionPromptHarness struct {
	s      *Server
	priv   ed25519.PrivateKey
	logBuf *bytes.Buffer
	repo   *promptRunRepo
}

func newProvisionPromptHarness(t *testing.T, targetBlock string, entitled []string) *provisionPromptHarness {
	t.Helper()
	s, runID, _, priv, _ := newAcceptancePromptServerWithIDs(t,
		provisionGoldenRunID, provisionGoldenPlanStageID, provisionGoldenAcceptanceID, provisionGoldenCreatedAt)
	runRow, err := s.cfg.RunRepo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	runRow.WorkflowSpec = acceptanceProvisionTestSpec(t, targetBlock)
	s.cfg.AcceptanceSpecProvisionerRepos = entitled
	logBuf := &bytes.Buffer{}
	s.cfg.Logger = slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &provisionPromptHarness{s: s, priv: priv, logBuf: logBuf, repo: s.cfg.RunRepo.(*promptRunRepo)}
}

// fetch drives the signed /prompt for stageID; caps "" sends no capability
// header at all.
func (h *provisionPromptHarness) fetch(t *testing.T, stageID uuid.UUID, caps string) *httptest.ResponseRecorder {
	t.Helper()
	if caps == "" {
		return promptRequest(t, h.s, provisionGoldenRunID, stageID, h.priv, "")
	}
	return promptRequestWithCapabilities(t, h.s, stageID, h.priv, caps)
}

// logRecords returns the captured log records whose msg is msg.
func (h *provisionPromptHarness) logRecords(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(h.logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

// failedTransitions returns the recorded transitions of stageID to failed.
func (h *provisionPromptHarness) failedTransitions(stageID uuid.UUID) []promptTransitionStageCall {
	var out []promptTransitionStageCall
	for _, c := range h.repo.transitionStageCalls {
		if c.StageID == stageID && c.To == run.StageStateFailed {
			out = append(out, c)
		}
	}
	return out
}

// served decodes a 200 response into a raw map, failing on any other status.
func provisionServed(t *testing.T, where string, w *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("%s status = %d, want 200:\n%s", where, w.Code, w.Body.String())
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("%s decode: %v", where, err)
	}
	return m
}

// provisionRefusal is the decoded 409 envelope.
type provisionRefusal struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
	Prompt *string `json:"prompt"`
}

// assertProvisionRefused asserts the signed /prompt refused the acceptance
// stage 409 wantCode with no prompt and no argv, and READS COMMITTED STATE:
// the stage reads failed, with exactly one failed transition carrying
// category C and a reason prefixed wantCode + ": ". It returns the envelope.
func assertProvisionRefused(t *testing.T, h *provisionPromptHarness, w *httptest.ResponseRecorder, wantCode string) provisionRefusal {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 %s:\n%s", w.Code, wantCode, w.Body.String())
	}
	var env provisionRefusal
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Error.Code != wantCode {
		t.Errorf("error code = %q, want %q", env.Error.Code, wantCode)
	}
	if env.Prompt != nil || strings.Contains(w.Body.String(), "Target instance URL") {
		t.Errorf("refusal carries a prompt:\n%s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), provisionArgvSentinel) {
		t.Errorf("refusal echoes the provision argv:\n%s", w.Body.String())
	}
	if strings.Contains(h.logBuf.String(), provisionArgvSentinel) {
		t.Errorf("refusal logged the provision argv:\n%s", h.logBuf.String())
	}
	if env.Error.Details["run_id"] != provisionGoldenRunID.String() || env.Error.Details["stage_id"] != provisionGoldenAcceptanceID.String() {
		t.Errorf("details = %v, want the run and stage ids", env.Error.Details)
	}
	if env.Error.Details["failed"] != true {
		t.Errorf("details.failed = %v, want true", env.Error.Details["failed"])
	}
	if st := h.repo.getStages[provisionGoldenAcceptanceID]; st.State != run.StageStateFailed {
		t.Errorf("stage state after refusal = %s, want failed", st.State)
	}
	failed := h.failedTransitions(provisionGoldenAcceptanceID)
	if len(failed) != 1 || failed[0].Completion == nil ||
		failed[0].Completion.FailureCategory == nil || *failed[0].Completion.FailureCategory != run.FailureC ||
		failed[0].Completion.FailureReason == nil ||
		!strings.HasPrefix(*failed[0].Completion.FailureReason, wantCode+": ") {
		t.Errorf("transitions to failed = %+v, want exactly one, category C, reason prefixed %q", failed, wantCode+": ")
	}
	return env
}

// assertProvisionServedNotFailed asserts nothing was refused or failed.
func assertProvisionServedNotFailed(t *testing.T, h *provisionPromptHarness) {
	t.Helper()
	if st := h.repo.getStages[provisionGoldenAcceptanceID]; st.State == run.StageStateFailed {
		t.Errorf("served fetch failed the acceptance stage")
	}
	if n := len(h.failedTransitions(provisionGoldenAcceptanceID)); n != 0 {
		t.Errorf("served fetch recorded %d failed transitions, want 0", n)
	}
	for _, msg := range []string{"acceptance_spec_provisioner_runner_capability_missing", acceptanceProvisionerReasonNotEnabled} {
		if n := len(h.logRecords(t, msg)); n != 0 {
			t.Errorf("served fetch logged %d %s records, want 0", n, msg)
		}
	}
}

// TestPromptResponse_AcceptanceProvision drives the REAL signed /prompt and
// unsigned /prompt-render handlers for ADR-160's spec-declared acceptance
// provisioner (D3 entitlement, D7 capability; #5989) and pins the shared wire
// golden the runner's decoder test consumes.
func TestPromptResponse_AcceptanceProvision(t *testing.T) {
	goldenPath := filepath.Join(repoRoot(t), "testdata", "wire", "acceptance_provision_prompt.json")

	t.Run("entitled capable runner: served and equals the golden", func(t *testing.T) {
		h := newProvisionPromptHarness(t, provisionTargetBlock, []string{"kuhlman-labs/fishhawk"})
		served := provisionServed(t, "/prompt", h.fetch(t, provisionGoldenAcceptanceID, provisionRunnerCapabilities))
		if _, ok := served["acceptance_provision"]; !ok {
			t.Fatalf("acceptance_provision absent on an entitled capable fetch")
		}
		if got, ok := served["acceptance_provisioner"]; ok {
			t.Errorf("acceptance_provisioner = %s, want the key absent on a target.provision stage", got)
		}
		var ap acceptanceProvision
		if err := json.Unmarshal(served["acceptance_provision"], &ap); err != nil {
			t.Fatalf("decode acceptance_provision: %v", err)
		}
		if !reflect.DeepEqual(ap.Argv, []string{"scripts/dev", "preview", provisionArgvSentinel}) ||
			!reflect.DeepEqual(ap.TeardownArgv, []string{"scripts/dev", "preview-down"}) ||
			ap.TimeoutSecs == nil || *ap.TimeoutSecs != 900 || ap.ReadyTimeoutSecs == nil || *ap.ReadyTimeoutSecs != 120 ||
			ap.Repo != "kuhlman-labs/fishhawk" {
			t.Errorf("acceptance_provision = %s, want the fixture's argv, teardown, 900/120 and the run repo", served["acceptance_provision"])
		}
		if *updateAcceptanceProvisionGolden {
			subset := map[string]json.RawMessage{}
			for _, k := range provisionGoldenKeys {
				subset[k] = served[k]
			}
			b, err := json.MarshalIndent(subset, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(goldenPath, append(b, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("read golden (regenerate with -update-acceptance-provision-golden): %v", err)
		}
		var golden map[string]json.RawMessage
		if err := json.Unmarshal(raw, &golden); err != nil {
			t.Fatalf("decode golden: %v", err)
		}
		if len(golden) != len(provisionGoldenKeys) {
			t.Errorf("golden carries %d keys, want exactly %v", len(golden), provisionGoldenKeys)
		}
		for _, k := range provisionGoldenKeys {
			if _, ok := golden[k]; !ok {
				t.Errorf("golden lacks %q", k)
				continue
			}
			if compactJSON(t, served[k]) != compactJSON(t, golden[k]) {
				t.Errorf("served %s = %s, golden %s = %s", k, served[k], k, golden[k])
			}
		}
		assertProvisionServedNotFailed(t, h)
	})

	t.Run("case-only entitlement: served", func(t *testing.T) {
		h := newProvisionPromptHarness(t, provisionTargetBlock, []string{"Kuhlman-Labs/FishHawk"})
		served := provisionServed(t, "/prompt", h.fetch(t, provisionGoldenAcceptanceID, provisionRunnerCapabilities))
		if _, ok := served["acceptance_provision"]; !ok {
			t.Errorf("acceptance_provision absent for a case-only entitlement match")
		}
		assertProvisionServedNotFailed(t, h)
	})

	t.Run("unentitled capable runner: refused 409 acceptance_provisioner_not_enabled", func(t *testing.T) {
		for _, c := range []struct {
			name     string
			entitled []string
		}{
			{"unset list", nil},
			{"different repo", []string{"acme/widgets"}},
		} {
			t.Run(c.name, func(t *testing.T) {
				h := newProvisionPromptHarness(t, provisionTargetBlock, c.entitled)
				env := assertProvisionRefused(t, h, h.fetch(t, provisionGoldenAcceptanceID, provisionRunnerCapabilities),
					acceptanceProvisionerReasonNotEnabled)
				if env.Error.Details["repo"] != "kuhlman-labs/fishhawk" ||
					env.Error.Details["entitlement_variable"] != "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS" {
					t.Errorf("details = %v, want repo kuhlman-labs/fishhawk and entitlement_variable FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", env.Error.Details)
				}
				for _, want := range []string{"kuhlman-labs/fishhawk", "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "restart the server"} {
					if !strings.Contains(env.Error.Message, want) {
						t.Errorf("message %q lacks %q", env.Error.Message, want)
					}
				}
				if failed := h.failedTransitions(provisionGoldenAcceptanceID); len(failed) == 1 && failed[0].Completion != nil &&
					failed[0].Completion.FailureReason != nil && !strings.Contains(*failed[0].Completion.FailureReason, "repository kuhlman-labs/fishhawk") {
					t.Errorf("failure reason %q does not name the repository", *failed[0].Completion.FailureReason)
				}
				recs := h.logRecords(t, acceptanceProvisionerReasonNotEnabled)
				if len(recs) != 1 {
					t.Fatalf("got %d %s records, want exactly 1:\n%s", len(recs), acceptanceProvisionerReasonNotEnabled, h.logBuf.String())
				}
				for k, want := range map[string]string{
					"run_id": provisionGoldenRunID.String(), "stage_id": provisionGoldenAcceptanceID.String(),
					"repo": "kuhlman-labs/fishhawk", "entitlement_variable": "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "level": "WARN",
				} {
					if recs[0][k] != want {
						t.Errorf("WARN record %s = %v, want %q", k, recs[0][k], want)
					}
				}
			})
		}
	})

	// Capability before entitlement (ADR-160 D7): an incapable runner of an
	// UNENTITLED repository is refused on the capability, never the
	// entitlement, so removing the capability arm changes the code.
	t.Run("capability wins: incapable runner, unentitled repository", func(t *testing.T) {
		h := newProvisionPromptHarness(t, provisionTargetBlock, nil)
		env := assertProvisionRefused(t, h, h.fetch(t, provisionGoldenAcceptanceID, stageEnvRunnerCapabilities),
			specProvisionerReasonCapabilityMissing)
		for _, want := range []string{"predates", "FISHHAWK_RUNNER_SPEC_PROVISIONERS", "spec-provisioner", "then retry the stage"} {
			if !strings.Contains(env.Error.Message, want) {
				t.Errorf("message %q lacks %q", env.Error.Message, want)
			}
		}
		if env.Error.Details["required_capability"] != "spec-provisioner" {
			t.Errorf("details.required_capability = %v, want spec-provisioner", env.Error.Details["required_capability"])
		}
		if n := len(h.logRecords(t, acceptanceProvisionerReasonNotEnabled)); n != 0 {
			t.Errorf("capability refusal also logged %d entitlement records, want 0", n)
		}
		recs := h.logRecords(t, "acceptance_spec_provisioner_runner_capability_missing")
		if len(recs) != 1 || recs[0]["required_capability"] != "spec-provisioner" || recs[0]["level"] != "WARN" {
			t.Errorf("capability WARN records = %v, want exactly one naming spec-provisioner", recs)
		}
	})

	t.Run("incapable runner, entitled repository: refused on the capability", func(t *testing.T) {
		for _, c := range []struct {
			name string
			caps string // "" = header absent
		}{
			{"stale token set", stageEnvRunnerCapabilities},
			{"no capability header", ""},
		} {
			t.Run(c.name, func(t *testing.T) {
				h := newProvisionPromptHarness(t, provisionTargetBlock, []string{"kuhlman-labs/fishhawk"})
				assertProvisionRefused(t, h, h.fetch(t, provisionGoldenAcceptanceID, c.caps), specProvisionerReasonCapabilityMissing)
			})
		}
	})

	t.Run("named provisioner, runner without the token: served, no acceptance_provision", func(t *testing.T) {
		h := newProvisionPromptHarness(t, namedProvisionerTargetBlock, []string{"kuhlman-labs/fishhawk"})
		served := provisionServed(t, "/prompt", h.fetch(t, provisionGoldenAcceptanceID, stageEnvRunnerCapabilities))
		if got, ok := served["acceptance_provision"]; ok {
			t.Errorf("acceptance_provision = %s on a named-provisioner stage, want the key absent", got)
		}
		if got := string(served["acceptance_provisioner"]); got != `"dev_preview"` {
			t.Errorf("acceptance_provisioner = %s, want \"dev_preview\"", got)
		}
		assertProvisionServedNotFailed(t, h)
	})

	// The refusal is gated on the acceptance stage type: the resolver reads
	// the workflow's acceptance stage whichever stage is fetched, so a plan
	// stage of an UNENTITLED provision workflow fetched WITHOUT the token is
	// served only because of the type gate.
	t.Run("provision workflow, plan stage without the token: served", func(t *testing.T) {
		h := newProvisionPromptHarness(t, provisionTargetBlock, nil)
		_, err := h.s.cfg.RunRepo.GetStage(context.Background(), provisionGoldenPlanStageID)
		if err != nil {
			t.Fatalf("GetStage: %v", err)
		}
		h.repo.getStages[provisionGoldenPlanStageID].State = run.StageStateRunning
		served := provisionServed(t, "/prompt plan", h.fetch(t, provisionGoldenPlanStageID, ""))
		if got, ok := served["acceptance_provision"]; ok {
			t.Errorf("plan stage carries acceptance_provision = %s, want absent", got)
		}
		if n := len(h.failedTransitions(provisionGoldenPlanStageID)); n != 0 {
			t.Errorf("plan fetch recorded %d failed transitions, want 0", n)
		}
		assertProvisionServedNotFailed(t, h)
	})

	t.Run("/prompt-render: served, block only when entitled, never fails the stage", func(t *testing.T) {
		for _, c := range []struct {
			name      string
			entitled  []string
			wantBlock bool
		}{
			{"entitled", []string{"kuhlman-labs/fishhawk"}, true},
			{"unentitled", nil, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				h := newProvisionPromptHarness(t, provisionTargetBlock, c.entitled)
				served := provisionServed(t, "/prompt-render", promptRenderRequest(t, h.s, provisionGoldenAcceptanceID))
				if _, ok := served["acceptance_provision"]; ok != c.wantBlock {
					t.Errorf("acceptance_provision present = %v, want %v", ok, c.wantBlock)
				}
				if got, ok := served["acceptance_provisioner"]; ok {
					t.Errorf("acceptance_provisioner = %s, want absent", got)
				}
				assertProvisionServedNotFailed(t, h)
			})
		}
	})

	t.Run("provision plus stage_environment, both tokens: served with both fields", func(t *testing.T) {
		h := newProvisionPromptHarness(t, provisionStageEnvTargetBlock, []string{"kuhlman-labs/fishhawk"})
		served := provisionServed(t, "/prompt", h.fetch(t, provisionGoldenAcceptanceID, provisionRunnerCapabilities))
		if _, ok := served["acceptance_provision"]; !ok {
			t.Errorf("acceptance_provision absent")
		}
		if got := string(served["acceptance_stage_environment"]); got != "true" {
			t.Errorf("acceptance_stage_environment = %q, want true", got)
		}
		assertProvisionServedNotFailed(t, h)
	})
}

// TestSignedPrompt_AcceptanceProvisionNeverServedUndeclared is the #5988
// interval's done-means on the SIGNED RUNNER ROUTE (GET
// /v0/stages/{id}/prompt): over {capability present, absent} x {entitled,
// unentitled}, every 200 for a target.provision acceptance stage carries
// acceptance_provision and never acceptance_provisioner, and every other
// outcome is a 409 with the stage failed category C. Only the capable,
// entitled cell is served. /prompt-render is never a runner path and is not
// part of this matrix.
func TestSignedPrompt_AcceptanceProvisionNeverServedUndeclared(t *testing.T) {
	for _, capable := range []bool{true, false} {
		for _, entitled := range []bool{true, false} {
			t.Run(fmt.Sprintf("capable=%v entitled=%v", capable, entitled), func(t *testing.T) {
				var list []string
				if entitled {
					list = []string{"kuhlman-labs/fishhawk"}
				}
				caps := stageEnvRunnerCapabilities
				if capable {
					caps = provisionRunnerCapabilities
				}
				h := newProvisionPromptHarness(t, provisionTargetBlock, list)
				w := h.fetch(t, provisionGoldenAcceptanceID, caps)
				switch w.Code {
				case http.StatusOK:
					served := provisionServed(t, "/prompt", w)
					if _, ok := served["acceptance_provision"]; !ok {
						t.Errorf("200 for a target.provision stage without acceptance_provision (served as undeclared):\n%s", w.Body.String())
					}
					if _, ok := served["acceptance_provisioner"]; ok {
						t.Errorf("200 for a target.provision stage carries acceptance_provisioner")
					}
					assertProvisionServedNotFailed(t, h)
				case http.StatusConflict:
					want := acceptanceProvisionerReasonNotEnabled
					if !capable {
						want = specProvisionerReasonCapabilityMissing
					}
					assertProvisionRefused(t, h, w, want)
				default:
					t.Fatalf("status = %d, want 200 or 409:\n%s", w.Code, w.Body.String())
				}
				if wantOK := capable && entitled; (w.Code == http.StatusOK) != wantOK {
					t.Errorf("status = %d, want served=%v", w.Code, wantOK)
				}
			})
		}
	}
}

// TestStageRead_AcceptanceProvisionEntitlement drives GET /v0/stages/{id} and
// GET /v0/runs/{id}/stages: acceptance_provision_entitlement is enabled
// (case-folded) or not_enabled on a target.provision acceptance stage, absent
// on a named-provisioner acceptance stage and on the implement stage, and
// argv never reaches the read.
func TestStageRead_AcceptanceProvisionEntitlement(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		target   string
		entitled []string
		want     string // "" = key absent on the acceptance row
	}{
		{"enabled, case-folded", provisionTargetBlock, []string{"Kuhlman-Labs/FishHawk"}, `"enabled"`},
		{"not enabled", provisionTargetBlock, nil, `"not_enabled"`},
		{"named provisioner", namedProvisionerTargetBlock, []string{"kuhlman-labs/fishhawk"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := newStagesRunRepo()
			runID := uuid.New()
			implID, accID := uuid.New(), uuid.New()
			repo.stages[runID] = []*run.Stage{
				{ID: implID, RunID: runID, Sequence: 0, Type: run.StageTypeImplement,
					ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
					State: run.StageStateSucceeded, CreatedAt: now, UpdatedAt: now},
				{ID: accID, RunID: runID, Sequence: 1, Type: run.StageTypeAcceptance,
					ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
					State: run.StageStatePending, CreatedAt: now, UpdatedAt: now},
			}
			repo.runForGet = &run.Run{ID: runID, Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change",
				WorkflowSpec: acceptanceProvisionTestSpec(t, c.target)}
			s := New(Config{Addr: "127.0.0.1:0", RunRepo: &stageGetRepo{stagesRunRepo: repo},
				AcceptanceSpecProvisionerRepos: c.entitled})
			get := func(path string) []byte {
				t.Helper()
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("GET %s = %d:\n%s", path, w.Code, w.Body.String())
				}
				if strings.Contains(w.Body.String(), provisionArgvSentinel) {
					t.Errorf("GET %s carries the provision argv:\n%s", path, w.Body.String())
				}
				return w.Body.Bytes()
			}
			check := func(where string, obj map[string]json.RawMessage, want string) {
				t.Helper()
				got, ok := obj["acceptance_provision_entitlement"]
				switch {
				case want == "" && ok:
					t.Errorf("%s: acceptance_provision_entitlement = %s, want the key absent", where, got)
				case want != "" && string(got) != want:
					t.Errorf("%s: acceptance_provision_entitlement = %s (present=%v), want %s", where, got, ok, want)
				}
			}
			var single map[string]json.RawMessage
			if err := json.Unmarshal(get(fmt.Sprintf("/v0/stages/%s", accID)), &single); err != nil {
				t.Fatal(err)
			}
			check("GET stage acceptance", single, c.want)
			var impl map[string]json.RawMessage
			if err := json.Unmarshal(get(fmt.Sprintf("/v0/stages/%s", implID)), &impl); err != nil {
				t.Fatal(err)
			}
			check("GET stage implement", impl, "")

			var list struct {
				Items []map[string]json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal(get(fmt.Sprintf("/v0/runs/%s/stages", runID)), &list); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 2 {
				t.Fatalf("got %d stages, want 2", len(list.Items))
			}
			for _, it := range list.Items {
				switch string(it["type"]) {
				case `"acceptance"`:
					check("list acceptance", it, c.want)
				case `"implement"`:
					check("list implement", it, "")
				}
			}
		})
	}
}

// TestAcceptanceProvisionRefusals_DocumentedInOpenAPI binds the two refusal
// codes and the two wire fields to BOTH API companions, so a renamed code or
// field cannot ship undocumented.
func TestAcceptanceProvisionRefusals_DocumentedInOpenAPI(t *testing.T) {
	root := repoRoot(t)
	for _, c := range []struct {
		file  string
		wants []string
	}{
		{filepath.Join("docs", "api", "v0.openapi.yaml"), []string{
			specProvisionerReasonCapabilityMissing, acceptanceProvisionerReasonNotEnabled,
			"acceptance_provision:", "acceptance_provision_entitlement:", "not_enabled",
		}},
		{filepath.Join("docs", "api", "v0.md"), []string{
			specProvisionerReasonCapabilityMissing, acceptanceProvisionerReasonNotEnabled,
			"`acceptance_provision`", "`acceptance_provision_entitlement`", "not_enabled",
		}},
	} {
		raw, err := os.ReadFile(filepath.Join(root, c.file))
		if err != nil {
			t.Fatalf("read %s: %v", c.file, err)
		}
		for _, want := range c.wants {
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s does not document %q", c.file, want)
			}
		}
	}
}
