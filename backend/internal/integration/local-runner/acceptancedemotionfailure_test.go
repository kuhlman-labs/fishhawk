package localrunnere2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const demotionFailureReason = "acceptance_verdict_demotion_failed"

func TestE2E_LocalRunner_AcceptanceDemotionFailure(t *testing.T) {
	suite := newAcceptanceSuite(t)
	for _, fault := range []string{"decode", "rewrite", "revalidation"} {
		t.Run(fault, func(t *testing.T) {
			repo := newAcceptanceRepo(t, true, true)
			before := repo.snapshot(t)
			unknown := healthReply{200, `{}`}
			c := acceptanceCase{
				repo: repo, keyedFile: true, transcript: passTranscript,
				// The keyed map must become a flat row before the fault fires.
				body:       `{"verdict":"passed","criteria":{"run-readable":{"result":"passed","steps_taken":"GET /runs/101","expected":"widget run","observed":"widget run 101"}}}`,
				helperArgs: []string{"-test.run=^TestHelperProcessAcceptanceDemotionFailure$", "--", "local-runner-demotion", fault},
				ready: func(_ context.Context, target *acceptanceTarget, _ func()) error {
					target.serve(unknown)
					return nil
				},
			}
			r := suite.invoke(t, c)
			r.checkPrompt(t, c)
			if n := len(r.probes); n < 3 || r.probes[0] != verifiedHead(repo.head) || r.probes[n-2] != unknown || r.probes[n-1] != unknown {
				t.Errorf("expected verified admission then two misses, got %v", r.probes)
			}
			r.checkDemotionFailureLogs(t, fault)
			r.checkDemotionFailureTraces(t)
			if after := repo.snapshot(t); !reflect.DeepEqual(before, after) {
				t.Errorf("private branch changed from %s to %s, tree %v, ledger %v", before.head, after.head, after.tree, after.ledger)
			}
			r.checkDemotionFailureDelivery(t)
		})
	}
}

func (r *acceptanceResult) checkDemotionFailureLogs(t *testing.T, fault string) {
	t.Helper()
	// A passing go test wrapper must have called the failing runner once.
	marker := fmt.Sprintf("local-runner-demotion %s: calls=1 run returned 1", fault)
	if r.exit != 0 || !slices.Contains(strings.Split(r.stderr, "\n"), marker) {
		t.Errorf("helper exit %d, want 0 and %q\n%s", r.exit, marker, r.stderr)
	}
	completed, diagnostics := 0, 0
	for line := range strings.SplitSeq(r.stderr, "\n") {
		var entry object
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		event, _ := entry["event"].(string)
		if strings.HasPrefix(event, "acceptance_transcript_") {
			t.Errorf("unexpected transcript processing: %s", event)
		}
		switch event {
		case "runner_completed":
			completed++
			fields(t, "completion", entry, object{"outcome": "failed", "category": "B", "reason": demotionFailureReason, "err_class": "other"})
		case demotionFailureReason:
			diagnostics++
			fields(t, "diagnostic", entry, object{"run_id": r.runID, "stage_id": r.stageID})
			absent(t, "diagnostic", entry, "detail")
		}
	}
	if completed != 1 || diagnostics != 1 {
		t.Errorf("want one failed completion and %s diagnostic, got %d and %d", demotionFailureReason, completed, diagnostics)
	}
}

func (r *acceptanceResult) checkDemotionFailureTraces(t *testing.T) {
	t.Helper()
	for variant, lines := range r.traces {
		manifest := decode(t, lines[0].Data)
		if failed, ok := manifest["agent_failed"]; ok && failed != false {
			t.Errorf("%s agent_failed=%v, want absent or false", variant, failed)
		}
		absent(t, variant, manifest, "agent_failure_category", "agent_failure_reason")
		losses, results := 0, 0
		for _, line := range lines {
			switch line.Kind {
			case "result":
				results++
				absent(t, variant+" keyed result", decode(t, line.Data), "structured_output")
			case "acceptance_evidence":
				t.Errorf("%s unexpected acceptance_evidence after demotion failure", variant)
			case "policy_event":
				data := decode(t, line.Data)
				if data["check"] == "acceptance_target_lost" {
					losses++
					fields(t, variant+" loss", data, object{"run_id": r.runID, "stage_id": r.stageID, "outcome": "unverifiable",
						"demoted_count": 0, "time": line.Timestamp.UTC().Format(time.RFC3339Nano)})
					if len(data) != 7 || (data["phase"] != "final" && data["phase"] != "periodic") {
						t.Errorf("%s unexpected loss fields: %s", variant, line.Data)
					}
				}
			}
		}
		if losses != 1 || results != 1 {
			t.Errorf("%s loss events=%d, model results=%d, want one each", variant, losses, results)
		}
	}
}

func (r *acceptanceResult) checkDemotionFailureDelivery(t *testing.T) {
	t.Helper()
	const drop = "acceptance_scenario_retirement_dropped"
	var paths []string
	for _, x := range r.wire {
		paths = append(paths, strings.SplitN(x.path, "/", 5)[4])
	}
	if !slices.Equal(paths, []string{"prompt", "trace", "trace", "pull-request"}) {
		t.Errorf("unexpected exchanges %v, want only prompt, two traces and retirement drop", paths)
	}
	if len(r.artifacts) != 0 {
		t.Errorf("stored %d stage artifacts after demotion failure", len(r.artifacts))
	}
	for _, category := range []string{outcomeCategory, pushCategory, "acceptance_scenarios_not_pushed", "acceptance_reopened"} {
		if n := len(r.audits[category]); n != 0 {
			t.Errorf("unexpected %s rows: %d", category, n)
		}
	}
	if rows := r.audits[drop]; len(rows) != 1 {
		t.Errorf("expected one retirement drop, got %d", len(rows))
	} else {
		fields(t, "drop audit", decode(t, rows[0].Payload), object{"run_id": r.runID, "stage_id": r.stageID, "auth_method": "ed25519",
			"reason": demotionFailureReason, "retired": r.retired, "scenario_ids": []string{"scenario:issue-7/crit-c"}})
	}
	x := r.request(t, "pull-request", "", 200)
	if keys := rawKeys(t, x.body); !slices.Equal(keys, []string{"outcome", "reason", "retired"}) {
		t.Errorf("unexpected signed retirement drop keys: %v", keys)
	}
	fields(t, "signed drop", decode(t, x.body), object{"outcome": drop, "reason": demotionFailureReason, "retired": r.retired})
	fields(t, "drop response", decode(t, x.response), object{"stage_id": r.stageID, "outcome": drop})
}
