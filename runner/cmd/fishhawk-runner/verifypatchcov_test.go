package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// #5825: the nonce-bound patch-coverage attest, runner side.

const (
	// patchCovGoldenNonce is the nonce the shared golden carries.
	patchCovGoldenNonce = "0123456789abcdef0123456789abcdef"
	// patchCovForeignNonce is a well-formed 32-hex nonce the runner never
	// injected.
	patchCovForeignNonce = "fedcba9876543210fedcba9876543210"
)

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func patchCovLine(nonce, outcome, reason string) string {
	return fmt.Sprintf("%s %s outcome=%s reason=%s\n", verifyPatchCovAttestPrefix, nonce, outcome, reason)
}

// TestParsePatchCovAttest_SharedGolden is the runner half of the shell ->
// runner seam: scripts/test-patch-coverage (p1) asserts the REAL cmd_verify
// prints these bytes; this parses the same file.
func TestParsePatchCovAttest_SharedGolden(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "verify_patchcov_attest.txt"))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := parsePatchCovAttest("ok  \texample.com/x\t0.01s\n"+string(b), patchCovGoldenNonce)
	if !ok || got != (patchCoverageAttestation{Outcome: "passed", Reason: "gate_passed"}) {
		t.Fatalf("golden parsed to %+v ok=%t, want passed/gate_passed", got, ok)
	}
}

func TestParsePatchCovAttest(t *testing.T) {
	n := patchCovGoldenNonce
	pass := patchCovLine(n, "passed", "gate_passed")
	for _, tc := range []struct {
		name  string
		out   string
		nonce string
		want  patchCoverageAttestation
		ok    bool
	}{
		{"passed", "noise\n" + pass + "tail\n", n, patchCoverageAttestation{"passed", "gate_passed"}, true},
		{"not_applicable", patchCovLine(n, "not_applicable", "no_changed_go_packages"), n, patchCoverageAttestation{"not_applicable", "no_changed_go_packages"}, true},
		{"skipped", patchCovLine(n, "skipped", "below_min_statements"), n, patchCoverageAttestation{"skipped", "below_min_statements"}, true},
		{"failed", patchCovLine(n, "failed", "gate_failed"), n, patchCoverageAttestation{"failed", "gate_failed"}, true},
		{"crlf", strings.TrimSuffix(pass, "\n") + "\r\n", n, patchCoverageAttestation{"passed", "gate_passed"}, true},
		{"64-char reason", patchCovLine(n, "passed", strings.Repeat("a", 64)), n, patchCoverageAttestation{"passed", strings.Repeat("a", 64)}, true},
		// A foreign-nonce line beside the right one is ignored.
		{"foreign ignored beside right", patchCovLine(patchCovForeignNonce, "failed", "gate_failed") + pass, n, patchCoverageAttestation{"passed", "gate_passed"}, true},
		// Only a foreign nonce: not ok (control (e)).
		{"foreign only", patchCovLine(patchCovForeignNonce, "passed", "gate_passed"), n, patchCoverageAttestation{}, false},
		// Duplicate right-nonce lines (control (f)).
		{"duplicate", pass + patchCovLine(n, "failed", "gate_failed"), n, patchCoverageAttestation{}, false},
		{"duplicate identical", pass + pass, n, patchCoverageAttestation{}, false},
		{"missing", "ok\n", n, patchCoverageAttestation{}, false},
		{"empty nonce", patchCovLine("", "passed", "gate_passed"), "", patchCoverageAttestation{}, false},
		{"unknown outcome", patchCovLine(n, "pass", "gate_passed"), n, patchCoverageAttestation{}, false},
		{"missing reason", fmt.Sprintf("%s %s outcome=passed\n", verifyPatchCovAttestPrefix, n), n, patchCoverageAttestation{}, false},
		{"empty reason", patchCovLine(n, "passed", ""), n, patchCoverageAttestation{}, false},
		{"bad charset reason", patchCovLine(n, "passed", "Gate-Passed"), n, patchCoverageAttestation{}, false},
		{"65-char reason", patchCovLine(n, "passed", strings.Repeat("a", 65)), n, patchCoverageAttestation{}, false},
		{"swapped fields", fmt.Sprintf("%s %s reason=gate_passed outcome=passed\n", verifyPatchCovAttestPrefix, n), n, patchCoverageAttestation{}, false},
		{"extra field", fmt.Sprintf("%s %s outcome=passed reason=gate_passed x=y\n", verifyPatchCovAttestPrefix, n), n, patchCoverageAttestation{}, false},
		// A malformed right-nonce line beside a good one poisons the parse.
		{"malformed beside good", pass + patchCovLine(n, "bogus", "x"), n, patchCoverageAttestation{}, false},
		// The absorb attest's prefix is not this attest.
		{"absorb prefix", absorbAttestLine(n, "pass", "modb:tests", "moda/a"), n, patchCoverageAttestation{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parsePatchCovAttest(tc.out, tc.nonce)
			if ok != tc.ok || got != tc.want {
				t.Errorf("parsePatchCovAttest = %+v ok=%t, want %+v ok=%t", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestPatchCoverageFromVerify(t *testing.T) {
	n := patchCovGoldenNonce
	valid := patchCovLine(n, "passed", "gate_passed")
	for _, tc := range []struct {
		name     string
		form     string
		nonce    string
		out      string
		absorbed bool
		want     patchCoverageAttestation
	}{
		{"full attested", verifyFormFull, n, valid, false, patchCoverageAttestation{"passed", "gate_passed"}},
		// A VALID right-nonce line isolates the form arm (control (g)).
		{"scoped form", verifyFormScoped, n, valid, false, skippedPatchCoverage(patchCovReasonScopedForm)},
		// A VALID right-nonce line isolates the absorbed arm (control (h)).
		{"absorbed", verifyFormFull, n, valid, true, skippedPatchCoverage(patchCovReasonAbsorbed)},
		{"no nonce", verifyFormFull, "", patchCovLine("", "passed", "gate_passed"), false, skippedPatchCoverage(patchCovReasonNoNonce)},
		{"foreign nonce", verifyFormFull, n, patchCovLine(patchCovForeignNonce, "passed", "gate_passed"), false, skippedPatchCoverage(patchCovReasonAttestUnparsable)},
		{"missing", verifyFormFull, n, "ok\n", false, skippedPatchCoverage(patchCovReasonAttestUnparsable)},
		{"duplicate", verifyFormFull, n, valid + valid, false, skippedPatchCoverage(patchCovReasonAttestUnparsable)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := patchCoverageFromVerify(tc.form, tc.nonce, tc.out, tc.absorbed); got != tc.want {
				t.Errorf("patchCoverageFromVerify = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPatchCoverageAttestation_WireOutcome(t *testing.T) {
	if got := (patchCoverageAttestation{}).wireOutcome(); got != "skipped" {
		t.Errorf("zero value wireOutcome = %q, want skipped", got)
	}
	if got := (patchCoverageAttestation{Outcome: "passed"}).wireOutcome(); got != "passed" {
		t.Errorf("passed wireOutcome = %q", got)
	}
}

// ---------------------------------------------------------------------------
// Loop level, through the REAL runVerifyFixLoop (absorb fixture: `@NONCE@` is
// the FISHHAWK_VERIFY_ABSORB_NONCE each call actually saw).
// ---------------------------------------------------------------------------

func assertRecorded(t *testing.T, cfg config, log string, want patchCoverageAttestation) {
	t.Helper()
	if cfg.verifiedPatchCoverage != want {
		t.Errorf("verifiedPatchCoverage = %+v, want %+v\n%s", cfg.verifiedPatchCoverage, want, log)
	}
	line := fmt.Sprintf(`"event":"verify_patch_coverage_recorded","run_id":%q,"stage_id":%q,"outcome":%q,"reason":%q`,
		cfg.runID, cfg.stageID, want.wireOutcome(), want.Reason)
	if !strings.Contains(log, line) {
		t.Errorf("missing log %s\n%s", line, log)
	}
}

func TestRunVerifyFixLoop_PatchCov_C2PassRecordsAttest(t *testing.T) {
	f := newAbsorbFixture(t, 1,
		absorbStep{pkgs: "moda/a", out: absorbPassOut},
		absorbStep{out: absorbPassOut + patchCovLine("@NONCE@", "passed", "gate_passed")},
	)
	res, _, log := f.run(t, cappedInvoker(t, 0, nil))
	calls := f.assertCalls(t)
	if !res.OK {
		t.Fatalf("want pass\n%s", log)
	}
	if len(calls) == 2 && (calls[0].nonce != "" || !hex32.MatchString(calls[1].nonce)) {
		t.Errorf("nonces = %q / %q, want none on the scoped pre-pass and 32 hex on (c2)", calls[0].nonce, calls[1].nonce)
	}
	assertRecorded(t, f.cfg, log, patchCoverageAttestation{"passed", "gate_passed"})
}

func TestRunVerifyFixLoop_PatchCov_DirectFullFormRecordsAttest(t *testing.T) {
	f := newAbsorbFixture(t, 1,
		absorbStep{out: absorbPassOut + patchCovLine("@NONCE@", "failed", "gate_failed")},
	)
	f.cfg.scopedPrepass = scopedPrepassAuto // #5693: the first iteration runs the full form directly
	_, _, log := f.run(t, cappedInvoker(t, 0, nil))
	f.assertCalls(t)
	assertRecorded(t, f.cfg, log, patchCoverageAttestation{"failed", "gate_failed"})
}

func TestRunVerifyFixLoop_PatchCov_ForeignNonceSkipped(t *testing.T) {
	f := newAbsorbFixture(t, 1,
		absorbStep{pkgs: "moda/a", out: absorbPassOut},
		absorbStep{out: patchCovLine(patchCovForeignNonce, "passed", "gate_passed")},
	)
	_, _, log := f.run(t, cappedInvoker(t, 0, nil))
	f.assertCalls(t)
	assertRecorded(t, f.cfg, log, skippedPatchCoverage(patchCovReasonAttestUnparsable))
}

// A non-Go change (EMPTY package set) now gets a fresh nonce on its one full
// verify (control (k)): with none injected `@NONCE@` renders empty, the parse
// fails and the outcome is skipped instead of not_applicable.
func TestRunVerifyFixLoop_PatchCov_EmptyPackageSetGetsNonce(t *testing.T) {
	f := newAbsorbFixture(t, 1,
		absorbStep{out: patchCovLine("@NONCE@", "not_applicable", "no_changed_go_packages")},
	)
	mustWrite(t, filepath.Join(f.repo, "moda", "NOTES.md"), "non-Go change\n")
	f.cfg.scopeFiles = []upload.ScopeFile{{Path: "moda/NOTES.md", Operation: "create"}}
	res, _, log := f.run(t, cappedInvoker(t, 0, nil))
	calls := f.assertCalls(t)
	if !res.OK {
		t.Fatalf("want pass\n%s", log)
	}
	if len(calls) == 1 && !hex32.MatchString(calls[0].nonce) {
		t.Errorf("empty-set full form nonce = %q, want 32 hex", calls[0].nonce)
	}
	assertRecorded(t, f.cfg, log, patchCoverageAttestation{"not_applicable", "no_changed_go_packages"})
}

func TestRunVerifyFixLoop_PatchCov_AbsorbedPassSkipped(t *testing.T) {
	f := newAbsorbFixture(t, 1,
		absorbStep{pkgs: "moda/a", out: absorbInsideFail, rc: 1},
		absorbStep{pkgs: "moda/a", out: absorbPassOut},
		absorbOutsideStep(goodAbsorbAttest()+patchCovLine("@NONCE@", "passed", "gate_passed")),
		absorbStep{pkgs: "modb/b", out: "ok  \texample.com/modb/b\t0.02s\n" + patchCovLine("@NONCE@", "passed", "gate_passed")},
	)
	inv := cappedInvoker(t, 2, editModaA(f.repo))
	res, _, log := f.run(t, inv)
	f.assertCalls(t)
	if !res.OK {
		t.Fatalf("want an absorbed pass\n%s", log)
	}
	assertRecorded(t, f.cfg, log, skippedPatchCoverage(patchCovReasonAbsorbed))
}

func TestRunVerifyFixLoop_PatchCov_NothingStagedSkipped(t *testing.T) {
	f := newAbsorbFixture(t, 1)
	mustWrite(t, filepath.Join(f.repo, "moda", "a", "a.go"), "package a\n") // revert: nothing to stage
	res, _, log := f.run(t, cappedInvoker(t, 0, nil))
	if !res.OK {
		t.Fatalf("want the no-op pass\n%s", log)
	}
	assertRecorded(t, f.cfg, log, skippedPatchCoverage(patchCovReasonNoVerifyRun))
}

// A failed loop records nothing: the zero value ships skipped.
func TestRunVerifyFixLoop_PatchCov_FailedLoopRecordsNothing(t *testing.T) {
	f := newAbsorbFixture(t, 0,
		absorbStep{pkgs: "moda/a", out: absorbInsideFail + patchCovLine("@NONCE@", "passed", "gate_passed"), rc: 1},
	)
	f.cfg.verifiedPatchCoverage = patchCoverageAttestation{"passed", "stale"}
	res, _, log := f.run(t, cappedInvoker(t, 0, nil))
	if res.OK {
		t.Fatalf("want a failure\n%s", log)
	}
	if f.cfg.verifiedPatchCoverage != (patchCoverageAttestation{}) {
		t.Errorf("verifiedPatchCoverage = %+v, want the zero value", f.cfg.verifiedPatchCoverage)
	}
}

// ---------------------------------------------------------------------------
// Single-shot gate.
// ---------------------------------------------------------------------------

// singleShotScript writes a verify script that records each call's nonce and,
// on call 1, exits 75 (gateTempFail: re-run in place) with a failed attest. On
// call 2 it passes and prints its attest under the nonce named by mode: "own"
// (call 2's nonce) or "first" (call 1's nonce).
func singleShotScript(t *testing.T, mode string) (cmd, dir string) {
	t.Helper()
	dir = t.TempDir()
	nonceExpr := `"$FISHHAWK_VERIFY_ABSORB_NONCE"`
	if mode == "first" {
		nonceExpr = `"$(head -n1 "$d/nonces")"`
	}
	script := filepath.Join(dir, "verify.sh")
	mustWrite(t, script, fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d/count" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$d/count"
echo "[$FISHHAWK_VERIFY_ABSORB_NONCE]" | tr -d '[]' >> "$d/nonces"
if [ "$n" = 1 ]; then
  printf '%%s %%s outcome=failed reason=gate_failed\n' %s "$FISHHAWK_VERIFY_ABSORB_NONCE"
  exit 75
fi
printf '%%s %%s outcome=passed reason=gate_passed\n' %s %s
`, dir, verifyPatchCovAttestPrefix, verifyPatchCovAttestPrefix, nonceExpr))
	return "sh " + script, dir
}

func readNonces(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "nonces"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// Condition 5: a re-run-then-pass records the DECIDING run's attest, and each
// execution carries its own fresh nonce.
func TestRunVerifyGateCommittedAttested_RerunThenPassUsesDecidingRun(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	cmd, dir := singleShotScript(t, "own")
	_, tree, pc, err := runVerifyGateCommittedAttested(context.Background(), verifiedTreeCfg(repo, cmd), io.Discard)
	if err != nil || tree == "" {
		t.Fatalf("gate: tree=%q err=%v", tree, err)
	}
	nonces := readNonces(t, dir)
	if len(nonces) != 2 || !hex32.MatchString(nonces[0]) || !hex32.MatchString(nonces[1]) || nonces[0] == nonces[1] {
		t.Errorf("per-execution nonces = %q, want two distinct 32-hex values", nonces)
	}
	if pc != (patchCoverageAttestation{"passed", "gate_passed"}) {
		t.Errorf("attestation = %+v, want the deciding run's passed/gate_passed", pc)
	}
}

// The deciding run printing the FIRST execution's nonce is a foreign line:
// one shared nonce across executions would accept it.
func TestRunVerifyGateCommittedAttested_EarlierRunNonceIsForeign(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	cmd, _ := singleShotScript(t, "first")
	_, _, pc, err := runVerifyGateCommittedAttested(context.Background(), verifiedTreeCfg(repo, cmd), io.Discard)
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	if pc != skippedPatchCoverage(patchCovReasonAttestUnparsable) {
		t.Errorf("attestation = %+v, want skipped/attest_unparseable", pc)
	}
}

func TestRunVerifyGateCommittedAttested_FailureRecordsNothing(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	cmd := `printf '%s %s outcome=passed reason=gate_passed\n' fishhawk-verify-patchcov-attest "$FISHHAWK_VERIFY_ABSORB_NONCE"; exit 1`
	_, _, pc, err := runVerifyGateCommittedAttested(context.Background(), verifiedTreeCfg(repo, cmd), io.Discard)
	if err == nil {
		t.Fatal("want a red gate")
	}
	if pc != (patchCoverageAttestation{}) {
		t.Errorf("attestation = %+v, want the zero value on a failure", pc)
	}
}

// The plain wrapper (the fix-up apply gate among its callers) injects no nonce.
func TestRunVerifyGateCommitted_PlainWrapperInjectsNoNonce(t *testing.T) {
	repo, _, _ := verifiedTreeRepo(t)
	dir := t.TempDir()
	cmd := fmt.Sprintf(`echo "[$FISHHAWK_VERIFY_ABSORB_NONCE]" > %q`, filepath.Join(dir, "nonce"))
	if _, _, err := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, cmd), io.Discard); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "nonce"))
	if strings.TrimSpace(string(b)) != "[]" {
		t.Errorf("plain gate saw nonce %q, want none", b)
	}
}

// ---------------------------------------------------------------------------
// Ship wiring.
// ---------------------------------------------------------------------------

func artifactPatchCoverage(t *testing.T, body []byte) (string, bool) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("artifact body: %v\n%s", err, body)
	}
	v, ok := m["patch_coverage_outcome"]
	if !ok {
		return "", false
	}
	s, _ := v.(string)
	return s, true
}

func goldenPatchCoverageOutcome(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "patch_coverage_pr_artifact.json"))
	if err != nil {
		t.Fatal(err)
	}
	v, ok := artifactPatchCoverage(t, b)
	if !ok {
		t.Fatal("golden carries no patch_coverage_outcome")
	}
	return v
}

func shipPatchCovArtifact(t *testing.T, supports bool, pc patchCoverageAttestation, moveBase bool) (*fakeUploader, string) {
	t.Helper()
	repo, bare, _ := verifiedTreeRepo(t)
	withFakePROpenerOnly(t)
	fu := newFakeUploader(t)
	issued, err := fu.IssueKey(context.Background(), verifiedTreeRunID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, verifiedTree, gerr := runVerifyGateCommitted(context.Background(), verifiedTreeCfg(repo, "true"), io.Discard)
	if gerr != nil || verifiedTree == "" {
		t.Fatalf("gate: tree=%q err=%v", verifiedTree, gerr)
	}
	if moveBase {
		moveBareMain(t, bare)
	}
	cfg := verifiedTreeCfg(repo, "true")
	cfg.backendSupportsPatchCoverage = supports
	cfg.verifiedPatchCoverage = pc
	var logSink strings.Builder
	if err := openPRAndShipArtifact(context.Background(), cfg, &logSink, fu, issued, "", false, false, nil, false, verifiedTree, "", nil, nil, nil, nil); err != nil {
		t.Fatalf("openPRAndShipArtifact: %v\n%s", err, logSink.String())
	}
	if fu.gotPRArgs == nil {
		t.Fatal("ShipPullRequest not called")
	}
	return fu, logSink.String()
}

// The runner half of the runner -> backend seam: the shipped value equals the
// shared golden's, which the backend POSTs through its real handler.
func TestOpenPRAndShipArtifact_PatchCoverage_MatchesGolden(t *testing.T) {
	fu, _ := shipPatchCovArtifact(t, true, patchCoverageAttestation{"passed", "gate_passed"}, false)
	got, ok := artifactPatchCoverage(t, fu.gotPRArgs.Body)
	if want := goldenPatchCoverageOutcome(t); !ok || got != want {
		t.Errorf("patch_coverage_outcome = %q (present=%t), want the golden's %q", got, ok, want)
	}
}

// Control (i): without the capability the key is absent.
func TestOpenPRAndShipArtifact_PatchCoverage_AbsentWithoutCapability(t *testing.T) {
	fu, _ := shipPatchCovArtifact(t, false, patchCoverageAttestation{"passed", "gate_passed"}, false)
	if got, ok := artifactPatchCoverage(t, fu.gotPRArgs.Body); ok {
		t.Errorf("patch_coverage_outcome = %q present without the capability", got)
	}
}

func TestOpenPRAndShipArtifact_PatchCoverage_ZeroValueShipsSkipped(t *testing.T) {
	fu, _ := shipPatchCovArtifact(t, true, patchCoverageAttestation{}, false)
	if got, ok := artifactPatchCoverage(t, fu.gotPRArgs.Body); !ok || got != "skipped" {
		t.Errorf("patch_coverage_outcome = %q (present=%t), want skipped", got, ok)
	}
}

// Control (j): the #969 strict re-verify rebind pushes a tree the attest did
// not cover, so a preset passed ships skipped.
func TestOpenPRAndShipArtifact_PatchCoverage_ReverifyRebindShipsSkipped(t *testing.T) {
	fu, log := shipPatchCovArtifact(t, true, patchCoverageAttestation{"passed", "gate_passed"}, true)
	if !strings.Contains(log, `"event":"pushed_tree_reverified"`) {
		t.Fatalf("premise: the #969 rebind did not run\n%s", log)
	}
	if got, ok := artifactPatchCoverage(t, fu.gotPRArgs.Body); !ok || got != "skipped" {
		t.Errorf("patch_coverage_outcome = %q (present=%t), want skipped after the rebind", got, ok)
	}
}

// Condition 4: the held-commit PR open records skipped behind the capability;
// without it the golden test (TestOpenHeldCommitPR_ArtifactBodyMatchesWireGolden)
// keeps the bytes identical, which this also re-checks.
func TestOpenHeldCommitPR_PatchCoverage(t *testing.T) {
	for _, supports := range []bool{true, false} {
		t.Run(fmt.Sprintf("capability=%t", supports), func(t *testing.T) {
			withFakePROpenerOnly(t)
			fu := newFakeUploader(t)
			issued, err := fu.IssueKey(context.Background(), verifiedTreeRunID, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			keyed := withPRDescriptionPath(t, verifiedTreeRunID, verifiedTreeStageID)
			cfg := config{
				runID:                        verifiedTreeRunID,
				stageID:                      verifiedTreeStageID,
				githubRepo:                   "test-owner/test-repo",
				baseBranch:                   "main",
				backendURL:                   "https://api.fishhawk.test",
				backendSupportsPatchCoverage: supports,
				verifiedPatchCoverage:        patchCoverageAttestation{"passed", "gate_passed"},
			}
			var logSink strings.Builder
			if code := openHeldCommitPR(context.Background(), cfg,
				wireGoldenHeldCommitHeadSHA, wireGoldenHeldCommitBranch, wireGoldenHeldCommitBaseSHA, "", "", "", "",
				&logSink, fu, issued); code != exitOK {
				t.Fatalf("openHeldCommitPR exit = %d\n%s", code, logSink.String())
			}
			got, ok := artifactPatchCoverage(t, fu.gotPRArgs.Body)
			if supports && (!ok || got != "skipped") {
				t.Errorf("patch_coverage_outcome = %q (present=%t), want skipped", got, ok)
			}
			if !supports {
				if ok {
					t.Errorf("patch_coverage_outcome = %q present without the capability", got)
				}
				want, rerr := os.ReadFile(wireGoldenHeldCommitPath(t))
				if rerr != nil {
					t.Fatal(rerr)
				}
				if produced := substituteWireHandoffPath(t, fu.gotPRArgs.Body, keyed); string(produced) != string(want) {
					t.Errorf("capability-off held artifact drifted from the golden:\n%s\n%s", produced, want)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Condition 6: run() end to end. A prompt carrying
// supports_patch_coverage_outcome drives the verify gate on the fix-loop arm
// and the max_iterations=0 single-shot arm; the verify prints the attest under
// the nonce it saw, and the shipped report carries the outcome. Dropping the
// cfg.backendSupportsPatchCoverage or cfg.verifiedPatchCoverage assignment
// turns these RED.
// ---------------------------------------------------------------------------

const patchCovE2EVerifyCmd = `printf '%s %s outcome=passed reason=gate_passed\n' fishhawk-verify-patchcov-attest "$FISHHAWK_VERIFY_ABSORB_NONCE"`

func runPatchCovE2E(t *testing.T, maxIter int, supports, fixup bool) (*fakeUploader, string) {
	t.Helper()
	repo := verifyFixBaseRepo(t)
	mustWrite(t, filepath.Join(repo, "mod", "reg.go"), regGetFixed)
	withFakeInvoker(t, &fakeInvoker{
		mirrorWorkingTreeFrom: repo,
		canned:                agent.Result{OK: true, Events: []agent.Event{{Kind: "invocation_start"}}},
	})
	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	fu := newFakeUploader(t)
	fu.promptResp = &upload.FetchedPrompt{
		StageID:                      verifyFixStageID,
		StageType:                    "implement",
		Prompt:                       "implement",
		PromptHash:                   "h",
		VerifyCommand:                patchCovE2EVerifyCmd,
		VerifyMaxIterations:          maxIter,
		ScopeFiles:                   []upload.ScopeFile{{Path: "mod/reg.go", Operation: "create"}},
		SupportsPatchCoverageOutcome: supports,
	}
	if fixup {
		fu.promptResp.Fixup = true
		fu.promptResp.FixupBranch = "fishhawk/run-11111111/stage-22222222"
	}
	withFakeUploader(t, fu)
	withFakeGitOps(t, &fakePusher{}, &fakePROpener{})
	var stderr strings.Builder
	if got := run(verifyFixRunArgs(repo, filepath.Join(t.TempDir(), "trace.jsonl.gz")), &stderr); got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if fu.gotPRArgs == nil {
		t.Fatalf("ShipPullRequest not called\n%s", stderr.String())
	}
	return fu, stderr.String()
}

func TestRun_PatchCoverage_E2E(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxIter  int
		supports bool
		want     string // "" = key absent
	}{
		{"fix loop", 1, true, "passed"},
		{"single shot", 0, true, "passed"},
		{"fix loop without capability", 1, false, ""},
		{"single shot without capability", 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fu, log := runPatchCovE2E(t, tc.maxIter, tc.supports, false)
			got, ok := artifactPatchCoverage(t, fu.gotPRArgs.Body)
			if tc.want == "" {
				if ok {
					t.Errorf("patch_coverage_outcome = %q present without the capability", got)
				}
				return
			}
			if !ok || got != tc.want {
				t.Errorf("patch_coverage_outcome = %q (present=%t), want %q\n%s", got, ok, tc.want, log)
			}
		})
	}
}

// The fixup_pushed report carries the outcome only with the capability.
func TestRun_PatchCoverage_FixupReport(t *testing.T) {
	for _, tc := range []struct {
		supports bool
		want     string
	}{{true, "passed"}, {false, ""}} {
		t.Run(fmt.Sprintf("capability=%t", tc.supports), func(t *testing.T) {
			fu, log := runPatchCovE2E(t, 1, tc.supports, true)
			if fu.gotPRArgs.Outcome != "fixup_pushed" {
				t.Fatalf("outcome = %q, want fixup_pushed\n%s", fu.gotPRArgs.Outcome, log)
			}
			if fu.gotPRArgs.PatchCoverageOutcome != tc.want {
				t.Errorf("PatchCoverageOutcome = %q, want %q\n%s", fu.gotPRArgs.PatchCoverageOutcome, tc.want, log)
			}
		})
	}
}
