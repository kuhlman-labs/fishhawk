package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

type signerFixture struct {
	*signerWait
	mc  *manualClock
	fu  *fakeUploader
	key *upload.IssuedKey
	log *strings.Builder
	cfg config
}

func signerTestWait(t *testing.T) *signerFixture {
	t.Helper()
	mc := &manualClock{t: time.Now()}
	fu := newFakeUploader(t)
	fu.credentialNow = mc.now
	fu.runState = func(ctx context.Context, id string) (string, error) {
		deadline, ok := ctx.Deadline()
		if id != "run" || !ok || time.Until(deadline) > 5*time.Second {
			t.Fatal("wrong run or unbounded read")
		}
		return "running", nil
	}
	key, err := fu.IssueKey(t.Context(), "run", 0)
	if err != nil {
		t.Fatal(err)
	}
	log := new(strings.Builder)
	tee := newProgressTee(io.Discard, fu, "run", "stage", "token", log)
	tee.now = mc.now
	s := newSignerWait(tee, fu)
	s.sleep = func(_ context.Context, d time.Duration) bool {
		if mc.now().Sub(s.start) > 2*time.Hour {
			t.Fatal("wait continued past two hours")
		}
		mc.advance(d)
		return true
	}
	s.probe = func(context.Context, config, time.Duration) signerResult { return signerUnavailable }
	return &signerFixture{s, mc, fu, key, log, config{runID: "run", signer: s}}
}

// Charge the full handoff costs on the manual clock without a wall-time delay.
type slowSignerIssuer struct {
	uploadClient
	mc *manualClock
}

func (u slowSignerIssuer) IssueKey(ctx context.Context, id string, ttl time.Duration) (*upload.IssuedKey, error) {
	u.mc.advance(15 * time.Second)
	return u.uploadClient.IssueKey(ctx, id, ttl)
}

func TestSignerWait_Limits(t *testing.T) {
	t.Run("slow exit", func(t *testing.T) {
		f := signerTestWait(t)
		f.tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
		start := f.mc.now()
		f.key.ExpiresAt = start.Add(3 * time.Hour)
		f.client = slowSignerIssuer{f.fu, f.mc}
		f.fu.runState = func(context.Context, string) (string, error) {
			if f.mc.now().Sub(start) >= 119*time.Minute {
				f.mc.advance(5 * time.Second)
			}
			return "running", nil
		}
		f.fu.progressHook = func(a upload.ReportStageProgressArgs) {
			if strings.Contains(a.LastEvent, "two-hour limit") {
				f.mc.advance(40 * time.Second)
			}
		}
		if err := f.beforeMint(t.Context(), f.cfg, f.key); err != nil {
			t.Fatal(err)
		}
		if elapsed := f.mc.now().Sub(start); elapsed != 2*time.Hour {
			t.Fatalf("slow handoff at %v, want two hours (runner/cmd/fishhawk-runner/README.md)", elapsed)
		}
	})

	for _, tc := range []struct {
		name, reason string
		want         time.Duration
	}{
		{"two hours", "two-hour limit", 119 * time.Minute},
		{"parent", "parent deadline", 11 * time.Minute},
		{"lost progress", "progress acknowledgement limit", 39 * time.Minute},
		{"no acknowledgement", "no confirmed progress window", 0},
		{"renewal failed", "upload key limit", 25 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := signerTestWait(t)
			ctx := t.Context()
			start := f.mc.now()
			if tc.name == "parent" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, start.Add(17*time.Minute))
				defer cancel()
			}
			if tc.name != "no acknowledgement" {
				f.tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
			}
			if tc.name == "lost progress" {
				f.fu.progressErr = errors.New("offline")
			}
			if tc.name == "renewal failed" {
				f.fu.issueErrAfterN = 1
			}
			var probes, posts []time.Duration
			f.fu.progressHook = func(a upload.ReportStageProgressArgs) {
				if a.LastEvent == signerWaiting {
					posts = append(posts, f.mc.now().Sub(start))
				}
			}
			f.probe = func(context.Context, config, time.Duration) signerResult {
				elapsed := f.mc.now().Sub(start)
				if elapsed > tc.want {
					t.Fatalf("probe beyond %s at %v (update runner/cmd/fishhawk-runner/README.md)", tc.reason, elapsed)
				}
				probes = append(probes, elapsed)
				if tc.name == "two hours" {
					f.mc.advance(10 * time.Second)
				}
				return signerUnavailable
			}
			err := f.beforeMint(ctx, f.cfg, f.key)
			if elapsed := f.mc.now().Sub(start); elapsed != tc.want || !strings.Contains(f.log.String(), tc.reason) {
				t.Fatalf("handoff at %v want %v, reason %s want %s", elapsed, tc.want, f.limit, tc.reason)
			}
			if tc.name == "renewal failed" {
				if err == nil || !strings.Contains(err.Error(), "upload key renewal failed") {
					t.Fatalf("handoff without key headroom: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "two hours" {
				// Ten seconds spent in each probe, then a full minute (five after ten minutes).
				if len(probes) != 30 || probes[1] != 70*time.Second || probes[9] != 630*time.Second || probes[10] != 940*time.Second {
					t.Fatalf("probe starts %v; update runner/cmd/fishhawk-runner/README.md if changing cadence", probes)
				}
				if len(posts) != 119 || posts[0] != 10*time.Second {
					t.Fatalf("waiting reports %v", posts)
				}
				for i := 1; i < len(posts); i++ {
					if posts[i]-posts[i-1] > time.Minute {
						t.Fatalf("progress gap %v", posts[i]-posts[i-1])
					}
				}
				// The same config copied into a second ship must stay spent.
				if err := f.beforeMint(ctx, f.cfg, f.key); err != nil || len(probes) != 30 {
					t.Fatalf("second ship reset budget: %v %d", err, len(probes))
				}
			}
			if f.key.ExpiresAt.Sub(f.mc.now()) < 5*time.Minute {
				t.Fatal("no handoff headroom")
			}
			if err := f.beforeCommit(ctx, f.cfg, f.key, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("transient renewal failure", func(t *testing.T) {
		f := signerTestWait(t)
		f.tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
		start := f.mc.now()
		f.fu.issueErrAfterN = 1
		f.fu.progressHook = func(upload.ReportStageProgressArgs) {
			if f.fu.gotIssueCount == 2 {
				f.fu.issueErrAfterN = 0
			}
		}
		f.probe = func(context.Context, config, time.Duration) signerResult {
			if f.mc.now().Sub(start) >= 30*time.Minute {
				if got := f.key.IssuedAt.Sub(start); got != 25*time.Minute {
					t.Fatalf("key renewed at %v, want one minute after failure (runner/cmd/fishhawk-runner/README.md)", got)
				}
				return signerReady
			}
			return signerUnavailable
		}
		if err := f.beforeMint(t.Context(), f.cfg, f.key); err != nil {
			t.Fatal(err)
		}
		if elapsed := f.mc.now().Sub(start); elapsed != 30*time.Minute || f.fu.gotIssueCount != 4 || f.limit != "" {
			t.Fatalf("handoff at %v, key issues %d, limit %q", elapsed, f.fu.gotIssueCount, f.limit)
		}
	})
	t.Run("hung then refused", func(t *testing.T) {
		f := signerTestWait(t)
		f.tee.reportEvent(stagePhaseSnapshot{}, "gate")
		start := f.mc.now()
		var attempts int
		f.probe = func(context.Context, config, time.Duration) signerResult {
			attempts++
			switch attempts {
			case 1:
				f.mc.advance(15 * time.Second)
				return signerTimedOut
			case 2:
				if f.mc.now().Sub(start) != 5*time.Minute+15*time.Second {
					t.Fatal("prompt retried too soon")
				}
			}
			return signerUnavailable
		}
		if err := f.beforeMint(t.Context(), f.cfg, f.key); err != nil || attempts < 2 {
			t.Fatalf("last prompt refusal should hand off: %v", err)
		}
	})
	t.Run("no key headroom", func(t *testing.T) {
		f := signerTestWait(t)
		f.key.ExpiresAt = f.mc.now().Add(time.Minute)
		f.fu.issueErrAfterN = 1
		if err := f.beforeMint(t.Context(), f.cfg, f.key); err == nil || !strings.Contains(err.Error(), "upload key renewal failed") {
			t.Fatalf("expired key: %v", err)
		}
	})
}

func TestSignerWait_RunState(t *testing.T) {
	for _, mode := range []string{"missing", "error", "empty", "unrecognized", "earlier good", "final unknown"} {
		t.Run(mode, func(t *testing.T) {
			f := signerTestWait(t)
			f.tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
			var reads int
			f.fu.runState = func(context.Context, string) (string, error) {
				reads++
				switch mode {
				case "error":
					return "running", errors.New("offline")
				case "empty":
					return "", nil
				case "earlier good":
					if reads == 1 {
						return "running", nil
					}
				case "final unknown":
					if f.fu.instTokenCalls == 0 {
						return "running", nil
					}
				}
				return "future_state", nil
			}
			if mode == "missing" {
				f.reader = nil
			}
			start := f.mc.now()
			call := func(ctx context.Context) (string, error) { return mintImplementToken(ctx, f.cfg, f.fu, f.key, f.log) }
			err := f.beforeMint(t.Context(), f.cfg, f.key)
			if err == nil {
				token, merr := call(t.Context())
				if merr != nil {
					t.Fatal(merr)
				}
				err = f.beforeCommit(t.Context(), f.cfg, f.key, call, &token, new(time.Time))
			}
			wantMints := 0
			if mode == "final unknown" {
				wantMints = 1
			}
			if err == nil || !strings.Contains(err.Error(), "run state unknown") || f.fu.instTokenCalls != wantMints || f.mc.now().Sub(start) != 119*time.Minute {
				t.Fatalf("uncertain cutoff: err=%v mints=%d elapsed=%v", err, f.fu.instTokenCalls, f.mc.now().Sub(start))
			}
			if mode != "missing" && (reads < 239 || reads > 240) {
				t.Fatalf("read count %d", reads)
			}
		})
	}
	t.Run("remint after failed final read", func(t *testing.T) {
		f := signerTestWait(t)
		f.tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
		var reads, probes int
		f.fu.runState = func(context.Context, string) (string, error) {
			reads++
			if reads == 1 || (f.fu.instTokenCalls == 1 && reads == 5) {
				return "", errors.New("temporary")
			}
			return "running", nil
		}
		f.probe = func(context.Context, config, time.Duration) signerResult {
			probes++
			if probes == 1 {
				return signerUnavailable
			}
			return signerReady
		}
		f.fu.instTokenSeq = []string{"stale", "fresh"}
		f.fu.freshKeyPerIssue = true
		call := func(ctx context.Context) (string, error) { return mintImplementToken(ctx, f.cfg, f.fu, f.key, f.log) }
		if err := f.beforeMint(t.Context(), f.cfg, f.key); err != nil {
			t.Fatal(err)
		}
		token, err := call(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := f.beforeCommit(t.Context(), f.cfg, f.key, call, &token, new(time.Time)); err != nil {
			t.Fatal(err)
		}
		if token != "fresh" || f.fu.instTokenCalls != 2 || f.fu.gotIssueCount != 3 || reads != 7 || probes != 2 || !strings.Contains(f.log.String(), signerStateWaiting) {
			t.Fatalf("token %q mints %d keys %d reads %d probes %d", token, f.fu.instTokenCalls, f.fu.gotIssueCount, reads, probes)
		}
	})
	t.Run("remint failed", func(t *testing.T) {
		f := signerTestWait(t)
		f.waited = true
		f.start = f.mc.now()
		f.tee.reportPhase(stagePhaseSnapshot{Phase: stagePhaseGate})
		reads := 0
		f.fu.runState = func(context.Context, string) (string, error) {
			reads++
			if reads == 1 {
				return "", errors.New("transient")
			}
			return "running", nil
		}
		token := "expired"
		mintErr := errors.New("mint unavailable")
		err := f.beforeCommit(t.Context(), f.cfg, f.key, func(context.Context) (string, error) {
			if token != "" {
				t.Fatal("old token retained")
			}
			return "", mintErr
		}, &token, new(time.Time))
		if !errors.Is(err, mintErr) || reads != 2 {
			t.Fatalf("failed remint: %v reads %d", err, reads)
		}
	})
	t.Run("blocked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signerTestWait(t)
			f.fu.runState = func(ctx context.Context, _ string) (string, error) { <-ctx.Done(); return "", ctx.Err() }
			start := time.Now()
			if ok, err := f.read(t.Context()); ok || err != nil || time.Since(start) != 5*time.Second {
				t.Fatalf("blocked read: %v %v %v", ok, err, time.Since(start))
			}
		})
	})
	t.Run("all stop drains", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v0/runs/run" {
				t.Error(r.URL.Path)
			}
			_, _ = io.WriteString(w, `{"state":"running","all_stop":true}`)
		}))
		defer srv.Close()
		f := signerTestWait(t)
		f.reader = &upload.Client{BaseURL: srv.URL, HTTP: srv.Client()}
		if err := f.beforeMint(t.Context(), f.cfg, f.key); err != nil {
			t.Fatal(err)
		}
		if err := f.beforeCommit(t.Context(), f.cfg, f.key, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	})
}
