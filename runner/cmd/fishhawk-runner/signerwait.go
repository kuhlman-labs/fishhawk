package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

const (
	signerWarning      = "Signer unavailable before verification. Unlock or restart the signer."
	signerProgramHint  = "Name the signing program in your global Git config"
	signerWaiting      = "Waiting for the commit signer. Unlock or restart the signer."
	signerStateWaiting = "Waiting for confirmation of run state before committing."
	signerWaitLimit    = 2 * time.Hour
	signerReadBudget   = 5 * time.Second
	signerReportBudget = 2 * (mcpTokenRefreshTimeout + progressReportTimeout)
	signerRenewBudget  = 15 * time.Second
	signerHandoff      = 5 * time.Minute
	// Reserve the cutoff read, the ordered exit report and the unconditional
	// terminal-key refresh. Their combined worst case is one minute.
	signerExitBudget = signerReadBudget + signerReportBudget + signerRenewBudget
)

var (
	errSignerCancelled    = errors.New("run cancelled while waiting for the commit signer")
	errSignerNoAnswer     = errors.New("commit signer didn't answer. Nothing was committed. Unlock or restart the signer. " + signerProgramHint)
	errSignerStateUnknown = errors.New("run state unknown at the signer wait limit. No commit was attempted")
)

// One per stage, owned by the stage goroutine. In particular a base-rebase
// retry inherits both the absolute cutoff and the final-read obligation.
type signerWait struct {
	tee    *progressTee
	client uploadClient
	reader runStateClient
	probe  func(context.Context, config, time.Duration) signerResult
	sleep  func(context.Context, time.Duration) bool

	checked bool
	start   time.Time
	waited  bool
	limit   string
}

var newSignerWait = func(tee *progressTee, client uploadClient) *signerWait {
	reader, _ := client.(runStateClient)
	return &signerWait{tee: tee, client: client, reader: reader, probe: probeSigner, sleep: sleepCtx}
}

func (s *signerWait) status(event string, publish bool) {
	_, _ = fmt.Fprintf(s.tee.diag, `{"event":"commit_signer","run_id":%q,"stage_id":%q,"last_event":%q}`+"\n",
		s.tee.runID, s.tee.stageID, event)
	if publish {
		s.tee.reportEvent(s.tee.phases.snapshot(), event)
	}
}

func (s *signerWait) beforeVerify(ctx context.Context, cfg config) {
	if s == nil || s.checked {
		return
	}
	s.checked = true
	rctx, cancel := context.WithTimeout(ctx, signerReadBudget)
	ignored := gitops.IgnoredSignerSettings(rctx, cfg.workingDir)
	cancel()
	for _, name := range ignored {
		_, _ = fmt.Fprintf(s.tee.diag, "Repository setting %s ignored. "+signerProgramHint+".\n", name)
	}
	if s.probe(ctx, cfg, signerProbeBudget) != signerReady && ctx.Err() == nil {
		s.tee.warning = signerWarning
		s.status(signerWarning, true)
	}
}

func (s *signerWait) afterVerify() {
	if s != nil && s.tee.warning != "" {
		s.tee.warning = ""
		s.tee.reportPhase(s.tee.phases.snapshot())
	}
}

// The holder expires after 45 minutes of inactivity. Only a POST that
// actually landed buys more time. Leave five minutes for the handoff.
func (s *signerWait) cutoff(ctx context.Context) (time.Time, string) {
	end, reason := s.start.Add(signerWaitLimit), "two-hour limit"
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-signerHandoff).Before(end) {
		end, reason = deadline.Add(-signerHandoff), "parent deadline"
	}
	ack := s.tee.acknowledged()
	if ack.IsZero() {
		return s.start, "no confirmed progress window"
	}
	if window := ack.Add(40 * time.Minute); window.Before(end) {
		return window, "progress acknowledgement limit"
	}
	return end, reason
}

func (s *signerWait) read(ctx context.Context) (bool, error) {
	if s.reader == nil {
		return false, nil
	}
	rctx, cancel := context.WithTimeout(ctx, signerReadBudget)
	defer cancel()
	state, err := s.reader.RunState(rctx, s.tee.runID)
	if err != nil || rctx.Err() == context.DeadlineExceeded {
		return false, ctx.Err()
	}
	switch state {
	case runStateCancelled:
		return false, errSignerCancelled
	case "pending", "running", "succeeded", "failed":
		// A failed review may still require a PR (#877). An all-stop
		// drains running stages (ADR-151 D5).
		return true, nil
	default:
		return false, nil
	}
}

func (s *signerWait) renew(ctx context.Context, cfg config, key *upload.IssuedKey) bool {
	rctx, cancel := context.WithTimeout(ctx, signerRenewBudget)
	defer cancel()
	fresh := reissueSigningKeyForTerminalUpload(rctx, s.client, cfg, s.tee.diag, key)
	if fresh == key {
		return false
	}
	// run()'s failure report must see the same key as the mint and PR.
	*key = *fresh
	return key.ExpiresAt.After(s.tee.now().Add(signerHandoff))
}

func (s *signerWait) beforeMint(ctx context.Context, cfg config, key *upload.IssuedKey) error {
	if s == nil {
		return nil
	}
	now := s.tee.now()
	if s.start.IsZero() {
		s.start = now
	}
	// Progress limits retries only. Always check after the gate, even if
	// the last acknowledgement expired during verification.
	budget := min(signerProbeBudget, s.start.Add(signerWaitLimit).Sub(now))
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, deadline.Sub(now))
	}
	result := signerUnavailable
	if s.limit == "" && budget > 0 {
		result = s.probe(ctx, cfg, budget)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if result == signerReady && !s.waited {
		return nil
	}
	s.waited = true
	return s.wait(ctx, cfg, key, result, false)
}

func (s *signerWait) nextProbe(result signerResult) time.Time {
	now := s.tee.now()
	if result == signerTimedOut || now.Sub(s.start) >= 10*time.Minute {
		return now.Add(5 * time.Minute)
	}
	return now.Add(time.Minute)
}

// wait runs only between the trace and the real commit. All paths out
// toward a mint require a current run read, including a prompt refusal at
// cutoff. A failed post-mint read re-enters here in state-only mode.
func (s *signerWait) wait(ctx context.Context, cfg config, key *upload.IssuedKey, result signerResult, retryRead bool) error {
	nextProbe := s.nextProbe(result)
	renewAt := key.ExpiresAt.Add(-signerHandoff - time.Minute)
	var nextRead, nextReport time.Time
	if retryRead {
		nextRead = s.tee.now().Add(30 * time.Second)
	}
	known := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := s.tee.now()
		end, reason := s.cutoff(ctx)
		// Keep a read in reserve. Once a limit is reached, no later
		// acknowledgement, remint or second ship can reopen the wait.
		stop := end.Add(-signerExitBudget)
		if !now.Before(stop) && s.limit == "" {
			s.limit = reason
		}
		if s.limit != "" || !now.Before(nextRead) {
			var err error
			known, err = s.read(ctx)
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			now = s.tee.now()
			nextRead = now.Add(30 * time.Second)
			if s.limit != "" || (known && result == signerReady) {
				break
			}
			if !now.Before(stop) {
				continue
			}
		}

		// Renew before a slow progress send can eat the key's headroom.
		if !now.Before(renewAt) && stop.Sub(now) >= signerRenewBudget {
			s.renew(ctx, cfg, key)
			// A failed renewal leaves the old key in place. Retry one
			// minute later, at the start of its handoff reserve.
			renewAt = key.ExpiresAt.Add(-signerHandoff)
			now = s.tee.now()
			if !renewAt.After(now) {
				s.limit = "upload key limit"
			} else if renewAt.Sub(now) > time.Minute {
				renewAt = renewAt.Add(-time.Minute)
			}
			continue
		}
		if !now.Before(nextReport) {
			msg := signerWaiting
			if !known {
				msg = signerStateWaiting
			}
			nextReport = now.Add(time.Minute)
			s.status(msg, stop.Sub(now) >= signerReportBudget)
			continue
		}
		if result != signerReady && !now.Before(nextProbe) {
			if stop.Sub(now) >= signerProbeBudget {
				result = s.probe(ctx, cfg, signerProbeBudget)
				nextProbe = s.nextProbe(result)
				if result == signerReady {
					nextRead = time.Time{}
				}
				continue
			}
			nextProbe = stop
		}
		wake := stop
		for _, at := range []time.Time{nextReport, nextRead, renewAt, nextProbe} {
			if at.After(now) && at.Before(wake) {
				wake = at
			}
		}
		if !s.sleep(ctx, wake.Sub(now)) {
			return ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	end, _ := s.cutoff(ctx)
	publish := end.Sub(s.tee.now()) >= signerReportBudget+signerRenewBudget
	if s.limit != "" {
		s.status("Signer wait ended: "+s.limit+".", publish)
		if result == signerTimedOut {
			return errSignerNoAnswer
		}
		if !known {
			return errSignerStateUnknown
		}
	} else {
		s.status("Signer ready. Preparing the commit.", publish)
	}
	// Always refresh at handoff, even with ample TTL: a strict re-verify
	// may still run after the commit. Preserve #1182's usable-key fallback.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !s.renew(ctx, cfg, key) {
		s.limit = "upload key limit"
		s.status("Signer wait ended: upload key renewal failed.", false)
		if !key.ExpiresAt.After(s.tee.now().Add(signerHandoff)) {
			return errors.New("upload key renewal failed. No commit was attempted")
		}
	}
	return ctx.Err()
}

// Recheck after preparation and mint. An uncertain read invalidates the
// token. Retry only the credential handoff, never the one-shot preparation.
func (s *signerWait) beforeCommit(ctx context.Context, cfg config, key *upload.IssuedKey, remint func(context.Context) (string, error), token *string, heldSince *time.Time) error {
	if s == nil || !s.waited {
		return nil
	}
	for {
		known, err := s.read(ctx)
		if err != nil {
			return err
		}
		if known {
			return ctx.Err()
		}
		*token = ""
		end, _ := s.cutoff(ctx)
		if s.limit != "" || !s.tee.now().Before(end.Add(-signerExitBudget)) {
			s.status(errSignerStateUnknown.Error(), false)
			return errSignerStateUnknown
		}
		if err := s.wait(ctx, cfg, key, signerReady, true); err != nil {
			return err
		}
		*token, err = remint(ctx)
		if err != nil {
			return err
		}
		*heldSince = runnerNow()
	}
}
