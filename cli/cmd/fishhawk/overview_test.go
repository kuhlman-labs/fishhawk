//go:build linux || darwin

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kuhlman-labs/fishhawk/credstore"
)

// Re-enter main with real descriptors. The extra pipe reports readiness
// only after the signal subscription for the wait has been installed.
func TestOverviewChild(t *testing.T) {
	mode := os.Getenv("OVERVIEW_CHILD")
	if mode == "" {
		return
	}
	if mode == "before-write" {
		// Synchronize a real SIGINT after the reads join, while the watch
		// channel still owns the signal and before the write handoff.
		overviewNow = func() time.Time {
			observed := make(chan os.Signal, 1)
			signal.Notify(observed, os.Interrupt)
			defer signal.Stop(observed)
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			<-observed
			return time.Now()
		}
	}
	oldWait := overviewWait
	ready := os.NewFile(3, "ready")
	overviewWait = func(signals chan os.Signal, d time.Duration) bool {
		switch mode {
		case "refresh-next":
			backend := os.Getenv("FISHHAWK_BACKEND_URL")
			if err := credstore.Store(backend, cliExpiringRefreshable(backend+"/token")); err != nil {
				t.Fatal(err)
			}
			return true
		case "next":
			return true
		}
		if _, err := ready.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		return oldWait(signals, d)
	}
	os.Args = append([]string{"fishhawk"}, strings.Fields(os.Getenv("OVERVIEW_ARGS"))...)
	main()
}

func overviewPipe(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })
	return r, w
}

type overviewChild struct {
	cmd    *exec.Cmd
	ready  *os.File
	stderr bytes.Buffer
	done   chan struct{}
}

func startOverview(t *testing.T, stdout *os.File, mode, args string) *overviewChild {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), overviewBound)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOverviewChild$")
	cmd.Env = append(os.Environ(), "OVERVIEW_CHILD="+mode, "OVERVIEW_ARGS="+args, "GORACE=atexit_sleep_ms=0", "TZ=UTC")
	ready, send := overviewPipe(t)
	stdin, _ := overviewPipe(t) // Leave the writer open and idle.
	c := &overviewChild{cmd: cmd, ready: ready, done: make(chan struct{})}
	cmd.ExtraFiles = []*os.File{send}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &c.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stdout.Close()
	send.Close()
	go func() { _ = cmd.Wait(); close(c.done) }()
	t.Cleanup(func() { cancel(); <-c.done })
	return c
}

func (c *overviewChild) signal(t *testing.T, sig os.Signal) {
	t.Helper()
	if err := c.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

func (c *overviewChild) interruptWait(t *testing.T, sig os.Signal) {
	t.Helper()
	if _, err := io.ReadFull(c.ready, make([]byte, 1)); err != nil {
		t.Fatalf("did not reach wait: %v", err)
	}
	c.signal(t, sig)
}

func (c *overviewChild) finish(t *testing.T, want int) {
	t.Helper()
	<-c.done
	status := c.cmd.ProcessState.Sys().(syscall.WaitStatus)
	code := status.ExitStatus()
	if status.Signaled() {
		code = 128 + int(status.Signal())
	}
	diag := ""
	if want == 1 {
		diag = "fishhawk: cannot write overview to stdout\n"
	}
	if code != want || c.stderr.String() != diag {
		t.Errorf("status=%d want %d stderr=%q", code, want, c.stderr.String())
	}
}

func readOverviewOutput(t *testing.T, r *os.File) string {
	t.Helper()
	data, err := io.ReadAll(r)
	if err != nil && !errors.Is(err, syscall.EIO) {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func TestOverviewProcess(t *testing.T) {
	t.Run("markers", testOverviewMarkers)
	t.Run("blocked-refresh", testBlockedRefresh)
	t.Run("interrupt", testOverviewInterrupt)
	t.Run("closed-pipe", testOverviewPipes)
	for _, args := range []string{"", "--watch"} {
		t.Run("write-error/"+args, func(t *testing.T) {
			a, w := emptyOverview(t)
			srv := serveOverview(t, a, w)
			c := startOverview(t, readOnlyOverviewFile(t), "next", args)
			c.finish(t, 1)
			srv.check(t, 1, "Bearer synthetic")
		})
	}
}

func testOverviewMarkers(t *testing.T) {
	for _, mode := range []string{"long", "short", "json"} {
		for _, descriptor := range []string{"pipe", "pty"} {
			for _, scenario := range []string{"complete", "partial", "watch"} {
				t.Run(mode+"/"+descriptor+"/"+scenario, func(t *testing.T) {
					a, w := emptyOverview(t)
					d, _, request := captainItem(t, 0)
					d["title"] = "SecretOuter"
					request["rendered"] = sample{"text": "SecretText", "markdown": "SecretMarkdown"}
					flat, _, plain := captainItem(t, 1)
					plain["question"], plain["options"], plain["step"], plain["command"] = "SecretFlat", []string{"SecretOption"}, "SecretStep", "SecretCommand"
					clarify := decision(childRun)
					clarify["kind"], clarify["title"] = "clarification", "Allowed run"
					clarify["context"] = sample{"questions": []any{sample{"question": "SecretQuestion", "recommended_default": "SecretDefault"}}}
					crew := escalation(sample{"repository": app})
					crew["context"].(sample)["crew_escalation"].(sample)["prose"] = "SecretCrew"
					a["items"] = []any{d, clarify, flat, crew}
					status := 0
					if scenario == "partial" {
						w["truncated"] = true
						status = 3
					}
					srv := serveOverview(t, a, w)
					var r, out *os.File
					if descriptor == "pty" {
						r, out = openInboxPTY(t)
						t.Setenv("NO_COLOR", "1")
					} else {
						r, out = overviewPipe(t)
						t.Setenv("NO_COLOR", "")
						if err := os.Unsetenv("NO_COLOR"); err != nil {
							t.Fatal(err)
						}
					}
					args := ""
					if mode != "long" {
						args = "--" + mode
					}
					if scenario == "watch" {
						args += " --watch"
					}
					c := startOverview(t, out, "wait", args)
					// A PTY can fill before the child reaches the wait seam.
					var buf bytes.Buffer
					drained := make(chan error, 1)
					go func() { _, err := buf.ReadFrom(r); drained <- err }()
					if scenario == "watch" {
						c.interruptWait(t, os.Interrupt)
					}
					if err := <-drained; err != nil && !errors.Is(err, syscall.EIO) {
						t.Fatal(err)
					}
					text := strings.ReplaceAll(buf.String(), "\r\n", "\n")
					<-c.done
					for _, marker := range []string{"SecretText", "SecretMarkdown", "SecretOuter", "SecretFlat", "SecretOption", "SecretStep", "SecretCommand", "SecretCrew", "SecretQuestion", "SecretDefault"} {
						if strings.Contains(text+c.stderr.String(), marker) {
							t.Errorf("leaked marker %s", marker)
						}
					}
					c.finish(t, status)
					srv.check(t, 1, "Bearer synthetic")
					requireText(t, text, "Four things need you.")
					excludeText(t, text, "\x1b")
					switch mode {
					case "short":
						if strings.Count(text, "\n") != 1 {
							t.Error("expected one line")
						}
						excludeText(t, text, "D7", "Allowed run", "planner", app)
					case "json":
						obj := decoded(t, text)
						requireText(t, obj["summary"].(string), "Four things need you.")
						excludeText(t, encoded(obj), "Secret")
						rows := obj["needs_you"].([]any)
						if len(rows) != 4 || rows[0].(sample)["id"] != "D7" || rows[0].(sample)["repo"] != app || rows[0].(sample)["label"] != "DECISION" ||
							rows[0].(sample)["pointer"] != "fishhawk inbox" || rows[1].(sample)["title"] != "Allowed run" || rows[1].(sample)["label"] != "the planner has questions" || rows[2].(sample)["id"] != "D1" {
							t.Error("missing allowed metadata")
						}
					default:
						requireText(t, text, "DECISION acme/app D7", "DECISION acme/app D1", "fishhawk inbox", `"Allowed run"`, "the planner has questions")
					}
				})
			}
		}
	}
}

func testBlockedRefresh(t *testing.T) {
	for _, mode := range []string{"bare", "watch", "refresh-next"} {
		t.Run(mode, func(t *testing.T) {
			a, w := emptyOverview(t)
			posted := make(chan struct{}, 2)
			release := make(chan struct{})
			srv := overviewServer(t, func(out http.ResponseWriter, r *http.Request, _ int) {
				switch r.URL.Path {
				case "/token":
					io.Copy(io.Discard, r.Body)
					posted <- struct{}{}
					<-release
				case attentionPath:
					io.WriteString(out, encoded(a))
				case workPath:
					io.WriteString(out, encoded(w))
				}
			})
			defer close(release)
			t.Setenv("FISHHAWK_TOKEN", "")
			rounds := 0
			if mode == "refresh-next" {
				rounds = 1
			} else if err := credstore.Store(srv.url, cliExpiringRefreshable(srv.url+"/token")); err != nil {
				t.Fatal(err)
			}
			args := "--watch --short"
			if mode == "bare" {
				args = ""
			}
			r, out := overviewPipe(t)
			child := startOverview(t, out, mode, args)
			select {
			case <-posted:
			case <-child.done:
				t.Fatalf("no refresh, stderr=%q", child.stderr.String())
			}
			start := time.Now()
			child.signal(t, os.Interrupt)
			child.finish(t, 130)
			if time.Since(start) >= 30*time.Second {
				t.Fatal("waited out the refresh deadline")
			}
			text := readOverviewOutput(t, r)
			if strings.Count(text, "\n") != rounds {
				t.Fatalf("unexpected output: %q", text)
			}
			if rounds == 1 {
				requireText(t, text, "Nothing needs you.")
			}
			srv.check(t, rounds, "")
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if len(srv.auth["/token"]) != 1 {
				t.Error("expected one POST")
			}
		})
	}
}

func testOverviewInterrupt(t *testing.T) {
	t.Run("before-write", func(t *testing.T) {
		a, w := emptyOverview(t)
		srv := serveOverview(t, a, w)
		r, out := overviewPipe(t)
		child := startOverview(t, out, "before-write", "--watch")
		child.finish(t, 3)
		if text := readOverviewOutput(t, r); text != "" {
			t.Fatalf("emitted interrupted round %q", text)
		}
		srv.check(t, 1, "Bearer synthetic")
	})
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		for _, tc := range []struct {
			phase  string
			status int
		}{{"first", 3}, {"wait", 0}, {"wait", 3}, {"next", 0}, {"next", 3}} {
			t.Run(fmt.Sprintf("%s/%s/%d", sig, tc.phase, tc.status), func(t *testing.T) {
				a, w := emptyOverview(t)
				if tc.status == 3 {
					w["truncated"] = true
				}
				ready, canceled := make(chan struct{}, 2), make(chan struct{}, 2)
				var extras atomic.Int32
				srv := overviewServer(t, func(out http.ResponseWriter, r *http.Request, n int) {
					if tc.phase == "first" || n == 1 {
						ready <- struct{}{}
						<-r.Context().Done()
						canceled <- struct{}{}
						return
					}
					if n > 1 {
						extras.Add(1)
					}
					if r.URL.Path == attentionPath {
						io.WriteString(out, encoded(a))
					} else {
						io.WriteString(out, encoded(w))
					}
				})
				r, out := overviewPipe(t)
				c := startOverview(t, out, tc.phase, "--watch --short")
				rounds, lines := 1, 1
				if tc.phase == "wait" {
					c.interruptWait(t, sig)
				} else {
					if tc.phase == "first" {
						lines = 0
					} else {
						rounds = 2
					}
					for range 2 {
						select {
						case <-ready:
						case <-c.done:
							t.Fatal("did not observe both reads")
						}
					}
					c.signal(t, sig)
					for range 2 {
						select {
						case <-canceled:
						case <-time.After(overviewBound):
							t.Fatal("request not canceled")
						}
					}
				}
				c.finish(t, tc.status)
				if text := readOverviewOutput(t, r); strings.Count(text, "\n") != lines || extras.Load() != 0 {
					t.Fatalf("extra round: %q", text)
				}
				srv.check(t, rounds, "Bearer synthetic")
			})
		}
	}
}

func testOverviewPipes(t *testing.T) {
	for _, tc := range []struct{ name, args string }{{"head", ""}, {"head", "--watch"}, {"closed", ""}, {"closed", "--watch"}, {"unread", "--watch"}} {
		t.Run(tc.name+"/"+tc.args, func(t *testing.T) {
			a, w := emptyOverview(t)
			row := decision(childRun)
			row["title"] = strings.Repeat("x", 16384)
			for range 160 {
				a["items"] = append(a["items"].([]any), row)
			}
			srv := serveOverview(t, a, w)
			r, out := overviewPipe(t)
			if tc.name == "closed" {
				r.Close()
			}
			c := startOverview(t, out, "wait", tc.args)
			switch tc.name {
			case "unread":
				// Wait for bytes in the pipe without draining it.
				fds := []unix.PollFd{{Fd: int32(r.Fd()), Events: unix.POLLIN}}
				for {
					n, err := unix.Poll(fds, int(overviewBound.Milliseconds()))
					if errors.Is(err, syscall.EINTR) {
						continue
					}
					if err != nil || n != 1 || fds[0].Revents&unix.POLLIN == 0 {
						t.Fatalf("output not ready: %v", err)
					}
					break
				}
				c.signal(t, os.Interrupt)
				c.finish(t, 130)
			case "head":
				first, err := bufio.NewReader(r).ReadString('\n')
				r.Close()
				if err != nil || !strings.HasPrefix(first, "160 things need you.") {
					t.Fatalf("first line %q: %v", first, err)
				}
				<-c.done
				if tc.args == "" && c.cmd.ProcessState.Success() {
					c.finish(t, 0)
				} else {
					c.finish(t, 141)
				}
			default:
				c.finish(t, 141)
			}
			srv.check(t, 1, "Bearer synthetic")
		})
	}
}
