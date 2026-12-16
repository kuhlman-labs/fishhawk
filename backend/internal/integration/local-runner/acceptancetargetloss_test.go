package localrunnere2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
)

// Keep the agent's input, the effective input rows (for non-array or
// ambiguous JSON), and the backend's expected disposition independent of
// anything the runner sends.
type targetExpectation struct {
	loss, normalized string
	periodic         bool
	demotions        int
	verdict, outcome string
	counts           object
}

func replayLoss() targetExpectation {
	return targetExpectation{
		loss: "stale", demotions: 3, verdict: "undecidable", outcome: "undecidable",
		counts: object{"criteria_total": 2, "criteria_passed": 0, "criteria_failed": 0,
			"criteria_skipped": 0, "criteria_undecidable": 2, "failure_mode": "", "replay": nil, "transcript": nil},
	}
}

func TestE2E_LocalRunner_AcceptanceTargetLoss(t *testing.T) {
	suite := newAcceptanceSuite(t)
	for _, name := range []string{
		"closed", "stale", "verifiedThenUnknown", "laterVerified", "periodicRecovered", "oneMiss", "neverVerified", "alternate",
		"ordinaryReplay", "keyedFile", "keyedObject", "aliasRows", "transcript",
		"retiredFailure", "blockingSurvivor", "addedFailure", "excludedOnly", "allSkipped", "noRows",
		"liveFailure", "errorEnvelope", "retirementOnly",
	} {
		t.Run(name, func(t *testing.T) {
			c := acceptanceCase{body: threePass}
			want := replayLoss()
			counts := want.counts
			corpus := true
			switch name {
			case "verifiedThenUnknown", "laterVerified":
				want.loss = "unverifiable"
			case "closed":
				want.loss = "unreachable"
			case "periodicRecovered":
				want.periodic = true
			case "oneMiss", "neverVerified":
				want.loss, want.demotions, want.verdict, want.outcome = "", 0, "passed", "accepted"
				counts["criteria_passed"], counts["criteria_undecidable"] = 2, 0
			case "alternate":
				c.alternate = true
			case "keyedFile":
				c.keyedFile = true
			case "keyedObject":
				corpus = false
				c.body = `{"verdict":"passed","criteria":{"run-readable":{"result":"passed","observed":"map row"}}}`
				want.normalized = `{"verdict":"passed","criteria":[{"id":"run-readable","result":"passed","observed":"map row"}]}`
				want.demotions, counts["criteria_total"], counts["criteria_undecidable"] = 1, 1, 1
			case "aliasRows":
				// The last values win on input. Sorting the conflicting
				// spellings on replay injection would resurrect shadow passes.
				c.keyedFile = true
				c.body = `{"verdict":"failed","VERDICT":"passed","criteria":[{"id":"run-readable","result":"passed"}],"Criteria":[
					{"id":"stages-listed","ID":"run-readable","result":"passed","Result":"skipped"},
					{"id":"stages-listed","result":"passed","result":"undecidable","undecidable_reason":"agent unsure"},
					{"id":"scenario:issue-7/crit-c","result":"passed","RESULT":"skipped"}]}`
				want.normalized = `{"verdict":"passed","criteria":[{"id":"run-readable","result":"skipped"},
					{"id":"stages-listed","result":"undecidable","undecidable_reason":"agent unsure"},
					{"id":"scenario:issue-7/crit-c","result":"skipped"}]}`
				want.demotions, counts["criteria_skipped"], counts["criteria_undecidable"] = 0, 1, 1
			case "transcript":
				c.transcript = passTranscript
			case "retiredFailure", "blockingSurvivor", "addedFailure", "liveFailure", "errorEnvelope":
				corpus, c.body = false, retiredFailure
				want.demotions, counts["criteria_failed"], counts["criteria_undecidable"] = 1, 1, 1
				counts["failure_mode"] = "assertion_fail"
				switch name {
				case "retiredFailure":
					c.retireCriterion, c.nonblocking = true, true
					counts["downgrade_basis"], counts["retired_criterion_ids"] = "retired_criteria_only", []string{"run-readable"}
				case "addedFailure":
					c.retireCriterion, c.addCriterion, c.nonblocking = true, true, true
					c.body = `{"verdict":"failed","failure_mode":"assertion_fail","criteria":[{"id":"label-visible","result":"failed","observed":"no label"},` + listPass + `]}`
					counts["downgrade_basis"] = "added_criteria_only"
					counts["added_criterion_ids"], counts["added_criteria_failed"] = []string{"label-visible"}, []string{"label-visible"}
				default:
					c.retireCriterion = name == "blockingSurvivor"
					want.verdict, want.outcome = "failed", "rejected"
					if name == "errorEnvelope" {
						c.body = strings.Replace(retiredFailure, "assertion_fail", "error", 1)
						counts["failure_mode"] = "error"
					}
				}
			case "excludedOnly", "allSkipped", "noRows":
				corpus = false
				want.verdict, want.outcome = "not_validated", "not_validated"
				switch name {
				case "excludedOnly":
					c.retireCriterion, c.addCriterion, c.body = true, true, excludedOnly
					want.demotions, counts["basis"] = 2, "added-only-observed"
				case "allSkipped":
					c.body = `{"verdict":"passed","criteria":[{"id":"run-readable","result":"skipped"},{"id":"stages-listed","result":"skipped"}]}`
					want.demotions, counts["criteria_undecidable"], counts["criteria_skipped"], counts["basis"] = 0, 0, 2, "all-skip-observed"
				case "noRows":
					c.body = `{"verdict":"passed","criteria":[]}`
					want.demotions, counts["criteria_undecidable"], counts["criteria_total"], counts["basis"] = 0, 0, 0, "no-rows-observed"
				}
			case "retirementOnly":
				// Same eligible input and approval as Baseline/retirementWithPass,
				// with an independent bare origin starting at the candidate.
				c.body = onePass
				want.demotions, counts["criteria_total"], counts["criteria_undecidable"] = 1, 1, 1
			}
			c.repo = newAcceptanceRepo(t, corpus, name == "retirementOnly")
			history := programTarget(&c, name)
			r := suite.run(t, c)
			checkProbeHistory(t, r, c, history)
			want.check(t, r, c)
		})
	}
}

// Script the first reply before admission, including the gate-only match.
// Hold the shim through the requested samples. The fixture releases it on
// return or bounded rescue. Ordinary cases change identity only at readiness.
func programTarget(c *acceptanceCase, name string) []healthReply {
	good := verifiedHead(c.repo.head)
	stale := verifiedHead(strings.Repeat("f", 40))
	unknown := healthReply{200, `{"ok":true}`}
	history := []healthReply{good, stale, stale}
	waitFor := 1
	switch name {
	case "closed":
		history = []healthReply{good}
	case "verifiedThenUnknown":
		history = []healthReply{good, unknown, unknown}
	case "laterVerified":
		// A subsequent request proves that the worker finished processing
		// the good response before cancellation can interrupt it.
		history, waitFor = []healthReply{unknown, good, unknown, unknown}, 3
	case "periodicRecovered":
		history, waitFor = []healthReply{good, stale, stale, good}, 4
	case "oneMiss":
		history, waitFor = []healthReply{good, stale, good, good}, 3
	case "neverVerified":
		history, waitFor = []healthReply{unknown, unknown, unknown}, 2
	default:
		c.ready = func(ctx context.Context, p *acceptanceTarget, _ func()) error {
			if err := p.wait(ctx, 1); err != nil {
				return err
			}
			p.serve(stale)
			return nil
		}
		return history
	}
	c.initial = history
	c.ready = func(ctx context.Context, p *acceptanceTarget, _ func()) error {
		if err := p.wait(ctx, waitFor); err != nil {
			return err
		}
		if name == "closed" {
			p.Close()
		}
		return nil
	}
	return history
}

func checkProbeHistory(t *testing.T, r *acceptanceResult, c acceptanceCase, want []healthReply) {
	t.Helper()
	probes := r.probes
	if len(c.initial) == 0 {
		// Until the shim is ready, periodic probes repeat the admission
		// match. Keep one match and require both consecutive stale replies.
		for len(probes) > 1 && probes[0] == want[0] && probes[1] == want[0] {
			probes = probes[1:]
		}
	}
	if len(probes) < len(want) || !slices.Equal(probes[:len(want)], want) {
		t.Errorf("probe history %v, want prefix %v", r.probes, want)
	}
	gate := "acceptance_target_verified"
	if want[0] != verifiedHead(r.head) {
		gate = "acceptance_target_unverified"
	}
	if !strings.Contains(r.stderr, gate) {
		t.Errorf("missing admission event %s", gate)
	}
}

// Check the committed outcome independently of the evidence comparisons.
// In particular a bypass can produce a perfectly valid, signed acceptance.
func (w targetExpectation) check(t *testing.T, r *acceptanceResult, c acceptanceCase) {
	t.Helper()
	r.checkPrompt(t, c)
	retirement := c.repo.origin != ""
	if retirement {
		r.checkRetirement(t, false)
	} else {
		x := r.request(t, "pull-request", "", 200)
		fields(t, "non-push", decode(t, x.body), object{"outcome": "acceptance_scenarios_not_pushed", "persist_outcome": "persist_skipped", "reason": "no_run_branch"})
		if len(r.audits[pushCategory]) != 0 || len(r.audits["acceptance_scenarios_not_pushed"]) != 1 {
			t.Error("expected only a non-push report")
		}
	}

	if w.normalized == "" {
		w.normalized = c.body
	}
	want := decode(t, []byte(w.normalized))
	if c.repo.corpus {
		want["replay"] = r.replay(retirement)
		replay := r.replay(retirement)
		delete(replay, "scenarios")
		passed, skipped := 0, 0
		switch {
		case w.loss == "":
			passed = 1
		case !retirement:
			skipped = 1
		}
		replay["scenarios_passed"], replay["scenarios_skipped"], replay["scenarios_failed"] = passed, skipped, 0
		replay["coverage_mismatch"], replay["served_mismatch"], replay["unattributed_served_count"] = false, false, 0
		for _, key := range []string{"scenarios_unreported", "scenarios_duplicated", "scenarios_unexpected"} {
			replay[key], replay[key+"_total"] = []string{}, 0
		}
		w.counts["replay"] = replay
	}
	var ref object
	if c.transcript != "" {
		resp := r.checkArtifact(t, artifact.KindAcceptanceTranscript, "acceptance/transcript")
		x := r.request(t, "acceptance/transcript", "", 201)
		if !bytes.Equal(encode(t, decode(t, x.body)), encode(t, decode(t, []byte(passTranscript)))) {
			t.Errorf("changed passing transcript: %.512s", x.body)
		}
		ref = object{"artifact_id": resp["id"], "content_hash": digest(x.body)}
		w.counts["transcript"] = object{"artifact_id": ref["artifact_id"], "content_hash": ref["content_hash"],
			"criteria": nil, "summary_suppressed": "criterion_outcome_disagrees", "disagreeing_ids": []string{"run-readable"}}
	}
	r.checkOutcome(t, want["verdict"].(string), w.verdict, w.outcome, w.counts)
	p := decode(t, r.audits[outcomeCategory][0].Payload)
	for _, key := range []string{"added_criterion_ids", "added_criteria_failed"} {
		if _, ok := w.counts[key]; !ok {
			absent(t, "outcome", p, key)
		}
	}
	wantArtifacts := 1
	if ref != nil {
		wantArtifacts++
	}
	if len(r.artifacts) != wantArtifacts {
		t.Errorf("got %d stage artifacts, want %d", len(r.artifacts), wantArtifacts)
	}

	w.checkTraces(t, r, c, want)
	if ref != nil {
		want["transcript"] = ref
	}
	for i, x := range r.requests("acceptance", "") {
		where := fmt.Sprintf("signed attempt %d", i+1)
		if len(c.body) > verdictLimit {
			checkBoundedReport(t, where, x.body, want, i)
		} else {
			checkTargetReport(t, where, x.body, want)
		}
	}
}

// Check keys before decoding into maps can hide duplicates. Replay metadata
// is serialized from a struct, so its JSON member order is immaterial.
func checkTargetReport(t *testing.T, where string, body []byte, want object) {
	t.Helper()
	if keys, expected := rawKeys(t, body), rawKeys(t, encode(t, want)); !slices.Equal(keys, expected) {
		t.Errorf("%s envelope keys %v, want %v", where, keys, expected)
	}
	var report struct{ Criteria []json.RawMessage }
	mustOK(t, json.Unmarshal(body, &report))
	rows := want["criteria"].([]any)
	for i := range min(len(report.Criteria), len(rows)) {
		if keys, expected := rawKeys(t, report.Criteria[i]), rawKeys(t, encode(t, rows[i])); !slices.Equal(keys, expected) {
			t.Errorf("%s row %d keys %v, want %v", where, i, keys, expected)
		}
	}
	checkReport(t, where, decode(t, body), want)
}

// Compare the independent policy record with the structured log and both
// stored packs. Model history stays descriptive even on a withdrawn pass.
func (w targetExpectation) checkTraces(t *testing.T, r *acceptanceResult, c acceptanceCase, want object) {
	t.Helper()
	const lost = "acceptance_target_lost"
	wantLosses := 0
	var policy object
	logs := 0
	for line := range strings.SplitSeq(r.stderr, "\n") {
		var event object
		if json.Unmarshal([]byte(line), &event) != nil || event["event"] != lost {
			continue
		}
		logs++
		stamp, _ := event["time"].(string)
		when, err := time.Parse(time.RFC3339Nano, stamp)
		phase := event["phase"]
		if err != nil || when.IsZero() || !strings.HasSuffix(stamp, "Z") || (phase != "final" && phase != "periodic") {
			t.Errorf("invalid confirmation time or phase: %v", event)
		}
		if w.periodic && phase != "periodic" {
			t.Errorf("loss before recovery recorded as %v", phase)
		}
		policy = object{"event": lost, "run_id": r.runID, "stage_id": r.stageID, "time": stamp,
			"phase": phase, "outcome": w.loss, "demoted_count": w.demotions}
		if !bytes.Equal(encode(t, event), encode(t, policy)) {
			t.Errorf("loss log %v, want %v", event, policy)
		}
		delete(policy, "event")
		policy["check"] = lost
	}
	if w.loss != "" {
		wantLosses = 1
		for _, raw := range want["criteria"].([]any) {
			row := raw.(object)
			if row["result"] == "passed" {
				row["result"] = "undecidable"
				row["undecidable_reason"] = fmt.Sprintf("Runner-confirmed target loss (%s, %s). Restore preview and revalidate.", policy["phase"], w.loss)
			}
		}
	}
	if logs != wantLosses {
		t.Errorf("loss logs %d, want %d", logs, wantLosses)
	}
	for variant, lines := range r.traces {
		losses, results, evidence := 0, 0, 0
		for _, line := range lines {
			switch line.Kind {
			case "result":
				results++
				model := decode(t, line.Data)
				if c.keyedFile {
					absent(t, variant+" file result", model, "structured_output")
				} else {
					fields(t, variant+" model", model, object{"structured_output": decode(t, []byte(c.body))})
				}
			case "policy_event":
				data := decode(t, line.Data)
				if data["check"] == lost {
					losses++
					if len(line.Data) > 512 || !bytes.Equal(encode(t, data), encode(t, policy)) || data["time"] != line.Timestamp.UTC().Format(time.RFC3339Nano) {
						t.Errorf("%s loss event %.512s, want %v", variant, line.Data, policy)
					}
				}
			case "acceptance_evidence":
				evidence++
				checkTargetReport(t, variant, line.Data, want)
			}
		}
		if losses != wantLosses || results != 1 || evidence != 1 {
			t.Errorf("%s loss/result/evidence counts %d/%d/%d, want %d/1/1", variant, losses, results, evidence, wantLosses)
		}
	}
}

const (
	verdictLimit = 256 << 10
	smallerLimit = 1600
)

// Reject on the actual request length inside the recorder. The fitting
// request still has to authenticate and commit through the normal handler.
func limitVerdict(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/acceptance") && r.ContentLength > smallerLimit {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = fmt.Fprintf(w, `{"error":{"code":"body_too_large","message":"acceptance body exceeds size cap","details":{"limit_bytes":%d}}}`, smallerLimit)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func TestE2E_LocalRunner_AcceptanceTargetBounds(t *testing.T) {
	suite := newAcceptanceSuite(t)
	synthetic := "ghp_" + strings.Repeat("b", 36)
	prose := func(label string) string {
		return label + " " + strings.Repeat("界", 16000) + " middle " + strings.Repeat("語", 16000) + " " + label
	}
	body := string(encode(t, object{"verdict": "passed", "criteria": []object{
		{"id": "run-readable", "result": "passed", "observed": synthetic + " " + prose("widget")},
		{"id": "stages-listed", "result": "undecidable", "undecidable_reason": prose("agent")},
		{"id": "scenario:issue-7/crit-c", "result": "passed", "observed": prose("replay")},
	}}))
	if len(body) <= verdictLimit || len(body) >= 1<<20 {
		t.Fatalf("keyed verdict size %d outside test range", len(body))
	}
	for _, name := range []string{"bounded", "smallerLimit"} {
		t.Run(name, func(t *testing.T) {
			c := acceptanceCase{repo: newAcceptanceRepo(t, true, false), body: body, keyedFile: true, transcript: passTranscript}
			attempts := 1
			if name == "smallerLimit" {
				c.insideRecorder, attempts = limitVerdict, 2
			}
			history := programTarget(&c, name)
			r := suite.invoke(t, c)
			r.checkSuccess(t, c, attempts)
			checkProbeHistory(t, r, c, history)
			if attempts == 2 {
				first := r.request(t, "acceptance", "", 413)
				if len(first.body) <= smallerLimit || r.requests("acceptance", "")[0].status != 413 {
					t.Errorf("expected oversized first attempt, got %d bytes", len(first.body))
				}
				fields(t, "413", decode(t, first.response), object{"error": object{"code": "body_too_large",
					"message": "acceptance body exceeds size cap", "details": object{"limit_bytes": smallerLimit}}})
			}
			want := replayLoss()
			want.demotions = 2
			want.normalized = strings.Replace(body, synthetic, "[REDACTED:github-pat-classic]", 1)
			want.check(t, r, c)
		})
	}
}

// Check each excerpt against the full scrubbed source, including the byte
// count. Rebounding from an already shortened field gives a different count.
// Restore only checked excerpts for the exact comparison of all other fields.
func checkBoundedReport(t *testing.T, where string, body []byte, full object, attempt int) {
	t.Helper()
	limit, fieldCap := verdictLimit, 2048
	if attempt > 0 {
		limit, fieldCap = smallerLimit, 128
	}
	if len(body) > limit || !utf8.Valid(body) {
		t.Errorf("%s invalid UTF-8 or length %d above %d", where, len(body), limit)
	}
	got := decode(t, body)
	rows, _ := got["criteria"].([]any)
	for i, key := range []string{"observed", "undecidable_reason", "observed"} {
		if i >= len(rows) {
			break // checkReport names the missing rows.
		}
		row := rows[i].(object)
		original := full["criteria"].([]any)[i].(object)[key].(string)
		excerpt, _ := row[key].(string)
		head, rest, _ := strings.Cut(excerpt, "\n… [truncated ")
		n, tail, _ := strings.Cut(rest, " bytes] …\n")
		if head == "" || tail == "" || len(excerpt) > fieldCap || len(excerpt) < fieldCap-6 ||
			!strings.HasPrefix(original, head) || !strings.HasSuffix(original, tail) ||
			n != fmt.Sprint(len(original)-len(head)-len(tail)) {
			t.Errorf("%s row %d %s: invalid %d-byte excerpt from %d bytes (omitted %.16s)", where, i, key, len(excerpt), len(original), n)
			continue
		}
		row[key] = original
	}
	checkReport(t, where, got, full)
}
