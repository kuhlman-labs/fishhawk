package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
)

// E86.8 / #4250: resolveMergeCandidateFixupEvidence binds a fix-up to the
// failed merge-candidate verdict it answers. Every mode seeds the chain by
// construction (append order = sequence) and reads the resolver's result.

const (
	mcfeFailures = "--- FAIL: TestEarlyThing (0.01s)\n    early_test.go:42: want 1, got 2\n"
	mcfeTail     = "scripts/test: 1 of 8 modules failed:\n  - ./backend\n"
)

func (f *mcvFixture) seedFixup() {
	id := f.impl.ID
	f.appendRow(&id, CategoryStageFixupTriggered, map[string]any{
		"concerns": []map[string]any{{"severity": "high", "category": "merge_candidate", "note": "make verify pass"}},
	})
}

func (f *mcvFixture) seedVerdictEvidence(result string, ev mergeCandidateOutputEvidence) {
	id := f.impl.ID
	f.appendRow(&id, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: mcvHead, Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: mcvCommand,
		Result: result, OutputTail: ev.Tail, Failures: ev.Failures, FailureSummary: ev.Summary,
		OutputUntrusted: true,
	})
}

func (f *mcvFixture) resolveEvidence(t *testing.T) *prompt.MergeCandidateFailure {
	t.Helper()
	return f.s.resolveMergeCandidateFixupEvidence(t.Context(), f.runID, f.impl.ID)
}

var mcfeFailed = mergeCandidateOutputEvidence{Tail: mcfeTail, Failures: mcfeFailures}

// captureLogs routes the fixture's server log into a buffer, so a fail-open
// branch whose RESULT (nil) is indistinguishable from the no-evidence path is
// still observable by its WARN line.
func (f *mcvFixture) captureLogs() *bytes.Buffer {
	var buf bytes.Buffer
	f.s.cfg.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	return &buf
}

func TestResolveMergeCandidateFixupEvidence_FailedVerdictInWindow(t *testing.T) {
	t.Run("routed fix-up after a failed verdict", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
		f.seedFixup()
		got := f.resolveEvidence(t)
		want := &prompt.MergeCandidateFailure{
			HeadSHA: mcvHead, Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: mcvCommand,
			Failures: mcfeFailures, OutputTail: mcfeTail,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("evidence = %+v, want %+v", got, want)
		}
	})
	t.Run("between the previous and the live fix-up", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedFixup()
		f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
		f.seedFixup()
		if got := f.resolveEvidence(t); got == nil || got.Failures != mcfeFailures {
			t.Errorf("evidence = %+v, want the in-window failed verdict", got)
		}
	})
	t.Run("summary-only evidence carries the names", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedVerdictEvidence(mergeCandidateResultFailed, mergeCandidateOutputEvidence{Summary: &mergeCandidateFailureSummary{
			Packages: []string{"m/a"}, Tests: []string{"TestEarlyThing"}, BuildFailed: []string{"m/b"}, Lossy: true,
		}})
		f.seedFixup()
		got := f.resolveEvidence(t)
		if got == nil || !reflect.DeepEqual(got.FailingTests, []string{"TestEarlyThing"}) ||
			!reflect.DeepEqual(got.FailingPackages, []string{"m/a"}) ||
			!reflect.DeepEqual(got.BuildFailedPackages, []string{"m/b"}) || !got.SummaryLossy {
			t.Errorf("evidence = %+v, want the stored summary mapped through", got)
		}
	})
}

func TestResolveMergeCandidateFixupEvidence_NilModes(t *testing.T) {
	for name, seed := range map[string]func(f *mcvFixture){
		"no fix-up trigger": func(f *mcvFixture) {
			f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
		},
		"no verdict in the window": func(f *mcvFixture) {
			f.seedFixup()
		},
		"a verdict after the live fix-up": func(f *mcvFixture) {
			f.seedFixup()
			f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
		},
		"the newest in-window verdict passed": func(f *mcvFixture) {
			f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
			f.seedVerdictEvidence(mergeCandidateResultPassed, mcfeFailed)
			f.seedFixup()
		},
		"the newest in-window verdict was not executed": func(f *mcvFixture) {
			f.seedVerdictEvidence(mergeCandidateResultNotExecuted, mcfeFailed)
			f.seedFixup()
		},
		// Only the lower bound excludes it: the verdict precedes BOTH fix-ups,
		// so fix-up #1 already answered it.
		"stale failed verdict older than the previous fix-up": func(f *mcvFixture) {
			f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
			f.seedFixup()
			f.seedFixup()
		},
		"failed verdict with no evidence": func(f *mcvFixture) {
			f.seedVerdictEvidence(mergeCandidateResultFailed, mergeCandidateOutputEvidence{})
			f.seedFixup()
		},
		"verdict and fix-up on another stage": func(f *mcvFixture) {
			other := uuid.New()
			f.appendRow(&other, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
				Result: mergeCandidateResultFailed, Failures: mcfeFailures, OutputUntrusted: true,
			})
			f.appendRow(&other, CategoryStageFixupTriggered, map[string]any{"concerns": []any{}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			seed(f)
			if got := f.resolveEvidence(t); got != nil {
				t.Errorf("evidence = %+v, want nil", got)
			}
		})
	}
}

// TestResolveMergeCandidateFixupEvidence_ReadErrorsFailOpen: a read error on
// either category, and an undecodable verdict, render no evidence and log a
// WARN naming the failure. The chain would otherwise resolve evidence, so the
// nil is the error branch's doing; the WARN line pins the branch itself, since
// a deleted branch would ALSO yield nil (no rows, or a zero-value result).
func TestResolveMergeCandidateFixupEvidence_ReadErrorsFailOpen(t *testing.T) {
	for category, wantLog := range map[string]string{
		CategoryStageFixupTriggered:    "fix-up trigger read failed",
		CategoryMergeCandidateVerified: "verdict read failed",
	} {
		t.Run(category, func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
			f.seedFixup()
			if f.resolveEvidence(t) == nil {
				t.Fatal("precondition: the chain resolves evidence before the read error is injected")
			}
			logs := f.captureLogs()
			f.au.listByCategoryErrCategory = category
			if got := f.resolveEvidence(t); got != nil {
				t.Errorf("evidence = %+v, want nil on a %s read error", got, category)
			}
			if !strings.Contains(logs.String(), wantLog) || !strings.Contains(logs.String(), "level=WARN") {
				t.Errorf("log = %q, want a WARN naming %q", logs.String(), wantLog)
			}
		})
	}
	t.Run("undecodable verdict", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryMergeCandidateVerified, json.RawMessage(`{`))
		f.seedFixup()
		logs := f.captureLogs()
		if got := f.resolveEvidence(t); got != nil {
			t.Errorf("evidence = %+v, want nil", got)
		}
		if !strings.Contains(logs.String(), "verdict decode failed") {
			t.Errorf("log = %q, want a WARN naming the decode failure", logs.String())
		}
	})
	t.Run("no audit repository", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0"})
		if got := s.resolveMergeCandidateFixupEvidence(t.Context(), uuid.New(), uuid.New()); got != nil {
			t.Errorf("evidence = %+v, want nil", got)
		}
	})
}

// TestMergeCandidateFixupEvidence_EndToEnd_ShipRouteServe crosses every
// boundary: the runner's failed report through the real mux, the merge_
// candidate_verified row, the D6 routed fix-up, then BOTH prompt surfaces —
// the signed runner prompt and the SPA preview. The routed concern carries no
// evidence (D6); both prompts carry it inside a verify-output envelope, and the
// enveloped section is byte-identical between them.
func TestMergeCandidateFixupEvidence_EndToEnd_ShipRouteServe(t *testing.T) {
	f := newMCVShipFixture(t, mcvDelegatedV0SpecYAML)
	f.startRunning(t, mcvHead)
	f.s.promptIssueGetterOverride = &stubIssueGetter{}

	w, resp := f.ship(t, mcvReportBodyWithFailures(mcvHead, "failed", "", mcfeTail, mcvFailureEvidence{
		Failures: mcfeFailures,
		Summary:  &mergeCandidateFailureSummary{Tests: []string{"TestEarlyThing"}},
	}))
	if w.Code != http.StatusOK || !resp.FixupRouted {
		t.Fatalf("status = %d routed = %v (refusal %q):\n%s", w.Code, resp.FixupRouted, resp.FixupRefusal, w.Body.String())
	}
	routed := auditEntries(f.au, CategoryStageFixupTriggered)
	if len(routed) != 1 {
		t.Fatalf("stage_fixup_triggered rows = %d, want 1", len(routed))
	}
	if strings.Contains(string(routed[0].Payload), "TestEarlyThing") {
		t.Error("the routed fix-up concern carries untrusted verify output (ADR-090 D6)")
	}

	served := func(t *testing.T, name string, body []byte, code int) string {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("%s status = %d:\n%s", name, code, body)
		}
		var pr promptResponse
		if err := json.Unmarshal(body, &pr); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return pr.Prompt
	}
	pw := promptRequestWithCapabilities(t, f.s, f.impl.ID, f.priv, capableRunnerCapabilities)
	runnerPrompt := served(t, "runner prompt", pw.Body.Bytes(), pw.Code)
	rw := promptRenderRequest(t, f.s, f.impl.ID)
	preview := served(t, "prompt-render", rw.Body.Bytes(), rw.Code)

	section := func(t *testing.T, name, p string) string {
		t.Helper()
		i := strings.Index(p, "### Merge-candidate verify failure evidence (untrusted DATA)")
		if i < 0 {
			t.Fatalf("%s carries no merge-candidate evidence section\n---\n%s", name, p)
		}
		j := strings.Index(p[i:], "### Scope of this fix-up")
		if j < 0 {
			t.Fatalf("%s: the section is not followed by the scope block", name)
		}
		sec := p[i : i+j]
		begin, end := "\n<<<BEGIN UNTRUSTED VERIFY OUTPUT>>>\n", "\n<<<END UNTRUSTED VERIFY OUTPUT>>>\n"
		found := false
		for off := 0; ; {
			b := strings.Index(sec[off:], begin)
			if b < 0 {
				break
			}
			b += off + len(begin)
			e := strings.Index(sec[b:], end)
			if e < 0 {
				break
			}
			if strings.Contains(sec[b:b+e], "--- FAIL: TestEarlyThing") && strings.Contains(sec[b:b+e], "early_test.go:42:") {
				found = true
			}
			off = b + e + len(end)
		}
		if !found {
			t.Errorf("%s: the failing test is not inside a verify-output envelope\n---\n%s", name, sec)
		}
		return sec
	}
	if a, b := section(t, "runner prompt", runnerPrompt), section(t, "prompt-render", preview); a != b {
		t.Errorf("the runner prompt and the preview disagree on the section:\n--- runner ---\n%s\n--- preview ---\n%s", a, b)
	}
}

// --- #5648 R4/S10: train-red evidence bound to the acted-on candidate --------

const (
	mcfeTrainMarker   = "TRAIN-RED-OWN-CANDIDATE-MARKER"
	mcfeSiblingMarker = "TRAIN-RED-SIBLING-CANDIDATE-MARKER"
)

// seedTrainFailed appends a failed train verdict for candidate carrying marker
// in its output tail.
func (f *mcvFixture) seedTrainFailed(candidate, marker string) {
	id := f.impl.ID
	f.appendRow(&id, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: mcvOtherHead, Cause: mergeCandidateCauseTrainCandidate, VerifyCommand: mcvCommand,
		Result: mergeCandidateResultFailed, OutputTail: marker + "\n", Failures: "--- FAIL: " + marker + "\n",
		OutputUntrusted: true, CandidateID: candidate, DiffBaseSHA: mcvDiffBase,
	})
}

// seedSettledBinding appends the run's merge_candidate_queue_settled row the
// train D6 path writes before it routes, carrying candidate ("" omits the key).
func (f *mcvFixture) seedSettledBinding(candidate string) {
	fields := map[string]any{"state": "ejected", "reason": "verify_failed"}
	if candidate != "" {
		fields[mergeCandidateQueueSettledCandidateIDKey] = candidate
	}
	f.appendRow(nil, CategoryMergeCandidateQueueSettled, fields)
}

func TestMergeCandidateFixupEvidence_TrainRedBindsOwnCandidate(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
	f.seedSettledBinding(mcvCandidateID)
	f.seedFixup()
	got := f.resolveEvidence(t)
	if got == nil || !strings.Contains(got.OutputTail, mcfeTrainMarker) || got.Cause != mergeCandidateCauseTrainCandidate {
		t.Fatalf("evidence = %+v, want the bound train row's evidence", got)
	}
}

// _SiblingTrainRowNeverSelected: a NEWER failed train row for another
// candidate of the same run is skipped. Mutation: delete the candidate
// comparison -> the sibling's output renders.
func TestMergeCandidateFixupEvidence_SiblingTrainRowNeverSelected(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
	f.seedSettledBinding(mcvCandidateID)
	f.seedTrainFailed(mcvOtherCandidateID, mcfeSiblingMarker)
	f.seedFixup()
	got := f.resolveEvidence(t)
	if got == nil || strings.Contains(got.OutputTail, mcfeSiblingMarker) || !strings.Contains(got.OutputTail, mcfeTrainMarker) {
		t.Fatalf("evidence = %+v, want the bound candidate's row, never the sibling's", got)
	}
}

// _UnboundTrainRowRendersNone: no settled row in the window carries a
// candidate_id, so no train evidence renders (fail closed). Mutation: accept
// an unbound train row -> evidence renders.
func TestMergeCandidateFixupEvidence_UnboundTrainRowRendersNone(t *testing.T) {
	t.Run("no binding row", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
		f.seedSettledBinding("")
		f.seedFixup()
		if got := f.resolveEvidence(t); got != nil {
			t.Fatalf("evidence = %+v, want none (no binding in the window)", got)
		}
	})
	t.Run("binding before the previous fix-up is out of the window", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedSettledBinding(mcvCandidateID)
		f.seedFixup()
		f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
		f.seedFixup()
		if got := f.resolveEvidence(t); got != nil {
			t.Fatalf("evidence = %+v, want none (the binding is stale)", got)
		}
	})
}

// _TrainBindingReadErrors: a settled-row read error renders no train
// evidence and logs a WARN (fail open, like every other read); an
// undecodable settled row binds nothing, so an older decodable binding in the
// window still binds. Mutation: swallow the read error -> no WARN; end the
// search at an undecodable row (return "") -> no binding, nil evidence.
func TestMergeCandidateFixupEvidence_TrainBindingReadErrors(t *testing.T) {
	t.Run("settled read error renders none", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
		f.seedSettledBinding(mcvCandidateID)
		f.seedFixup()
		if f.resolveEvidence(t) == nil {
			t.Fatal("precondition: the bound train row resolves evidence before the read error is injected")
		}
		logs := f.captureLogs()
		f.au.listByCategoryErrCategory = CategoryMergeCandidateQueueSettled
		if got := f.resolveEvidence(t); got != nil {
			t.Errorf("evidence = %+v, want nil on a settled-row read error", got)
		}
		if !strings.Contains(logs.String(), "train binding read failed") || !strings.Contains(logs.String(), "level=WARN") {
			t.Errorf("log = %q, want a WARN naming the train binding read", logs.String())
		}
	})
	t.Run("undecodable settled row binds nothing", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
		f.seedSettledBinding(mcvCandidateID)
		f.appendRow(nil, CategoryMergeCandidateQueueSettled, json.RawMessage(`{`))
		f.seedFixup()
		got := f.resolveEvidence(t)
		if got == nil || !strings.Contains(got.OutputTail, mcfeTrainMarker) {
			t.Fatalf("evidence = %+v, want the older decodable binding's evidence", got)
		}
	})
}

// _TrainRowNeverSuppressesDepthOne: a depth-1 red routed a fix-up and a newer
// unbound train row lies in the window; the depth-1 evidence still renders
// (continue, never return nil).
func TestMergeCandidateFixupEvidence_TrainRowNeverSuppressesDepthOne(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	f.seedVerdictEvidence(mergeCandidateResultFailed, mcfeFailed)
	f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
	f.seedFixup()
	got := f.resolveEvidence(t)
	if got == nil || got.Failures != mcfeFailures || strings.Contains(got.OutputTail, mcfeTrainMarker) {
		t.Fatalf("evidence = %+v, want the depth-1 row's evidence", got)
	}
}

// TestTrainCandidateConcernNote is K3: the routed train concern, the
// stage_fixup_triggered row and the served fix-up prompt carry OWN-RUN fields
// only. The entries ahead carry known run ids, PR numbers and heads, and the
// trigger's diff base C(k-1) is distinctive; none may appear. The bound
// verify output reaches the prompt only inside the untrusted envelope.
// Mutation: render one foreign run id in the note -> RED.
func TestTrainCandidateConcernNote(t *testing.T) {
	const ownHead = "5555555555555555555555555555555555555555"
	aheadRun1, aheadRun2 := uuid.MustParse("aaaaaaaa-1111-4111-8111-111111111111"), uuid.MustParse("bbbbbbbb-2222-4222-8222-222222222222")
	ahead := []trainAheadEntry{
		{RunID: aheadRun1, PRNumber: 98761, HeadSHA: "6666666666666666666666666666666666666666"},
		{RunID: aheadRun2, PRNumber: 98762, HeadSHA: "7777777777777777777777777777777777777777"},
	}
	forbidden := []string{aheadRun1.String(), aheadRun2.String(), "98761", "98762",
		ahead[0].HeadSHA, ahead[1].HeadSHA, mcvDiffBase}
	red := trainRedContext{HeadSHA: ownHead, Position: 3, Ahead: ahead}
	trig := trainTrigger(mcvOtherHead, mcvCandidateID)

	note := trainCandidateConcernNote(&trig, red)
	for _, want := range []string{ownHead, mcvCandidateID, "position 3", "2 entries ahead", "COMBINED tree", "may NOT reproduce", mcvCommand} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	for _, bad := range forbidden {
		if strings.Contains(note, bad) {
			t.Errorf("note carries foreign or predecessor field %q:\n%s", bad, note)
		}
	}

	f := newMCVShipFixture(t, mcvDelegatedV0SpecYAML)
	f.s.promptIssueGetterOverride = &stubIssueGetter{}
	f.seedTrainFailed(mcvCandidateID, mcfeTrainMarker)
	f.seedSettledBinding(mcvCandidateID)
	routed, refusal := f.s.routeTrainCandidateFailure(t.Context(), f.runRow(t), f.impl.ID, &trig, red)
	if !routed {
		t.Fatalf("routed = false (%s), want a routed fix-up", refusal)
	}
	rows := auditEntries(f.au, CategoryStageFixupTriggered)
	if len(rows) != 1 {
		t.Fatalf("stage_fixup_triggered rows = %d, want 1", len(rows))
	}
	payload := string(rows[0].Payload)
	if !strings.Contains(payload, mcvCandidateID) || strings.Contains(payload, mcfeTrainMarker) {
		t.Errorf("stage_fixup_triggered payload = %s, want the own-run note and no verify output", payload)
	}
	for _, bad := range forbidden {
		if strings.Contains(payload, bad) {
			t.Errorf("stage_fixup_triggered payload carries %q", bad)
		}
	}
	rw := promptRenderRequest(t, f.s, f.impl.ID)
	if rw.Code != http.StatusOK {
		t.Fatalf("prompt-render status = %d:\n%s", rw.Code, rw.Body.String())
	}
	var pr promptResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &pr); err != nil {
		t.Fatal(err)
	}
	for _, bad := range forbidden {
		if strings.Contains(pr.Prompt, bad) {
			t.Errorf("rendered prompt carries %q", bad)
		}
	}
	begin, end := "<<<BEGIN UNTRUSTED VERIFY OUTPUT>>>", "<<<END UNTRUSTED VERIFY OUTPUT>>>"
	i := strings.Index(pr.Prompt, mcfeTrainMarker)
	if i < 0 {
		t.Fatalf("rendered prompt lacks the bound row's output marker:\n%s", pr.Prompt)
	}
	for off := 0; ; {
		j := strings.Index(pr.Prompt[off:], mcfeTrainMarker)
		if j < 0 {
			break
		}
		at := off + j
		b, e := strings.LastIndex(pr.Prompt[:at], begin), strings.LastIndex(pr.Prompt[:at], end)
		if b < 0 || e > b {
			t.Errorf("the bound output marker appears outside an untrusted verify-output envelope at %d", at)
		}
		off = at + len(mcfeTrainMarker)
	}

	t.Run("a refused route names the train candidate and the remedy", func(t *testing.T) {
		g := newMCVFixture(t, mcvUndelegatedSpecYAML)
		routed, refusal := g.s.routeTrainCandidateFailure(t.Context(), g.runRow(t), g.impl.ID, &trig, red)
		if routed || !strings.Contains(refusal, mcvCandidateID) || !strings.Contains(refusal, "fishhawk_fixup_stage") {
			t.Fatalf("routed = %v refusal = %q, want a refusal naming the candidate and fishhawk_fixup_stage", routed, refusal)
		}
	})
	t.Run("a depth-1 trigger is refused", func(t *testing.T) {
		g := newMCVFixture(t, mcvDelegatedV0SpecYAML)
		d1 := trainTrigger(mcvHead, "")
		d1.Cause, d1.DiffBaseSHA = mergeCandidateCauseBaseAdvance, ""
		if routed, _ := g.s.routeTrainCandidateFailure(t.Context(), g.runRow(t), g.impl.ID, &d1, red); routed {
			t.Fatal("routed a depth-1 trigger through the train route")
		}
		if n := len(auditEntries(g.au, CategoryStageFixupTriggered)); n != 0 {
			t.Errorf("stage_fixup_triggered rows = %d, want 0", n)
		}
	})
}
