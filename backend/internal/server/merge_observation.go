package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// CategoryMergeObservationRecorded is the audit-log category for the chained
// entry the merge-observation recovery verb writes (E64.32 / #3136). It is the
// OBSERVE half of the #3083 recovery pair: one verb observes the forge, a
// DIFFERENT verb (reconcile-merge) settles the run by reading only the chain.
//
// It is DELIBERATELY DISTINCT from CategoryPRMerged rather than a synthetic
// pr_merged row. pr_merged carries a LIVE-observation timestamp that the
// latency (latency.go) and cost (cost.go) surfaces already read as "when
// Fishhawk knew the PR merged"; back-dating one to the forge's merge time
// would corrupt those series and lie about HOW the merge was learned. This
// category records both timestamps — the forge's merged_at and this
// observation's observed_at — plus reconciled_after_the_fact:true, so a reader
// sees the gap without anything being back-dated.
//
// Open-set string — audit_entries.category has no CHECK, so it needs no
// migration; it IS registered in audit.KnownCategories so an operator can arm
// fishhawk_await_audit on it. Internal fact-record kind projected through the
// audit chain — NOT a new issue-comment surface
// (docs/issue-comment-surfaces.md).
const CategoryMergeObservationRecorded = "merge_observation_recorded"

// mergeObservation is the fact this verb records: the forge's own answer, plus
// when Fishhawk learned it. Empty (all zero) on an already_recorded no-op,
// because that call appended nothing and must not claim it did.
type mergeObservation struct {
	PullRequestURL    string `json:"pull_request_url"`
	PullRequestNumber int    `json:"pull_request_number"`
	MergeCommitSHA    string `json:"merge_commit_sha"`
	// MergedAt is the FORGE's merge timestamp — when the merge happened.
	MergedAt string `json:"merged_at"`
	// ObservedAt is when Fishhawk read it — when Fishhawk learned it.
	ObservedAt string `json:"observed_at"`
	// observedAtTime is the same instant as ObservedAt, unserialized (an
	// unexported field is invisible to encoding/json, so the wire shape is
	// unchanged). appendMergeObservation uses it as the audit entry's
	// Timestamp so the row's timestamp and its payload's observed_at are the
	// SAME instant rather than two clock reads that can disagree.
	observedAtTime time.Time
	// CredentialSource names the forge credential the read ran under (E83.95 /
	// #4222): credentialSourceRun (the run's own InstallationRef /
	// InstallationID) or credentialSourceRepositoryInstallation (the GitHub
	// App's CURRENT installation on the run's repository, resolved at read time
	// because the run carries no credential). omitempty so the already_recorded
	// no-op's zero observation keeps its wire shape.
	CredentialSource string `json:"credential_source,omitempty"`
	// PullRequestURLSource names where PullRequestURL came from:
	// prURLSourceRunRow, or prURLSourcePullRequestOpened when the run row
	// carries none and the URL was derived from the run's newest
	// pull_request_opened entry (never written back to the run row).
	PullRequestURLSource string `json:"pull_request_url_source,omitempty"`
}

// The credential_source and pull_request_url_source values (E83.95 / #4222).
const (
	credentialSourceRun                    = "run"
	credentialSourceRepositoryInstallation = "repository_installation"
	prURLSourceRunRow                      = "run_row"
	prURLSourcePullRequestOpened           = "pull_request_opened_audit"
)

// recordMergeObservationResponse reports what the observe verb did. Recorded is
// the entry this call appended; AlreadyRecorded:true means the chain already
// carried qualifying merge evidence and this call appended NOTHING.
type recordMergeObservationResponse struct {
	RunID           string           `json:"run_id"`
	AlreadyRecorded bool             `json:"already_recorded"`
	Observation     mergeObservation `json:"observation"`
}

// handleRecordMergeObservation implements
// POST /v0/runs/{run_id}/record-merge-observation (E64.32 / #3136) — the
// missing OBSERVE half of the #3083 recovery pair.
//
// The problem it closes: reconcile-merge's evidence gate reads the run's audit
// CHAIN and never the forge, so a run whose PR genuinely merged but whose merge
// was never recorded (a webhook that never arrived, an observation lost when
// fishhawkd restarted mid-write) is unreconcilable — the evidence it needs can
// never appear. This verb is the only new way onto that chain, and it requires
// a LIVE merged=true answer from the forge to use it.
//
// The split is load-bearing. This verb OBSERVES and records a fact; it settles
// nothing, transitions no stage and completes no run. reconcile-merge SETTLES
// and still reads only the chain. So the fail-closed posture #3083 established
// is preserved exactly: evidence is still REQUIRED, and the settling verb still
// never re-observes.
//
// Refusals, ALL evaluated BEFORE any write, so a refused call leaves ZERO rows:
//
//  0. 401 authentication_required — no authenticated identity at all; and
//     403 insufficient_scope (details.required_scope = write:runs) for a bearer
//     that authenticates but does not hold write:runs. This is rung ZERO
//     deliberately: it runs BEFORE the run_id parse and before the unconfigured
//     check, so an unauthenticated or under-scoped caller learns nothing about
//     whether the run exists and no forge read is ever issued. Exactly two
//     shapes are admitted — a bearer holding write:runs, and a COOKIE SESSION
//     (TokenID == ""), which requireWriteScope exempts by its documented
//     contract (middleware.go): a signed-in operator session carries no explicit
//     scope list and stays bounded by requireRunAccount's ownership and
//     role-bounding, exactly as at every other requireWriteScope call site.
//     write:runs is the scope every sibling run-lifecycle recovery verb already
//     enforces (consolidate.go, reap_failure.go, reset_branch.go, recover.go),
//     and the settle half (handleReconcileMerge) enforces the IDENTICAL rung —
//     the observe/settle pair must not diverge in who may call it (E45.95 /
//     #3635). A consequence of this rung: the "anonymous" ActorSubject
//     substitution further down is no longer reachable through the route, and
//     is kept only as a defensive default;
//  1. 400 validation_failed — a non-UUID run_id;
//  2. 503 record_merge_observation_unconfigured — the run/audit repositories are
//     unwired (the forge reader is resolved later, at rung 7);
//  3. 404 run_not_found;
//  4. 409 record_merge_observation_no_pull_request — neither the run row nor
//     any pull_request_opened entry on the run's chain carries a pull request
//     URL, so there is nothing to observe. When the run row carries none (a
//     legacy run whose URL was never persisted), the URL is DERIVED from the
//     pr_url of the run's newest (highest-sequence) pull_request_opened entry
//     (E83.95 / #4222) — read-time only, never written back to the run row —
//     and the observation records pull_request_url_source accordingly. A
//     failed chain read here is a 500 and never a write. The derived URL is
//     then held to rungs 5 / 5b EXACTLY like a run-row URL, so a
//     pull_request_opened row naming another repository is still refused
//     before any forge read;
//  5. 400 record_merge_observation_malformed_pr_url — the recorded URL is
//     structurally unresolvable: it names no (repo, number) pair under ANY
//     forge shape, or the run's own repo field is not owner/name;
//     Rung 5b, 409 record_merge_observation_pr_url_repo_mismatch: the URL
//     resolves, but it does not name THIS run's repository ON THIS RUN'S FORGE
//     FAMILY — it names another repository, or a DIFFERENT forge family than
//     the run authenticates against (a github-ref run presenting a GitLab
//     merge-request URL, or vice versa, or an unimplemented forge). Without it
//     the verb can confirm a different pull request and then record a row
//     asserting the run's own URL was observed merged. See
//     resolveObservationTarget below for the family-aware resolution;
//  6. IDEMPOTENT 200 with already_recorded:true, appending NOTHING, when the
//     chain ALREADY carries pr_merged / post_merge_observed /
//     merge_observation_recorded. A chain-read failure here is a 500 and never a
//     write — fail closed on unknown evidence;
//     Rung 6b, the credential (E83.95 / #4222): a GitHub-family run carrying
//     NO credential (no InstallationRef / InstallationID) with cfg.GitHub
//     wired resolves the App's CURRENT installation on the run's own
//     repository (resolveObservationCredential). That fallback is computed
//     HERE and passed into the shared ladder, never inside it, so the merge
//     endpoint's observe rung keeps reading under the run's own credential
//     only. 409 record_merge_observation_no_credential — the App is not
//     installed on the repository, or (binding approval condition 1) the run
//     is TENANTED and the resolved installation is not proven to map to the
//     run's OWN account; it records nothing and makes no pull request read.
//     502 record_merge_observation_forge_unavailable — the installation lookup
//     itself failed. A run that carries its own credential never looks the
//     installation up;
//  7. 503 record_merge_observation_unconfigured — the per-forge reader could not
//     be resolved (a github-family run with no cfg.GitHub, or a non-github run
//     whose ForgeResolver errored or returned nil). A verb that records forge
//     evidence must never record evidence it could not read;
//     502 record_merge_observation_forge_unavailable — GetPullRequest errored;
//  8. 409 record_merge_observation_pr_not_merged — the forge answers NOT merged.
//     This is the guard that stops the verb manufacturing evidence for a change
//     that never shipped: without it an operator could mint the row that lets
//     reconcile-merge stamp `succeeded` on an unmerged run;
//  9. 409 record_merge_observation_no_merge_commit — the forge answers merged but
//     reports an EMPTY merge_commit_sha. Refuse rather than record an
//     observation carrying no commit — a generic partial-evidence guard on
//     BOTH forge families;
//  10. 409 record_merge_observation_no_merge_timestamp — the forge answers merged
//     with a SHA but a nil merged_at (binding approval condition 2). The summary,
//     the payload and the acceptance criterion all promise the forge's REAL merge
//     time; a row with a zero timestamp would claim evidence it does not carry,
//     which defeats the entire purpose of this verb. Refuse the partial fact.
//
// On success it appends ONE chained merge_observation_recorded entry and
// returns 200.
//
// IDEMPOTENCE — the honest claim (binding approval condition 3). The guard at
// rung 6 is a READ-THEN-APPEND and is therefore NOT atomic: two CONCURRENT
// posts can both read an empty chain and both append. This code does NOT
// serialize them, and the claim is correspondingly weak: a SEQUENTIAL repeat
// POST appends nothing (the test pins that), while a concurrent duplicate is
// POSSIBLE and HARMLESS. Harmless because the evidence gate
// (runPRObservablyMerged) asks only whether AT LEAST ONE qualifying row exists —
// a second row is inert, changes no decision, and the chain is append-only
// history where two observations of the same true fact is redundancy, not
// corruption. The stronger mechanism (the supersedeRepairMu shape) was
// deliberately NOT adopted: it would buy nothing a caller can observe, and the
// weak-mechanism/strong-claim mismatch is the shape being removed, not the
// duplicate row.
func (s *Server) handleRecordMergeObservation(w http.ResponseWriter, r *http.Request) {
	// Rung 0. FIRST, before the id parse and the unconfigured check: a refused
	// caller must learn nothing about the run and cost no forge request.
	if !s.requireWriteScope(w, r, "write:runs") {
		return
	}
	// Rung 1.
	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}
	// Rung 2. The per-forge reader is resolved at rung 7 (it depends on the run's
	// forge family, which needs the run row first); here we only require the
	// repositories.
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "record_merge_observation_unconfigured",
			"recording a merge observation requires run + audit repositories and a forge pull-request reader", nil)
		return
	}
	// Rung 3.
	runRow, gerr := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if gerr != nil {
		if errors.Is(gerr, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "run_not_found",
				"no run with that id", map[string]any{"run_id": runID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run failed", map[string]any{"error": gerr.Error()})
		return
	}
	// Rung 4. A run row with no URL falls back to the chain's newest
	// pull_request_opened entry (E83.95 / #4222). The derived value rides a
	// shallow COPY of the run row — the persisted row is never written — so
	// every later rung, the forge read and the recorded payload see it exactly
	// as they would a run-row URL.
	prURLSource := prURLSourceRunRow
	if runRow.PullRequestURL == nil || *runRow.PullRequestURL == "" {
		derived, derr := s.derivePullRequestURLFromChain(r.Context(), runID)
		if derr != nil {
			// Fail CLOSED: an unreadable chain is not "no pull request".
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"read pull_request_opened entries failed",
				map[string]any{"run_id": runID.String(), internalCauseKey: derr.Error()})
			return
		}
		if derived == "" {
			s.writeError(w, r, http.StatusConflict, "record_merge_observation_no_pull_request",
				"neither the run row nor any pull_request_opened entry on the run's audit chain carries a pull request URL, so there is no merge to observe",
				map[string]any{"run_id": runID.String()})
			return
		}
		derivedRow := *runRow
		derivedRow.PullRequestURL = &derived
		runRow = &derivedRow
		prURLSource = prURLSourcePullRequestOpened
	}
	prURL := *runRow.PullRequestURL
	// Rungs 5 / 5b. Resolve the observation target with the forge-FAMILY-aware
	// resolver: it derives the run's forge id from its InstallationRef, requires
	// the recorded URL's shape to match that family, and requires the URL's
	// project path to equal the run's repo case-insensitively. A malformed value
	// is rung 5's 400; a well-formed value naming another repository or another
	// forge family is rung 5b's 409. Both refuse BEFORE the forge read, so a
	// refusal costs no forge request and — like every other rung — leaves ZERO
	// rows.
	// The repo ref is kept only for rung 6b's installation lookup:
	// observeForgeMergeScoped below re-resolves the SAME deterministic function
	// and owns the forge read.
	forgeID, repo, prNumber, targetReason := resolveObservationTarget(runRow)
	switch targetReason {
	case obsTargetMalformed:
		s.writeError(w, r, http.StatusBadRequest, "record_merge_observation_malformed_pr_url",
			"could not resolve the run's repository and pull request number from its recorded pull request URL",
			map[string]any{
				"run_id":           runID.String(),
				"repo":             runRow.Repo,
				"pull_request_url": prURL,
			})
		return
	case obsTargetMismatch:
		// Rung 5b — the routed security guard. The forge read is scoped by the
		// run's repo/forge, but the pull request NUMBER is scraped from the
		// recorded URL, and that URL is what the appended row records as observed
		// merged. If the URL names a DIFFERENT repository, or a DIFFERENT forge
		// family than the run authenticates against, the handler would confirm
		// somebody else's pull request and then write a trusted row asserting
		// THIS url was observed merged — the evidence-that-proves-something-else
		// failure this verb exists to prevent. Status is 409 (two well-formed
		// recorded facts that CONFLICT), not rung 5's 400 (a malformed value).
		s.writeError(w, r, http.StatusConflict, "record_merge_observation_pr_url_repo_mismatch",
			"the run's recorded pull request URL does not name this run's repository on this run's forge family; refusing to confirm a pull request that is not this run's",
			map[string]any{
				"run_id":           runID.String(),
				"repo":             runRow.Repo,
				"forge":            forgeID,
				"pull_request_url": prURL,
			})
		return
	}
	// Rung 6. Fail CLOSED on an unreadable chain: a verb whose whole job is to
	// decide whether evidence is MISSING must never treat "unknown" as "absent"
	// and write on top of it.
	already, merr := s.runPRObservablyMerged(r.Context(), runID)
	if merr != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"read merge observation failed", map[string]any{"error": merr.Error()})
		return
	}
	if already {
		s.writeJSON(w, r, http.StatusOK, recordMergeObservationResponse{
			RunID:           runID.String(),
			AlreadyRecorded: true,
		})
		return
	}
	// Rung 6b. The credential, computed HERE (binding approval condition 2) and
	// passed into the shared ladder, so the merge endpoint's observe rung —
	// which calls observeForgeMerge with the run's own credential — gains no
	// installation lookup.
	cred, credReason, credRefusal, credErr := s.resolveObservationCredential(r.Context(), runRow, forgeID, repo)
	switch credReason {
	case obsForgeNoCredential:
		s.writeError(w, r, http.StatusConflict, "record_merge_observation_no_credential",
			observationNoCredentialMessage(credRefusal),
			map[string]any{"run_id": runID.String(), "repo": runRow.Repo, "reason": credRefusal})
		return
	case obsForgeUnavailable:
		s.writeError(w, r, http.StatusBadGateway, "record_merge_observation_forge_unavailable",
			"could not resolve the GitHub App installation on the run's repository, which this run needs because it carries no forge credential; the merge state is unknown and nothing was recorded",
			map[string]any{"run_id": runID.String(), "repo": runRow.Repo, "error": credErr.Error()})
		return
	}
	// Rungs 7-10 are the FORGE read and the three fact guards. They live in the
	// shared, side-effect-free observeForgeMergeScoped helper (E45.87 / #3622)
	// so the merge endpoint's observe-before-dispatch rung runs the IDENTICAL
	// ladder; the discriminator below reproduces this handler's ten refusal
	// codes and statuses byte-for-byte.
	obs, reason, forgeErr := s.observeForgeMergeScoped(r.Context(), runRow, cred)
	switch reason {
	case obsForgeNoReader:
		// Rung 7 (reader half).
		s.writeError(w, r, http.StatusServiceUnavailable, "record_merge_observation_unconfigured",
			"recording a merge observation requires run + audit repositories and a forge pull-request reader", nil)
		return
	case obsForgeUnavailable:
		// Rung 7 (read half).
		s.writeError(w, r, http.StatusBadGateway, "record_merge_observation_forge_unavailable",
			"could not read the pull request from the forge; the merge state is unknown and nothing was recorded",
			map[string]any{"run_id": runID.String(), "pull_request_number": prNumber, "error": forgeErr.Error()})
		return
	case obsForgeNotMerged:
		// Rung 8. A nil PR is the same unknown as an error — never a merge.
		s.writeError(w, r, http.StatusConflict, "record_merge_observation_pr_not_merged",
			"the forge reports this pull request is not merged; recording an observation would manufacture evidence for a change that never shipped",
			map[string]any{"run_id": runID.String(), "pull_request_number": prNumber})
		return
	case obsForgeNoMergeCommit:
		// Rung 9.
		s.writeError(w, r, http.StatusConflict, "record_merge_observation_no_merge_commit",
			"the forge reports this pull request merged but carries no merge commit SHA; refusing to record an observation with no commit",
			map[string]any{"run_id": runID.String(), "pull_request_number": prNumber})
		return
	case obsForgeNoMergeTimestamp:
		// Rung 10 (binding approval condition 2).
		s.writeError(w, r, http.StatusConflict, "record_merge_observation_no_merge_timestamp",
			"the forge reports this pull request merged but carries no merge timestamp; refusing to record a partial observation that would claim a merge time it does not have",
			map[string]any{"run_id": runID.String(), "pull_request_number": prNumber})
		return
	case obsForgeMalformedTarget, obsForgeMismatchTarget, obsForgeNoCredential:
		// UNREACHABLE from here: rungs 5 / 5b above already refused every
		// malformed or mismatched target, and observeForgeMerge re-resolves the
		// SAME deterministic function over the SAME run row, and
		// obsForgeNoCredential is produced only by rung 6b, never by the shared
		// ladder. Kept so the switch is total and a future reordering fails
		// closed rather than falling through to the append with a zero
		// observation.
		s.writeError(w, r, http.StatusConflict, "record_merge_observation_pr_url_repo_mismatch",
			"the run's recorded pull request URL does not name this run's repository on this run's forge family; refusing to confirm a pull request that is not this run's",
			map[string]any{
				"run_id":           runID.String(),
				"repo":             runRow.Repo,
				"forge":            forgeID,
				"pull_request_url": prURL,
			})
		return
	}

	// An operator-invoked observation, so actor_kind is user (or agent for an
	// operator-role token) with the authenticated subject — a second signal
	// alongside the category that this fact was learned by hand, not seen live
	// by the webhook path.
	subject := IdentityFrom(r.Context()).Subject
	if subject == "" {
		subject = "anonymous"
	}
	obs.PullRequestURLSource = prURLSource
	if aerr := s.appendMergeObservation(r.Context(), runID, subject, *obs); aerr != nil {
		// E45.94/#3631: route the raw cause through the internalCauseKey
		// channel rather than a plain "error" details key. writeError's 5xx
		// default-deny allow-list already stripped "error" from the body — this
		// is a CONFORMANCE change, not a body-content fix — but it makes the
		// operator-only routing explicit at the call site and folds the cause
		// into the log record's dedicated `cause` attribute instead of an
		// incidental `details.error` member. run_id is allow-listed so the
		// redacted body keeps a correlation handle.
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"append merge observation failed",
			map[string]any{"run_id": runID.String(), internalCauseKey: aerr.Error()})
		return
	}

	s.writeJSON(w, r, http.StatusOK, recordMergeObservationResponse{
		RunID:       runID.String(),
		Observation: *obs,
	})
}

// obsForgeReason discriminates how observeForgeMerge classified a run's live
// forge answer. It mirrors handleRecordMergeObservation's rung set one-for-one
// so the handler's ten refusal codes and statuses stay byte-for-byte unchanged
// after the extraction, and so the merge endpoint's observe rung can fall open
// on EVERY non-OK value without re-deriving the ladder (E45.87 / #3622).
type obsForgeReason int

const (
	// obsForgeOK — the forge reports merged, with a merge commit SHA and a
	// merge timestamp. The ONLY value on which a row may be appended.
	obsForgeOK obsForgeReason = iota
	obsForgeMalformedTarget
	obsForgeMismatchTarget
	obsForgeNoReader
	obsForgeUnavailable
	obsForgeNotMerged
	obsForgeNoMergeCommit
	obsForgeNoMergeTimestamp
	// obsForgeNoCredential — the run carries no forge credential and the
	// repository-installation fallback could not stand in for one (the App is
	// not installed there, or the installation is not proven to belong to the
	// run's account). Produced ONLY by resolveObservationCredential (E83.95 /
	// #4222), never by the shared observeForgeMergeScoped ladder.
	obsForgeNoCredential
)

// forgeMergeState renders the reason as the stable snake_case token the merge
// endpoint's widened 502 surfaces in details.forge_merge_state, so an operator
// reading a dispatch failure can tell "the forge says it is NOT merged" from
// "we could not read the forge at all".
func (r obsForgeReason) forgeMergeState() string {
	switch r {
	case obsForgeOK:
		return "merged"
	case obsForgeMalformedTarget:
		return "malformed_pr_url"
	case obsForgeMismatchTarget:
		return "pr_url_repo_mismatch"
	case obsForgeNoReader:
		return "no_forge_reader"
	case obsForgeUnavailable:
		return "forge_unavailable"
	case obsForgeNotMerged:
		return "not_merged"
	case obsForgeNoMergeCommit:
		return "merged_without_commit_sha"
	case obsForgeNoMergeTimestamp:
		return "merged_without_timestamp"
	case obsForgeNoCredential:
		return "no_forge_credential"
	}
	return "unknown"
}

// observeForgeMerge performs the LIVE forge read behind the merge-observation
// verb and classifies the answer. It is SIDE-EFFECT-FREE: it writes nothing,
// appends nothing, and mutates no run — the caller decides what to do with the
// verdict. Extracted in E45.87 / #3622 so POST /v0/runs/{run_id}/merge can run
// the same ladder before dispatching a merge that may already have landed.
//
// It runs EXACTLY the rungs handleRecordMergeObservation runs after its chain
// check: resolveObservationTarget (whose malformed/mismatch outcomes map onto
// the two target reasons — the merge handler falls open on them, while the
// observe handler has already refused them at rungs 5 / 5b), prStateReaderFor,
// reader.GetPullRequest scoped by mergeObservationScope, and the three fact
// guards (merged, a non-empty merge commit SHA, a non-nil merged_at).
//
// The returned observation is non-nil ONLY on obsForgeOK. forgeErr is non-nil
// ONLY on obsForgeUnavailable, carrying the GetPullRequest error verbatim so
// the observe handler's 502 detail is unchanged.
//
// This entry point reads under the run's OWN credential only
// (runObservationCredential) and is what the merge endpoint's observe rung
// calls: it never looks up a repository installation (binding approval
// condition 2 of #4222). The record-merge-observation handler computes its
// credential — possibly the repository-installation fallback — itself and
// calls observeForgeMergeScoped directly.
func (s *Server) observeForgeMerge(ctx context.Context, runRow *run.Run) (obs *mergeObservation, reason obsForgeReason, forgeErr error) {
	return s.observeForgeMergeScoped(ctx, runRow, runObservationCredential(runRow))
}

// observeForgeMergeScoped is observeForgeMerge's ladder under a CALLER-supplied
// credential. It performs no credential resolution of its own: cred.scope is
// passed to GetPullRequest verbatim and cred.source is stamped on the
// observation.
func (s *Server) observeForgeMergeScoped(ctx context.Context, runRow *run.Run, cred observationCredential) (obs *mergeObservation, reason obsForgeReason, forgeErr error) {
	forgeID, repo, prNumber, targetReason := resolveObservationTarget(runRow)
	switch targetReason {
	case obsTargetMalformed:
		return nil, obsForgeMalformedTarget, nil
	case obsTargetMismatch:
		return nil, obsForgeMismatchTarget, nil
	}
	reader, readerErr := s.prStateReaderFor(forgeID)
	if readerErr != nil || reader == nil {
		return nil, obsForgeNoReader, nil
	}
	pr, perr := reader.GetPullRequest(ctx, cred.scope, repo, prNumber)
	if perr != nil {
		return nil, obsForgeUnavailable, perr
	}
	// A nil PR is the same unknown as an error — never a merge.
	if pr == nil || !pr.Merged {
		return nil, obsForgeNotMerged, nil
	}
	if pr.MergeCommitSHA == "" {
		return nil, obsForgeNoMergeCommit, nil
	}
	if pr.MergedAt == nil {
		return nil, obsForgeNoMergeTimestamp, nil
	}
	prURL := ""
	if runRow.PullRequestURL != nil {
		prURL = *runRow.PullRequestURL
	}
	observedAt := time.Now().UTC()
	return &mergeObservation{
		PullRequestURL:    prURL,
		PullRequestNumber: prNumber,
		MergeCommitSHA:    pr.MergeCommitSHA,
		MergedAt:          pr.MergedAt.UTC().Format(time.RFC3339Nano),
		ObservedAt:        observedAt.Format(time.RFC3339Nano),
		observedAtTime:    observedAt,
		// The ladder reads the URL off the run row it was handed; a caller that
		// derived it (the observe handler's rung 4) overrides this.
		CredentialSource:     cred.source,
		PullRequestURLSource: prURLSourceRunRow,
	}, obsForgeOK, nil
}

// observationCredential is the forge credential a merge-observation read runs
// under, plus the credential_source value naming where it came from.
type observationCredential struct {
	scope  forge.CredentialScope
	source string
}

// runObservationCredential is the run's OWN credential (mergeObservationScope),
// possibly the zero scope. It is the only credential the merge endpoint's
// observe rung ever uses.
func runObservationCredential(runRow *run.Run) observationCredential {
	return observationCredential{scope: mergeObservationScope(runRow), source: credentialSourceRun}
}

// The details.reason values of 409 record_merge_observation_no_credential.
const (
	noCredentialAppNotInstalled             = "app_not_installed"
	noCredentialInstallationAccountMismatch = "installation_account_mismatch"
	noCredentialInstallationAccountUnproven = "installation_account_unverifiable"
)

// observationNoCredentialMessage renders the 409's message, naming the remedy
// for each refusal reason.
func observationNoCredentialMessage(reason string) string {
	switch reason {
	case noCredentialAppNotInstalled:
		return "this run carries no forge credential and the Fishhawk GitHub App is not installed on the run's repository; install the App on the repository, then retry. Nothing was recorded"
	case noCredentialInstallationAccountMismatch:
		return "this run carries no forge credential and the GitHub App installation on the run's repository is not registered to this run's account; refusing to read through another account's installation. Register the installation to the run's account (fishhawkd installation register), then retry. Nothing was recorded"
	default:
		return "this run carries no forge credential and the GitHub App installation on the run's repository could not be verified as belonging to this run's account; refusing to read through an installation not proven to be the run's own. Nothing was recorded"
	}
}

// resolveObservationCredential computes the credential the observe verb reads
// under (rung 6b, E83.95 / #4222). It is called by handleRecordMergeObservation
// ONLY — never from the shared ladder — so the merge endpoint never pays an
// installation lookup (binding approval condition 2).
//
// The ladder, all evaluated BEFORE any pull request read:
//   - the run's own credential (runObservationCredential) when it is non-zero,
//     the run is not GitHub-family, or cfg.GitHub is unwired — returned
//     unchanged with obsForgeOK and NO installation lookup. An unwired
//     cfg.GitHub keeps today's behaviour: the zero scope passes through and
//     the reader decides;
//   - otherwise the GitHub App's CURRENT installation on the run's own
//     repository, via resolveRepoScope. forge.ErrNotInstalled (a zero scope,
//     nil error) is obsForgeNoCredential/app_not_installed; any other lookup
//     error is obsForgeUnavailable carrying it;
//   - binding approval condition 1 (the account condition): a resolved
//     installation is used ONLY when the run is untenanted (empty AccountID —
//     the legacy shape) or the installation maps to the run's OWN account
//     through the installation→account seam (webhook
//     InstallationAccountLookup on cfg.WebhookDispatcher). A tenanted run whose
//     installation maps to another account, or to none, is
//     installation_account_mismatch; one whose mapping cannot be read (seam
//     unwired, or a lookup error) is installation_account_unverifiable. Both
//     are obsForgeNoCredential — fail closed, never read through an
//     installation not proven to be the run's own.
//
// refusal is the 409's details.reason, set only on obsForgeNoCredential; err is
// set only on obsForgeUnavailable.
func (s *Server) resolveObservationCredential(ctx context.Context, runRow *run.Run, forgeID string,
	repo forge.RepoRef) (cred observationCredential, reason obsForgeReason, refusal string, err error) {
	cred = runObservationCredential(runRow)
	if !cred.scope.IsZero() || forgeID != observationForgeGitHub || s.cfg.GitHub == nil {
		return cred, obsForgeOK, "", nil
	}
	scope, rerr := s.resolveRepoScope(ctx, repo.Owner, repo.Name)
	if rerr != nil {
		return observationCredential{}, obsForgeUnavailable, "",
			errors.New("resolve the GitHub App installation on " + repo.Owner + "/" + repo.Name + ": " + rerr.Error())
	}
	if scope.IsZero() {
		return observationCredential{}, obsForgeNoCredential, noCredentialAppNotInstalled, nil
	}
	if runRow.AccountID != "" {
		if refusal := s.installationAccountRefusal(ctx, runRow, scope); refusal != "" {
			return observationCredential{}, obsForgeNoCredential, refusal, nil
		}
	}
	return observationCredential{scope: scope, source: credentialSourceRepositoryInstallation}, obsForgeOK, "", nil
}

// installationAccountRefusal decides binding approval condition 1 for a
// TENANTED run: "" when the resolved installation maps to the run's own
// account, otherwise the refusal reason. Every uncertainty refuses.
func (s *Server) installationAccountRefusal(ctx context.Context, runRow *run.Run, scope forge.CredentialScope) string {
	if s.cfg.WebhookDispatcher == nil || s.cfg.WebhookDispatcher.Accounts == nil {
		return noCredentialInstallationAccountUnproven
	}
	instID, ierr := scope.GitHubInstallationID()
	if ierr != nil {
		return noCredentialInstallationAccountUnproven
	}
	acct, aerr := s.cfg.WebhookDispatcher.Accounts.AccountIDForInstallation(ctx, instID)
	if aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"record merge observation: installation account lookup failed; refusing the repository-installation fallback",
			slog.String("run_id", runRow.ID.String()), slog.Int64("installation_id", instID),
			slog.String("error", aerr.Error()))
		return noCredentialInstallationAccountUnproven
	}
	if acct == "" || !strings.EqualFold(acct, runRow.AccountID) {
		return noCredentialInstallationAccountMismatch
	}
	return ""
}

// derivePullRequestURLFromChain returns the pr_url of the run's newest
// (highest-sequence) pull_request_opened entry whose payload carries a
// non-empty one, or "" when none does (E83.95 / #4222). Every
// pull_request_opened payload has carried pr_url since #196. A chain-read
// error is returned so the caller fails closed; an undecodable payload is
// skipped, never fatal.
func (s *Server) derivePullRequestURLFromChain(ctx context.Context, runID uuid.UUID) (string, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "pull_request_opened")
	if err != nil {
		return "", err
	}
	var (
		best    string
		bestSeq int64
		found   bool
	)
	for _, e := range entries {
		if e == nil {
			continue
		}
		var p struct {
			PRURL string `json:"pr_url"`
		}
		if json.Unmarshal(e.Payload, &p) != nil || p.PRURL == "" {
			continue
		}
		if !found || e.Sequence > bestSeq {
			best, bestSeq, found = p.PRURL, e.Sequence, true
		}
	}
	return best, nil
}

// appendMergeObservation appends the ONE chained merge_observation_recorded
// entry for a confirmed forge merge. It is the SOLE writer of that category
// (E45.87 / #3622): both the observe verb and the merge endpoint's observe rung
// route through it, so the payload shape cannot drift between them.
//
// It records BOTH timestamps deliberately. merged_at is WHEN THE MERGE HAPPENED
// (the forge's own value); observed_at is WHEN FISHHAWK LEARNED IT. The gap
// between them is the fact this category exists to make readable.
func (s *Server) appendMergeObservation(ctx context.Context, runID uuid.UUID, subject string, obs mergeObservation) error {
	actorKind := actorKindForSubject(subject)
	payload, _ := json.Marshal(map[string]any{
		"run_id":                    runID.String(),
		"pull_request_url":          obs.PullRequestURL,
		"pull_request_number":       obs.PullRequestNumber,
		"merge_commit_sha":          obs.MergeCommitSHA,
		"merged_at":                 obs.MergedAt,
		"observed_at":               obs.ObservedAt,
		"reconciled_after_the_fact": true,
		// E83.95 / #4222: which credential the read used, and where the URL
		// came from — additive keys.
		"credential_source":       obs.CredentialSource,
		"pull_request_url_source": obs.PullRequestURLSource,
	})
	_, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		Timestamp:    obs.observedAtTime,
		Category:     CategoryMergeObservationRecorded,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	})
	if err == nil {
		s.notifyMergeEvidence(ctx, runID)
	}
	return err
}

// prStateReaderFor resolves the forge PR reader for a run's forge FAMILY
// (E64.40 / #3151). The fallback ladder is unambiguous (binding approval
// condition 2):
//   - cfg.PRStateReader, when set, OVERRIDES everything for every family — the
//     test seam wins.
//   - a github-family run resolves ONLY through cfg.GitHub. It NEVER falls
//     through to ForgeResolver or the process registry, so registry
//     availability can never change a GitHub outcome. The explicit nil check is
//     load-bearing: a nil *githubclient.Client assigned into an interface is a
//     NON-nil interface holding a nil pointer.
//   - any other forge family resolves through cfg.ForgeResolver (defaulting to
//     forge.Get). A resolver error or a nil forge yields (nil, …), which the
//     caller turns into the 503 rung. "nil forge" here means BOTH a nil
//     interface AND a typed-nil pointer wrapped in a non-nil interface (a
//     resolver returning e.g. (*someForge)(nil) inside a non-nil forge.Forge):
//     a bare `f == nil` catches only the former and would then panic on the
//     first GetPullRequest dispatch, so isNilForge guards both — the analogue
//     of the load-bearing explicit nil check on the concrete cfg.GitHub above.
//
// It returns (nil, nil) rather than panicking when no reader is wired, so the
// caller's 503 fires instead of a nil-interface dispatch.
func (s *Server) prStateReaderFor(forgeID string) (PullRequestStateReader, error) {
	if s.cfg.PRStateReader != nil {
		return s.cfg.PRStateReader, nil
	}
	if forgeID == observationForgeGitHub {
		if s.cfg.GitHub != nil {
			return s.cfg.GitHub, nil
		}
		return nil, nil
	}
	resolver := s.cfg.ForgeResolver
	if resolver == nil {
		resolver = forge.Get
	}
	f, err := resolver(forgeID)
	if err != nil {
		return nil, err
	}
	if isNilForge(f) {
		return nil, nil
	}
	return f, nil
}

// isNilForge reports whether f is effectively nil — a nil interface OR a
// non-nil interface wrapping a typed-nil pointer. A ForgeResolver that
// returns a typed nil (e.g. (*someForge)(nil)) passes a bare `f == nil`
// check yet panics on the first method dispatch, so prStateReaderFor guards
// both, mirroring the concrete nil check on cfg.GitHub.
func isNilForge(f forge.Forge) bool {
	if f == nil {
		return true
	}
	v := reflect.ValueOf(f)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

// obsTargetReason discriminates how resolveObservationTarget classified a run's
// recorded pull request URL, so the handler picks rung 5's 400 (malformed) from
// rung 5b's 409 (mismatch) rather than collapsing the two.
type obsTargetReason int

const (
	obsTargetOK obsTargetReason = iota
	obsTargetMalformed
	obsTargetMismatch
)

const (
	observationForgeGitHub = "github"
	observationForgeGitLab = "gitlab"
)

// resolveObservationTarget derives the forge family, repository, and pull
// request number the merge-observation verb should read, plus a discriminator
// for the handler's rung selection (E64.40 / #3151). It replaces the earlier
// GitHub-only rung-5/5b resolution with a forge-FAMILY-aware one so a GitLab
// run reaches the forge read the earlier code refused before it — WITHOUT
// weakening the guard: the URL shape must match the run's forge family and the
// URL must name the run's own repository, so a github-ref run can never present
// a GitLab URL (or vice versa) and every unimplemented forge still fails closed.
//
// The resolution, all fail-closed:
//   - forgeID comes from runRow.InstallationRef: nil / empty / a bare decimal
//     (no ':') is the pre-0076 GitHub shape; "<forge>:<id>" names that forge.
//   - the run's own Repo must be owner/name (malformed otherwise).
//   - the recorded URL is classified family-AGNOSTICALLY: a /pull/<n> segment
//     is github, a /-/merge_requests/<n> (canonical) or /merge_requests/<n>
//     (legacy, binding approval condition 1) segment is gitlab. A URL matching
//     no shape is malformed.
//   - the URL's OWN family must equal the run's forge family, and the URL must
//     name the run's repository (case-insensitively — owner/project names are
//     case-preserving but case-insensitive on both forges) — otherwise it is a
//     mismatch. ANY forge id other than github/gitlab has no recognised URL
//     shape, so its runs land in mismatch: an unimplemented forge must not
//     reach the forge read.
//
// A GitLab subgroup path (group/sub/project) is a known residual, not a
// regression: run.Run.Repo is owner/name everywhere in the backend, so such a
// project cannot be represented on a run row and is unreachable by this verb
// regardless of what the URL parser tolerates.
func resolveObservationTarget(runRow *run.Run) (forgeID string, repo forge.RepoRef, number int, reason obsTargetReason) {
	forgeID = observationForgeID(runRow.InstallationRef)

	repoRef, rerr := parseRepoOwnerName(runRow.Repo)
	if rerr != nil {
		return forgeID, forge.RepoRef{}, 0, obsTargetMalformed
	}
	repo = repoRef

	prURL := ""
	if runRow.PullRequestURL != nil {
		prURL = *runRow.PullRequestURL
	}
	urlFamily, host, projectPath, num, resolved := classifyPRURL(prURL)
	if !resolved {
		return forgeID, repo, 0, obsTargetMalformed
	}
	// The URL's OWN family must equal the run's forge family. This is the sole
	// unknown-forge guard too: classifyPRURL only ever yields github/gitlab, so
	// ANY other forgeID (an unimplemented forge) has urlFamily != forgeID and
	// fails closed here — an unimplemented forge never reaches the switch below,
	// which is why the switch needs no default arm.
	if urlFamily != forgeID {
		return forgeID, repo, num, obsTargetMismatch
	}
	switch forgeID {
	case observationForgeGitHub:
		// Reuse the strict GitHub repo parser: it requires a host and exactly
		// two non-empty segments ahead of /pull/, so a nested path or a
		// host-less URL is a mismatch rather than a false match.
		urlRepo, ok := parsePRURLRepo(prURL)
		if !ok || !strings.EqualFold(urlRepo.Owner, repo.Owner) ||
			!strings.EqualFold(urlRepo.Name, repo.Name) {
			return forgeID, repo, num, obsTargetMismatch
		}
	case observationForgeGitLab:
		if host == "" || !strings.EqualFold(projectPath, runRow.Repo) {
			return forgeID, repo, num, obsTargetMismatch
		}
	}
	return forgeID, repo, num, obsTargetOK
}

// observationForgeID derives a run's forge family id from its persisted
// credential ref. nil / empty / a bare decimal (no ':') is the pre-0076 GitHub
// shape (forge.FromGitHubInstallationID); "<forge>:<id>" names that forge
// (webhook/gitlab.go's "gitlab:<project_id>").
func observationForgeID(ref *string) string {
	if ref == nil || *ref == "" {
		return observationForgeGitHub
	}
	if i := strings.Index(*ref, ":"); i >= 0 {
		return (*ref)[:i]
	}
	return observationForgeGitHub
}

// classifyPRURL classifies a recorded pull request URL family-AGNOSTICALLY,
// returning the forge family its SHAPE implies, its host, the project path
// ahead of the identifying segment, and the pull/merge request number. resolved
// is false only when the URL parses to no recognised (project, number) shape at
// all — the caller reads that as MALFORMED, while a shape that resolves under a
// DIFFERENT family than the run's is a MISMATCH.
//
// The gitlab CANONICAL /-/merge_requests/ shape is checked BEFORE the legacy
// /merge_requests/ shape, so a canonical URL is never mis-split on the
// /merge_requests/ substring its own /-/ separator contains.
func classifyPRURL(prURL string) (family, host, projectPath string, number int, resolved bool) {
	u, err := url.Parse(prURL)
	if err != nil {
		return "", "", "", 0, false
	}
	host = u.Host
	path := u.Path
	if idx := strings.LastIndex(path, "/-/merge_requests/"); idx >= 0 {
		if n := trailingPRNumber(path[idx+len("/-/merge_requests/"):]); n > 0 {
			return observationForgeGitLab, host, strings.Trim(path[:idx], "/"), n, true
		}
	}
	if idx := strings.LastIndex(path, "/pull/"); idx >= 0 {
		if n := trailingPRNumber(path[idx+len("/pull/"):]); n > 0 {
			return observationForgeGitHub, host, strings.Trim(path[:idx], "/"), n, true
		}
	}
	if idx := strings.LastIndex(path, "/merge_requests/"); idx >= 0 {
		if n := trailingPRNumber(path[idx+len("/merge_requests/"):]); n > 0 {
			return observationForgeGitLab, host, strings.Trim(path[:idx], "/"), n, true
		}
	}
	return "", host, "", 0, false
}

// trailingPRNumber parses the positive integer at the head of tail, trimming
// any trailing path/query/fragment (e.g. "/files", "#note"). Returns 0 when
// tail carries no positive integer, mirroring parsePRNumberFromURL's contract.
func trailingPRNumber(tail string) int {
	if cut := strings.IndexAny(tail, "/?#"); cut >= 0 {
		tail = tail[:cut]
	}
	n, err := strconv.Atoi(tail)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// parsePRURLRepo extracts the {owner}/{name} pair a GitHub-style pull request
// URL names — the repository the URL CLAIMS, as opposed to runRow.Repo, which
// is the repository the forge read is actually scoped to. resolveObservationTarget's
// github branch compares the two.
//
// It deliberately does NOT reuse parsePRNumberFromURL's substring scan: that
// one answers "is there a trailing number" and is free to fail open, while this
// one feeds a refusal and must be strict about SHAPE. So the URL is parsed as a
// URL (a host is required) and the path ahead of /pull/ must be exactly two
// non-empty segments. Returns ok=false on anything else; the caller treats that
// as a mismatch rather than trying to interpret it.
func parsePRURLRepo(prURL string) (forge.RepoRef, bool) {
	u, err := url.Parse(prURL)
	if err != nil || u.Host == "" {
		return forge.RepoRef{}, false
	}
	idx := strings.LastIndex(u.Path, "/pull/")
	if idx < 0 {
		return forge.RepoRef{}, false
	}
	segs := strings.Split(strings.Trim(u.Path[:idx], "/"), "/")
	if len(segs) != 2 || segs[0] == "" || segs[1] == "" {
		return forge.RepoRef{}, false
	}
	return forge.RepoRef{Owner: segs[0], Name: segs[1]}, true
}

// mergeObservationScope resolves the forge credential scope for the run's PR
// read, preferring the ADR-057 / ADR-058 forge-neutral InstallationRef and
// falling back to the GitHub installation id — the same ladder the sibling
// forge reads in this package use. A run carrying neither yields the zero
// scope, which the reader rejects; that surfaces as the forge-unavailable rung
// rather than a silent unauthenticated read. (The observe verb alone may
// replace a zero scope with the repository-installation fallback — see
// resolveObservationCredential; this function never does.)
func mergeObservationScope(runRow *run.Run) forge.CredentialScope {
	if runRow.InstallationRef != nil && *runRow.InstallationRef != "" {
		return forge.FromRef(*runRow.InstallationRef)
	}
	if runRow.InstallationID != nil && *runRow.InstallationID != 0 {
		return forge.FromGitHubInstallationID(*runRow.InstallationID)
	}
	return forge.CredentialScope{}
}
