package main

// Amendment-pending park (#5412). A standalone implement stage whose agent
// phase ends with a mid-stage scope amendment still pending is PARKED at
// awaiting_scope_decision instead of being gated, pushed or failed: the runner
// skips the committed gates, pins the working tree at
// refs/fishhawk/checkpoints/<run>/<stage>-amendment-park-<n>, uploads the trace
// bundle with the signed amendment_park_pending manifest flag (the backend
// holds the stage running), then POSTs /pull-request outcome amendment_park
// signed with the key the #1182 reissue refreshed. See README.md
// "Amendment-pending park (#5412)".

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// amendmentParkOutcome is what parkForPendingAmendment observed.
type amendmentParkOutcome int

const (
	// amendParkParked: the backend parked (or had already parked) the stage.
	amendParkParked amendmentParkOutcome = iota
	// amendParkNotPending: 409 amendment_park_not_pending — every amendment
	// the runner saw pending was decided before the report landed. The stage
	// is still running (the flagged trace held it).
	amendParkNotPending
	// amendParkRefused: any other POSITIVE refusal (a 4xx answer other than
	// amendment_park_lost). The stage is still running.
	amendParkRefused
	// amendParkLost: 409 amendment_park_lost — the stage left running before
	// the park landed. A failure report would target a stage that is no
	// longer running, so none is sent.
	amendParkLost
	// amendParkIndeterminate: a transport error, an exhausted 5xx or a
	// cancelled context. The park may have landed (a lost response), so no
	// failure report is sent; the held-stage SLA and reaper backstop applies.
	amendParkIndeterminate
)

func (o amendmentParkOutcome) String() string {
	switch o {
	case amendParkParked:
		return "parked"
	case amendParkNotPending:
		return "not_pending"
	case amendParkRefused:
		return "refused"
	case amendParkLost:
		return "lost"
	}
	return "indeterminate"
}

// amendmentParkEligible reports whether this pass may park for a pending
// scope amendment. It mirrors run()'s willOpenPR (a standalone implement
// stage: not --no-pr, not a decomposed child, not a fix-up pass), excludes the
// deterministic fix-up apply path, and requires the backend to have advertised
// supports_amendment_park on the prompt response, so a new runner never sets
// the manifest flag against a backend that would ignore it.
func amendmentParkEligible(cfg config, stageType string, appliedFixup, backendSupports bool) bool {
	return stageType == "implement" && !cfg.noPR && cfg.decomposedFromRunID == "" &&
		!cfg.fixup && !appliedFixup && backendSupports
}

// amendmentParkPin is the fail-open checkpoint of the parked working tree.
// Both fields are empty when the pin was skipped or failed.
type amendmentParkPin struct {
	ref, sha string
}

// pinAmendmentParkTree pins the working tree through the agentKillCheckpointPin
// seam with the amendment-park kind. FAIL-OPEN: a skip (clean tree, unborn
// HEAD) or a git failure logs and returns the zero pin; the park report then
// omits the checkpoint fields. On a pin it returns the trace event so the pin
// rides the bundle.
func pinAmendmentParkTree(ctx context.Context, cfg config, logSink io.Writer) (amendmentParkPin, *agent.Event) {
	repoDir := cfg.workingDir
	if repoDir == "" {
		repoDir = "."
	}
	pinCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentKillCheckpointTimeout)
	defer cancel()
	pin, pinned, err := agentKillCheckpointPin(pinCtx, repoDir, cfg.runID, cfg.stageID, checkpointAmendmentParkKind)
	if err != nil || !pinned {
		detail := "not pinned"
		if err != nil {
			detail = err.Error()
		}
		_, _ = fmt.Fprintf(logSink,
			`{"event":"amendment_park_checkpoint_skipped","run_id":%q,"stage_id":%q,"detail":%q}`+"\n",
			cfg.runID, cfg.stageID, detail)
		return amendmentParkPin{}, nil
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"amendment_park_checkpoint_pinned","run_id":%q,"stage_id":%q,"ref":%q,"commit_sha":%q}`+"\n",
		cfg.runID, cfg.stageID, pin.ref, pin.commitSHA)
	ev := agent.Event{
		Kind:      "amendment_park_checkpoint_pinned",
		Timestamp: time.Now(),
		Payload: agent.MakePayload(map[string]string{
			"run_id":     cfg.runID,
			"stage_id":   cfg.stageID,
			"ref":        pin.ref,
			"commit_sha": pin.commitSHA,
			"tree_sha":   pin.treeSHA,
			"parent_sha": pin.parentSHA,
		}),
	}
	return amendmentParkPin{ref: pin.ref, sha: pin.commitSHA}, &ev
}

// pendingAmendmentIDs returns the ids of the given amendments, in order.
func pendingAmendmentIDs(pending []upload.ScopeAmendment) []string {
	ids := make([]string, 0, len(pending))
	for _, a := range pending {
		ids = append(ids, a.ID)
	}
	return ids
}

// shipPullRequest4xx matches the generic status error ShipPullRequest returns
// for a 4xx answer ("upload: ship pull-request: 4xx: ..."): a POSITIVE refusal,
// as opposed to a transport error or an exhausted 5xx.
var shipPullRequest4xx = regexp.MustCompile(`upload: ship pull-request: 4\d\d: `)

// classifyAmendmentParkErr maps a ShipPullRequest error on the park report to
// its outcome. Only a positive refusal may be followed by a failure report.
func classifyAmendmentParkErr(err error) amendmentParkOutcome {
	switch {
	case err == nil:
		return amendParkParked
	case errors.Is(err, upload.ErrAmendmentParkNotPending):
		return amendParkNotPending
	case strings.Contains(err.Error(), "amendment_park_lost"):
		return amendParkLost
	case errors.Is(err, upload.ErrPullRequestInvalid), errors.Is(err, upload.ErrSignatureRejected),
		errors.Is(err, upload.ErrNotFound), shipPullRequest4xx.MatchString(err.Error()):
		return amendParkRefused
	}
	return amendParkIndeterminate
}

// parkForPendingAmendment sends the signed /pull-request amendment_park report.
// issued must be the key the #1182 reissue refreshed at the top of the
// terminal-upload block. It returns the outcome and the report error.
func parkForPendingAmendment(ctx context.Context, client uploadClient, cfg config, issued *upload.IssuedKey, pending []upload.ScopeAmendment, pin amendmentParkPin, logSink io.Writer) (amendmentParkOutcome, error) {
	if client == nil || issued == nil {
		return amendParkIndeterminate, errors.New("amendment park: no upload client or signing key")
	}
	_, err := client.ShipPullRequest(ctx, upload.ShipPullRequestArgs{
		RunID:               cfg.runID,
		StageID:             cfg.stageID,
		PrivateKey:          issued.PrivateKey,
		Outcome:             upload.OutcomeAmendmentPark,
		PendingAmendmentIDs: pendingAmendmentIDs(pending),
		CheckpointRef:       pin.ref,
		CheckpointSHA:       pin.sha,
	})
	outcome := classifyAmendmentParkErr(err)
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":"amendment_park_reported","run_id":%q,"stage_id":%q,"outcome":%q,"amendment_ids":%q,"detail":%q}`+"\n",
		cfg.runID, cfg.stageID, outcome.String(), strings.Join(pendingAmendmentIDs(pending), ","), detail)
	return outcome, err
}

// amendmentWaitExpiredReason is the category-C reason a wait-expired pass that
// does not park carries (#5412).
func amendmentWaitExpiredReason(res agent.Result) string {
	if res.FailureReason != "" {
		return res.FailureReason
	}
	return "agent exceeded the sanctioned scope-amendment wait-poll bound"
}
