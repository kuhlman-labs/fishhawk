package main

import (
	"fmt"
	"io"
	"strings"
)

// Nonce-bound patch-coverage attest (#5825, ADR-157 D2(b)).
//
// `scripts/test verify` prints exactly ONE
//
//	fishhawk-verify-patchcov-attest <nonce> outcome=<o> reason=<r>
//
// line whenever the runner supplied a valid FISHHAWK_VERIFY_ABSORB_NONCE (the
// SAME per-invocation nonce as the #4229 absorb attest; contract:
// scripts/README.md § "Patch-coverage attest (#5825)"), except on an abort
// that had to stop a live narrow lane, which prints none and exits non-zero.
// The verify output is UNTRUSTED, so the runner trusts only the line carrying
// the nonce IT injected into the deciding verify, and every other shape falls
// back to `skipped`: fail closed, never a pass the gate did not attest. The
// selected outcome rides the success PR artifact, the fixup_pushed report and
// the merge-candidate report as patch_coverage_outcome, and only to a backend
// that advertised supports_patch_coverage_outcome. The reason stays in the runner
// log (verify_patch_coverage_recorded); it is not shipped.

const (
	// verifyPatchCovAttestPrefix leads scripts/test's patch-coverage attest
	// line. The shared golden testdata/wire/verify_patchcov_attest.txt pins it
	// from both sides.
	verifyPatchCovAttestPrefix = "fishhawk-verify-patchcov-attest"

	// verifyPatchCoverageRecordedEvent is the runner log line naming the
	// recorded outcome and its reason.
	verifyPatchCoverageRecordedEvent = "verify_patch_coverage_recorded"
)

// The closed outcome set. It matches the backend's normalization set
// (backend/internal/server/pullrequest.go), which maps any other value to
// skipped.
const (
	patchCoverageOutcomePassed        = "passed"
	patchCoverageOutcomeNotApplicable = "not_applicable"
	patchCoverageOutcomeSkipped       = "skipped"
	patchCoverageOutcomeFailed        = "failed"
)

// Runner-side fallback reasons. Each records outcome=skipped.
const (
	patchCovReasonScopedForm       = "scoped_form"        // the deciding verify was not the full form
	patchCovReasonAbsorbed         = "absorbed"           // an absorbed outside-only flake pass (#4229): the full loop did not pass
	patchCovReasonNoNonce          = "no_nonce"           // no nonce was injected (crypto/rand failed, or no full verify)
	patchCovReasonAttestUnparsable = "attest_unparseable" // missing, duplicate, malformed or foreign-nonce attest
	patchCovReasonNoVerifyRun      = "no_verify_run"      // nothing staged: no verify ran
	patchCovReasonReverifiedTree   = "reverified_tree"    // the #969 rebind pushed a tree the attest did not cover
)

// patchCovReasonMaxLen bounds a parsed reason token.
const patchCovReasonMaxLen = 64

// patchCoverageAttestation is the recorded patch-coverage outcome of one
// deciding verify, plus the reason token that explains it.
type patchCoverageAttestation struct {
	Outcome string
	Reason  string
}

// wireOutcome is the value shipped as patch_coverage_outcome: the zero value
// (no attestation recorded on this path) ships skipped, never empty.
func (a patchCoverageAttestation) wireOutcome() string {
	if a.Outcome == "" {
		return patchCoverageOutcomeSkipped
	}
	return a.Outcome
}

// skippedPatchCoverage is the fail-closed attestation for reason.
func skippedPatchCoverage(reason string) patchCoverageAttestation {
	return patchCoverageAttestation{Outcome: patchCoverageOutcomeSkipped, Reason: reason}
}

// parsePatchCovAttest reads the ONE patch-coverage attest line carrying nonce
// out of a verify output, mirroring parseAbsorbAttest. Lines carrying another
// nonce are ignored. None, a duplicate right-nonce line, or a malformed one
// (anything but exactly `outcome=<closed set> reason=<[a-z0-9_]{1,64}>` in that
// order) returns ok=false. A trailing CR is tolerated. An empty nonce never
// matches.
func parsePatchCovAttest(out, nonce string) (patchCoverageAttestation, bool) {
	if nonce == "" {
		return patchCoverageAttestation{}, false
	}
	var (
		found patchCoverageAttestation
		n     int
		bad   bool
	)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSuffix(line, "\r")
		f := strings.Split(line, " ")
		if len(f) < 2 || f[0] != verifyPatchCovAttestPrefix || f[1] != nonce {
			continue
		}
		n++
		a, ok := parsePatchCovAttestFields(f[2:])
		if !ok {
			bad = true
			continue
		}
		found = a
	}
	if n != 1 || bad {
		return patchCoverageAttestation{}, false
	}
	return found, true
}

// parsePatchCovAttestFields parses the two key=value fields after the nonce.
func parsePatchCovAttestFields(f []string) (patchCoverageAttestation, bool) {
	if len(f) != 2 {
		return patchCoverageAttestation{}, false
	}
	o, ok := strings.CutPrefix(f[0], "outcome=")
	if !ok {
		return patchCoverageAttestation{}, false
	}
	switch o {
	case patchCoverageOutcomePassed, patchCoverageOutcomeNotApplicable, patchCoverageOutcomeSkipped, patchCoverageOutcomeFailed:
	default:
		return patchCoverageAttestation{}, false
	}
	r, ok := strings.CutPrefix(f[1], "reason=")
	if !ok || !validPatchCovReason(r) {
		return patchCoverageAttestation{}, false
	}
	return patchCoverageAttestation{Outcome: o, Reason: r}, true
}

// validPatchCovReason admits [a-z0-9_]{1,64}.
func validPatchCovReason(r string) bool {
	if r == "" || len(r) > patchCovReasonMaxLen {
		return false
	}
	for i := 0; i < len(r); i++ {
		c := r[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// patchCoverageFromVerify selects the recorded attestation of one deciding
// verify. Only a FULL-form verify that was not an absorbed pass, ran with a
// nonce and printed exactly one well-formed right-nonce attest yields the
// attested outcome; every other case is skipped with the reason naming why.
func patchCoverageFromVerify(form, nonce, out string, absorbed bool) patchCoverageAttestation {
	switch {
	case form != verifyFormFull:
		return skippedPatchCoverage(patchCovReasonScopedForm)
	case absorbed:
		return skippedPatchCoverage(patchCovReasonAbsorbed)
	case nonce == "":
		return skippedPatchCoverage(patchCovReasonNoNonce)
	}
	a, ok := parsePatchCovAttest(out, nonce)
	if !ok {
		return skippedPatchCoverage(patchCovReasonAttestUnparsable)
	}
	return a
}

// logPatchCoverageRecorded writes the verify_patch_coverage_recorded runner
// log line. The reason is logged here and never shipped on the wire.
func logPatchCoverageRecorded(w io.Writer, cfg config, a patchCoverageAttestation) {
	_, _ = fmt.Fprintf(w,
		`{"event":%q,"run_id":%q,"stage_id":%q,"outcome":%q,"reason":%q}`+"\n",
		verifyPatchCoverageRecordedEvent, cfg.runID, cfg.stageID, a.wireOutcome(), a.Reason)
}

// patchCovNonceEnv returns the gate env entry carrying nonce, or nil for an
// empty nonce (crypto/rand failed): an empty nonce injects nothing.
func patchCovNonceEnv(nonce string) []string {
	if nonce == "" {
		return nil
	}
	return []string{verifyAbsorbNonceEnvVar + "=" + nonce}
}
