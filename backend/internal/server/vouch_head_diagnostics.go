package server

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// vouchProofDiagnostics retains observations even if the final PR read or
// context check fails. Decision is the probe outcome, Base.Decision the
// result of the optional graph proof. Neither authorizes an advance.
type vouchProofDiagnostics struct {
	PRNumber                int
	ExpectedRepo            string
	Prior                   string
	FixupHead               string
	AcceptanceHead          string
	FirstPR, LastPR         forge.PullRequest
	BehindCount, AheadCount int
	Base                    vouchBaseProof
	Decision                vouchProofDecision
}

// Decisions outside the graph proof, including refusal before any forge read.
const (
	vouchNoClient         vouchProofDecision = "no_client"
	vouchNoInstallation   vouchProofDecision = "no_installation"
	vouchBadRepo          vouchProofDecision = "invalid_repo"
	vouchPriorFailed      vouchProofDecision = "prior_read_failed"
	vouchWalksDisagree    vouchProofDecision = "walks_disagree"
	vouchNoPrior          vouchProofDecision = "no_prior"
	vouchPriorInvalid     vouchProofDecision = "invalid_prior"
	vouchAlreadyRecorded  vouchProofDecision = "already_recorded"
	vouchLiveFailed       vouchProofDecision = "pr_read_failed"
	vouchLiveInvalid      vouchProofDecision = "invalid_live_head"
	vouchNotLive          vouchProofDecision = "not_live_head"
	vouchBehindFailed     vouchProofDecision = "reverse_compare_failed"
	vouchNotFastForward   vouchProofDecision = "not_fast_forward"
	vouchLedgerIncomplete vouchProofDecision = "ledger_incomplete"
	vouchRereadFailed     vouchProofDecision = "pr_reread_failed"
	vouchHeadMoved        vouchProofDecision = "head_moved"
	vouchDeadline         vouchProofDecision = "probe_deadline"
	vouchVerified         vouchProofDecision = "verified"
)

const vouchAbsent = "(absent)"

// The shared renderer allows abbreviations. Proof observations never do.
func vouchProofID(id string) string {
	switch len(id) {
	case 0:
		return vouchAbsent
	case 40, 64:
		return formatReportedHeadObjectID(id)
	default:
		return reportedHeadObjectIDFallback
	}
}

// Fingerprint only after the proof's byte-exact comparisons. Even a valid
// ref or repo name may contain a credential.
func vouchNameFingerprint(name string) string {
	if name == "" {
		return vouchAbsent
	}
	safe := formatReportedHeadBranch(name)
	if safe == reportedHeadBranchFallback || !validPersistBranch(safe) {
		return "(invalid)"
	}
	sum := sha256.Sum256([]byte(safe))
	return fmt.Sprintf("%x", sum[:8])
}

var vouchEvidenceSources = map[string]struct{}{
	lineageIntegrationLedgerCategory: {},
	"base_fold":                      {},
	"slices_integrated+base_fold":    {},
}

// Only emit codes with a known meaning, even on a partial result.
func vouchLogCode[T ~string, V any](code T, known map[T]V) string {
	if code == "" {
		return vouchAbsent
	}
	if _, ok := known[code]; !ok {
		return "(invalid)"
	}
	return string(code)
}

func (d vouchProofDiagnostics) logAttrs(runID uuid.UUID, sha string, verified bool) []slog.Attr {
	b, ev := d.Base, d.Base.Evidence
	mode := "ledger"
	if b.Decision != "" {
		mode = "base_merge"
	}
	// A refusal can leave unsorted sequences from multiple categories.
	var low, high int64
	if len(ev.Sequences) > 0 {
		low, high = slices.Min(ev.Sequences), slices.Max(ev.Sequences)
	}
	var parents [2]string
	copy(parents[:], b.Parents)
	return []slog.Attr{
		slog.String("run_id", runID.String()),
		slog.Int("pr_number", d.PRNumber),
		slog.Bool("recorded_head_advanced", verified),
		slog.String("proof_mode", mode),
		slog.String("decision", vouchLogCode(d.Decision, vouchReasons)),
		slog.String("base_decision", vouchLogCode(b.Decision, vouchReasons)),
		slog.String("evidence_source", vouchLogCode(ev.Source, vouchEvidenceSources)),
		slog.String("evidence_refusal", vouchLogCode(ev.Refusal, vouchEvidenceReasons)),
		slog.Int("evidence_count", len(ev.Sequences)),
		slog.Int64("evidence_seq_min", low),
		slog.Int64("evidence_seq_max", high),
		slog.String("prior_head_sha", vouchProofID(d.Prior)),
		slog.String("vouched_sha", vouchProofID(sha)),
		slog.String("fixup_head_sha", vouchProofID(d.FixupHead)),
		slog.String("acceptance_head_sha", vouchProofID(d.AcceptanceHead)),
		slog.String("first_live_sha", vouchProofID(d.FirstPR.HeadSHA)),
		slog.String("last_live_sha", vouchProofID(d.LastPR.HeadSHA)),
		slog.Int("parent_count", len(b.Parents)),
		slog.String("first_parent_sha", vouchProofID(parents[0])),
		slog.String("second_parent_sha", vouchProofID(parents[1])),
		slog.String("first_base_tip_sha", vouchProofID(b.FirstTip)),
		slog.String("last_base_tip_sha", vouchProofID(b.LastTip)),
		slog.Int("behind_count", d.BehindCount),
		slog.Int("ahead_count", d.AheadCount),
		slog.Int("base_count", b.BaseCount),
		slog.Int("gap_count", b.GapCount),
		slog.String("first_gap_sha", vouchProofID(b.FirstGap)),
		slog.String("remaining_gap_sha", vouchProofID(b.Remaining)),
		slog.String("expected_repo", vouchNameFingerprint(d.ExpectedRepo)),
		slog.String("expected_head_ref", vouchNameFingerprint(ev.HeadRef)),
		slog.String("expected_base_ref", vouchNameFingerprint(ev.BaseRef)),
		slog.String("first_repo", vouchNameFingerprint(d.FirstPR.HeadRepoFullName)),
		slog.String("first_head_ref", vouchNameFingerprint(d.FirstPR.HeadRef)),
		slog.String("first_base_ref", vouchNameFingerprint(d.FirstPR.BaseRef)),
		slog.String("last_repo", vouchNameFingerprint(d.LastPR.HeadRepoFullName)),
		slog.String("last_head_ref", vouchNameFingerprint(d.LastPR.HeadRef)),
		slog.String("last_base_ref", vouchNameFingerprint(d.LastPR.BaseRef)),
	}
}

// Only a transient failure can justify repeating the same proof. A later
// vouch or rebase cannot fill a missed edge or change an earlier pin.
const (
	vouchRetry  = " Retry only after a transient failure clears and you confirm the same recorded head and the same authorized live PR head."
	vouchHold   = " Hold dispatch, approval and merge while unresolved. Preserve the evidence and escalate for reviewed recovery or a fresh run."
	vouchFuture = " An intermediate commit can only be verified while it is the run's live pull-request head. For future authorized edits, vouch each commit as it is pushed, before the next push."
)

var vouchEvidenceReasons = map[vouchEvidenceRefusal]string{
	vouchNotParent:       "no decomposed parent was established",
	vouchInvalidPR:       "the tracked PR identity is invalid",
	vouchEvidenceRead:    "the parent audit evidence could not be read." + vouchRetry,
	vouchBadEntry:        "an audit entry has invalid provenance",
	vouchBadActor:        "an evidence actor is missing or untrusted",
	vouchBadPayload:      "an evidence payload is malformed",
	vouchMixedOrigins:    "the PR has mixed opening histories",
	vouchOpeningMismatch: "the recorded opening disagrees with the tracked PR",
	vouchRebaseMismatch:  "a recorded rebase disagrees with the tracked PR or fan-in base",
	vouchBadIntegration:  "a parent integration record is incomplete or malformed",
	vouchBadBaseRef:      "a recorded base ref is invalid",
	vouchConflictingBase: "parent fan-in records name conflicting bases",
	vouchMissingBase:     "independent parent fan-in base evidence is missing",
}

var vouchReasons = map[vouchProofDecision]string{
	vouchNoClient:         "no GitHub client is wired",
	vouchNoInstallation:   "the run has no installation",
	vouchBadRepo:          "the run repo is unparseable",
	vouchPriorFailed:      "the recorded head could not be read." + vouchRetry,
	vouchWalksDisagree:    "the fix-up walk resolves the recorded head %s but the acceptance-seeded walk resolves %s",
	vouchNoPrior:          "the run has no recorded head",
	vouchPriorInvalid:     "the run's recorded head is not a full commit id of the required width",
	vouchAlreadyRecorded:  "the vouched commit %s is already the run's recorded head",
	vouchLiveFailed:       "the run's live pull-request head could not be resolved." + vouchRetry,
	vouchLiveInvalid:      "the live pull-request head is missing or invalid",
	vouchNotLive:          "the vouched commit %s is not the run's live pull-request head %s",
	vouchBehindFailed:     "comparing the vouched commit %s against the recorded head %s failed." + vouchRetry,
	vouchNotFastForward:   "the vouched commit is not a fast-forward of the recorded head",
	vouchCompareFailed:    "comparing the recorded head %s against the %s failed." + vouchRetry,
	vouchRangeEmpty:       "the %s is not ahead of the recorded head in the returned comparison",
	vouchRangeCapped:      "too many commits to prove at the " + strconv.Itoa(vouchProbeCompareCap) + "-commit cap",
	vouchRangeInvalid:     "the comparison contains an invalid commit id",
	vouchRangeDuplicate:   "the comparison repeats a commit",
	vouchRangeHasPrior:    "the comparison includes the recorded head",
	vouchRangeMissingTip:  "the comparison omits its tip",
	vouchLedgerIncomplete: "the run lineage ledger could not be read completely." + vouchRetry,
	vouchCommitFailed:     "the vouched commit could not be read." + vouchRetry,
	vouchWrongCommit:      "the forge returned a different commit",
	vouchWrongParents:     "the vouched commit does not have exactly two parents",
	vouchWrongFirst:       "the first parent is not the recorded head",
	vouchWrongSecond:      "the second parent is not a distinct commit in the forward range",
	vouchEvidenceRefused:  "the parent base could not be established",
	vouchEvidenceWidth:    "the evidence and recorded head have different object id widths",
	vouchPRMismatch:       "the tracked PR repository, head or target disagrees with the expected identity. Check for a fork or retarget",
	vouchTipFailed:        "the trusted base tip could not be read." + vouchRetry,
	vouchTipAbsent:        "the trusted base was not found",
	vouchTipInvalid:       "the trusted base tip is not a valid full commit id",
	vouchParentOffBase:    "the second parent is not proved on the pinned base",
	vouchForeignGap:       "the first remaining foreign commit is %s",
	vouchTipMoved:         "the trusted base tip moved during verification",
	vouchRereadFailed:     "the live pull-request head could not be re-read." + vouchRetry,
	vouchHeadMoved:        "the run's live pull-request head moved from %s to %s while the vouch was being verified",
	vouchProofCancelled:   "the head-advance probe was cancelled." + vouchRetry,
	vouchDeadline:         "the head-advance probe's %s deadline expired." + vouchRetry,
	vouchRangeValid:       "the comparison alone cannot verify an advance",
	vouchBaseProven:       "the base proof still needs final PR confirmation",
	vouchVerified:         "verified",
}

// refusalNote is for a durable membership-only declaration. Keep the first
// ledger gap even when the graph later identifies a different foreign commit.
func (d vouchProofDiagnostics) refusalNote(sha string) string {
	const prefix = "The vouch is recorded. Neither the fix-up nor the acceptance head advanced because "
	reason := cmp.Or(vouchReasons[d.Decision], "the advance could not be verified")
	prior, vouched := vouchProofID(d.Prior), vouchProofID(sha)
	target := "vouched commit " + vouched
	if d.Base.Decision != "" {
		target = "pinned base tip " + vouchProofID(d.Base.FirstTip)
	}
	switch d.Decision {
	case vouchVerified:
		return ""
	case vouchAlreadyRecorded:
		return prefix + fmt.Sprintf(reason, vouched) + ". If relying on an earlier vouch, confirm recorded_head_advanced=true and the verified audit edge for that exact prior and vouched SHA. Check publication separately. Stop if the head changes."
	case vouchWalksDisagree:
		reason = fmt.Sprintf(reason, vouchProofID(d.FixupHead), vouchProofID(d.AcceptanceHead))
	case vouchNotLive:
		reason = fmt.Sprintf(reason, vouched, vouchProofID(d.FirstPR.HeadSHA))
	case vouchBehindFailed:
		reason = fmt.Sprintf(reason, vouched, prior)
	case vouchCompareFailed:
		reason = fmt.Sprintf(reason, prior, target)
	case vouchRangeEmpty:
		reason = fmt.Sprintf(reason, target)
	case vouchEvidenceRefused:
		reason = cmp.Or(vouchEvidenceReasons[d.Base.Evidence.Refusal], reason)
	case vouchWrongParents:
		if len(d.Base.Parents) == 1 {
			reason += "." + vouchFuture
		}
	case vouchParentOffBase:
		if len(d.Base.Parents) == 2 {
			reason += " (commit " + vouchProofID(d.Base.Parents[1]) + ")"
		}
	case vouchForeignGap:
		reason = fmt.Sprintf(reason, vouchProofID(d.Base.Remaining))
	case vouchHeadMoved:
		reason = fmt.Sprintf(reason, vouched, vouchProofID(d.LastPR.HeadSHA))
	case vouchDeadline:
		reason = fmt.Sprintf(reason, vouchHeadAdvanceProbeTimeout)
	}
	reason = strings.TrimSuffix(reason, ".")
	if d.Base.FirstGap != "" {
		reason = fmt.Sprintf("%s. In the closure ledger, the commit %s between the recorded head %s and %s is not run lineage", reason, vouchProofID(d.Base.FirstGap), prior, vouched)
	}
	return prefix + reason + "." + vouchHold
}
