package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func doctorGateFixture(stdout, stderr string, err error) *doctorGateOutput {
	out := &doctorGateOutput{err: err}
	out.stdout.buf.WriteString(stdout)
	out.stderr.buf.WriteString(stderr)
	return out
}

func TestDoctorGateRuntime_Selection(t *testing.T) {
	docker := []string{"/first/docker", "info", "--format", "{{.MemTotal}} {{.NCPU}}"}
	podman := []string{"/first/podman", "info", "--format", "{{.Host.MemTotal}} {{.Host.CPUs}}"}
	both := [][]string{docker, podman}
	lookups := []string{"docker", "podman"}
	for _, tc := range []struct {
		name string
		want doctorGateRuntime
		look []string
		argv [][]string
	}{
		{"first success", doctorGateRuntime{"docker", 12884901888, 8, ""}, lookups[:1], both[:1]},
		{"absent", doctorGateRuntime{"podman", 8589934592, 4, "docker CLI unavailable"}, lookups, both[1:]},
		{"relative", doctorGateRuntime{"podman", 8589934592, 4, "docker CLI unavailable"}, lookups, both[1:]},
		{"nonzero", doctorGateRuntime{"podman", 8589934592, 4, "docker command failed"}, lookups, both},
		{"malformed", doctorGateRuntime{"podman", 8589934592, 4, "docker invalid allotment"}, lookups, both},
		{"timeout", doctorGateRuntime{"podman", 8589934592, 4, "docker timed out"}, lookups, both},
		{"both absent", doctorGateRuntime{diagnostic: "docker CLI unavailable; podman CLI unavailable"}, lookups, nil},
		{"both fail", doctorGateRuntime{diagnostic: "docker command failed (permission denied); podman invalid allotment"}, lookups, both},
		{"canceled", doctorGateRuntime{diagnostic: "probe canceled"}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "canceled" {
				cancel()
			}
			var looked []string
			var calls [][]string
			p := newDoctorGateProbe()
			if p.timeout != 5*time.Second {
				t.Fatalf("default probe budget = %v", p.timeout)
			}
			p.timeout = timescale.D(800 * time.Millisecond)
			p.lookPath = func(name string) (string, error) {
				looked = append(looked, name)
				if tc.name == "both absent" || tc.name == "absent" && name == "docker" {
					return "/untrusted/" + name, errors.New("secret lookup error")
				}
				if tc.name == "relative" && name == "docker" {
					return "./docker", nil
				}
				for _, prev := range looked[:len(looked)-1] {
					if name == prev {
						return "/changed/" + name, nil
					}
				}
				return "/first/" + name, nil
			}
			start := time.Now()
			p.run = func(ctx context.Context, path string, args ...string) *doctorGateOutput {
				calls = append(calls, append([]string{path}, args...))
				end, ok := ctx.Deadline()
				if !ok || end.After(start.Add(p.timeout+timescale.D(100*time.Millisecond))) {
					t.Fatal("missing or excessive overall deadline")
				}
				if filepath.Base(path) == "podman" {
					if tc.name == "both fail" {
						return doctorGateFixture("secret", "", nil)
					}
					return doctorGateFixture("8589934592 4", "", nil)
				}
				switch tc.name {
				case "nonzero":
					return doctorGateFixture("12884901888 8", "", errors.New("secret"))
				case "malformed":
					return doctorGateFixture("12884901888", "", nil)
				case "both fail":
					return doctorGateFixture("", "secret permission denied", errors.New("secret"))
				case "timeout":
					select {
					case <-ctx.Done():
					case <-time.After(timescale.D(3 * time.Second)):
						t.Fatal("Docker outlived the probe watchdog")
					}
					// A plausible late answer must still lose to Podman.
				}
				return doctorGateFixture("12884901888 8\n", "", nil)
			}
			got := p.measure(ctx)
			if got != tc.want {
				t.Errorf("measurement = %+v, want %+v", got, tc.want)
			}
			if !reflect.DeepEqual(looked, tc.look) || !reflect.DeepEqual(calls, tc.argv) {
				t.Errorf("lookups %v, calls %q, want %v and %q", looked, calls, tc.look, tc.argv)
			}
			for _, phrase := range []string{tc.want.diagnostic, "may be remote", "checks safety", "Docker then Podman", "different runtime or no container path"} {
				if !strings.Contains(got.note(), phrase) {
					t.Errorf("note %q lacks %q", got.note(), phrase)
				}
			}
		})
	}
}

func clearDoctorGateContext(t *testing.T) {
	t.Helper()
	for _, key := range strings.Fields(`HOME PATH XDG_RUNTIME_DIR XDG_CONFIG_HOME XDG_DATA_HOME SSH_AUTH_SOCK
			DOCKER_HOST DOCKER_CONTEXT DOCKER_CONFIG DOCKER_TLS DOCKER_TLS_VERIFY DOCKER_CERT_PATH DOCKER_API_VERSION
			CONTAINER_HOST CONTAINER_CONNECTION CONTAINER_SSHKEY CONTAINERS_CONF CONTAINERS_CONF_OVERRIDE PODMAN_CONNECTIONS_CONF`) {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDoctorGateRuntime_Command(t *testing.T) {
	clearDoctorGateContext(t)
	t.Run("empty context environment", func(t *testing.T) {
		// An empty allowlist result must not be nil: exec would inherit
		// everything, including this credential.
		t.Setenv("FISHHAWK_API_TOKEN", "sentinel")
		bin := hdllFakeRunner(t, `[ -z "${FISHHAWK_API_TOKEN+x}" ] && echo '12884901888 8'`)
		out := runDoctorGateCommand(t.Context(), bin)
		if m, c, cause := out.allotment(nil); m != 12884901888 || c != 8 || cause != "" {
			t.Fatalf("empty runtime environment gave %d %d %q", m, c, cause)
		}
	})

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("DOCKER_CONTEXT", "operator-context")
	t.Setenv("CONTAINER_HOST", "ssh://example.invalid")
	t.Setenv("FISHHAWK_API_TOKEN", "sentinel")
	t.Setenv("FISHHAWK_GITLAB_TOKEN", "sentinel")
	t.Setenv("FISHHAWKD_GITLAB_TOKEN", "sentinel")

	t.Run("context without credentials", func(t *testing.T) {
		script := `#!/bin/sh
[ "$DOCKER_CONTEXT" = operator-context ] && [ "$CONTAINER_HOST" = ssh://example.invalid ] || exit 1
[ -z "${DOCKER_TLS_VERIFY+x}" ] || exit 4
[ -z "${FISHHAWK_API_TOKEN+x}${FISHHAWK_GITLAB_TOKEN+x}${FISHHAWKD_GITLAB_TOKEN+x}" ] || exit 2
[ "$#" = 3 ] && [ "$1" = info ] && [ "$2" = --format ] && [ "$3" = '{{.MemTotal}} {{.NCPU}}' ] || exit 3
echo '12884901888 8'
`
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := newDoctorGateProbe().measure(t.Context()); got != (doctorGateRuntime{"docker", 12884901888, 8, ""}) {
			t.Fatalf("isolated runtime = %+v", got)
		}
	})

	t.Run("resolved executable", func(t *testing.T) {
		bin := hdllFakeRunner(t, "echo '12884901888 8'")
		// A fresh search by basename would execute a different program.
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(bin)), []byte("#!/bin/sh\necho '123 1'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		out := runDoctorGateCommand(t.Context(), bin)
		if m, c, cause := out.allotment(nil); m != 12884901888 || c != 8 || cause != "" {
			t.Fatalf("resolved executable returned %d %d %q", m, c, cause)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		pidfile := filepath.Join(dir, "blocked.pid")
		bin := hdllFakeRunner(t, fmt.Sprintf("printf '%%s' $$ > \"$HOME/blocked.pid\"\nexec /bin/sleep %d", timescale.D(6*time.Second)/time.Second))
		gate := timescale.NewSpawnGate(timescale.D(10*time.Second), timescale.D(200*time.Millisecond), timescale.PidFileReady(pidfile))
		defer gate.Stop()
		out := runDoctorGateCommand(gate, bin)
		elapsed := time.Since(gate.RequireArmed(t))
		if out.err == nil || gate.Err() != context.DeadlineExceeded || elapsed > timescale.D(3*time.Second) {
			t.Fatalf("deadline did not interrupt child: err=%v elapsed=%s", out.err, elapsed)
		}
	})

	t.Run("inherited pipe", func(t *testing.T) {
		pidfile := filepath.Join(dir, "pipe.pid")
		bin := hdllFakeRunner(t, fmt.Sprintf("/bin/sleep %d &\nprintf '%%s' $! > \"$HOME/pipe.pid\"\nexit 0", timescale.D(6*time.Second)/time.Second))
		t.Cleanup(func() {
			if pid, ok := timescale.ReadPidFile(pidfile); ok {
				if proc, err := os.FindProcess(pid); err == nil {
					_ = proc.Kill()
				}
			}
		})
		start := time.Now()
		out := runDoctorGateCommand(t.Context(), bin)
		if !errors.Is(out.err, exec.ErrWaitDelay) || time.Since(start) > timescale.D(3*time.Second) {
			t.Fatalf("inherited pipe wait = %v after %s, want bounded ErrWaitDelay", out.err, time.Since(start))
		}
	})
}

func TestDoctorGateRuntime_Output(t *testing.T) {
	clearDoctorGateContext(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Run("exec error", func(t *testing.T) {
		out := runDoctorGateCommand(t.Context(), filepath.Join(dir, "sentinel"))
		if m, c, cause := out.allotment(nil); m != 0 || c != 0 || cause != "command failed" {
			t.Fatalf("exec error gave %d %d %q", m, c, cause)
		}
	})
	t.Run("nonzero", func(t *testing.T) {
		bin := hdllFakeRunner(t, "echo '12884901888 8'\nexit 2")
		out := runDoctorGateCommand(t.Context(), bin)
		if m, c, cause := out.allotment(nil); m != 0 || c != 0 || cause != "command failed" {
			t.Fatalf("nonzero exit gave %d %d %q", m, c, cause)
		}
	})
	for _, tc := range []struct{ name, raw string }{
		{"empty", ""}, {"missing memory", " 8"}, {"missing CPU", "12884901888 "},
		{"extra", "12884901888 8 sentinel"},
		{"noninteger memory", "1.5 8"}, {"noninteger CPU", "12884901888 2.5"},
		{"zero memory", "0 8"}, {"zero CPU", "12884901888 0"},
		{"negative memory", "-1 8"}, {"negative CPU", "12884901888 -1"},
		{"overflow memory", "18446744073709551616 8"}, {"overflow CPU", "12884901888 18446744073709551616"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, c, cause := doctorGateFixture(tc.raw, "", nil).allotment(nil)
			if m != 0 || c != 0 || cause != "invalid allotment" {
				t.Fatalf("got %d %d %q, want invalid allotment only", m, c, cause)
			}
		})
	}

	for _, tc := range []struct{ name, stderr, cause string }{
		{"empty stderr", "", "command failed"},
		{"unknown stderr", "secret-token: nope", "command failed"},
		{"clean excerpt", "secret-token per\x00mis\xffsion de\nnied sentinel", "command failed (permission denied)"},
		{"refused", "CONNECTION REFUSED sentinel", "command failed (connection refused)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := doctorGateFixture("12884901888 8", tc.stderr, errors.New("secret-token"))
			if m, c, cause := out.allotment(nil); m != 0 || c != 0 || cause != tc.cause {
				t.Fatalf("got %d %d %q, want only %q", m, c, cause, tc.cause)
			}
		})
	}

	for _, tc := range []struct {
		name           string
		stdout, stderr int
	}{
		{"exact", 1024, 1024},
		{"long stdout", 2048, 8},
		{"long stderr", 8, 2048},
		{"both long", 2048, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := hdllFakeRunner(t, fmt.Sprintf("printf '12345 8%%%ds' ''\nprintf '%%%ds' '' >&2", tc.stdout-7, tc.stderr))
			out := runDoctorGateCommand(t.Context(), bin)
			if out.err != nil {
				t.Fatal(out.err)
			}
			if out.stdout.buf.Len() != min(tc.stdout, 1024) || out.stdout.overflow != (tc.stdout > 1024) {
				t.Errorf("stdout length=%d overflow=%t", out.stdout.buf.Len(), out.stdout.overflow)
			}
			if out.stderr.buf.Len() != min(tc.stderr, 1024) || out.stderr.overflow != (tc.stderr > 1024) {
				t.Errorf("stderr length=%d overflow=%t", out.stderr.buf.Len(), out.stderr.overflow)
			}
			m, c, cause := out.allotment(nil)
			if tc.stdout > 1024 {
				if m != 0 || c != 0 || cause != "output exceeded 1024 bytes" {
					t.Fatalf("truncated output gave %d %d %q", m, c, cause)
				}
			} else if m != 12345 || c != 8 || cause != "" {
				t.Fatalf("intact pair gave %d %d %q", m, c, cause)
			}
		})
	}
}

func TestDoctorGateSizing(t *testing.T) {
	for _, tc := range []struct {
		name              string
		memory, cpus      uint64
		verify, implement int
		want              doctorGateBounds
	}{
		{"thirds", 12 << 30, 8, 1, 2, doctorGateBounds{3, "4294967296", "2.66", ""}},
		{"uneven bytes", 12<<30 + 2, 3, 1, 2, doctorGateBounds{3, "4294967296", "1", ""}},
		{"tenths", 12 << 30, 3, 1, 1, doctorGateBounds{2, "6442450944", "1.5", ""}},
		{"exact floors", 629145600, 1, 50, 50, doctorGateBounds{100, "6291456", "0.01", ""}},
		{"memory floor", 629145599, 8, 50, 50, doctorGateBounds{reason: "memory_below_minimum"}},
		{"CPU floor", 12 << 30, 1, 51, 50, doctorGateBounds{reason: "cpus_below_minimum"}},
		{"large", math.MaxUint64, math.MaxUint64, 1, 1, doctorGateBounds{2, "9223372036854775807", "9223372036854775807.5", ""}},
		{"invalid verify", 12 << 30, 8, 0, 2, doctorGateBounds{reason: "invalid_limits"}},
		{"invalid implement", 12 << 30, 8, 2, 0, doctorGateBounds{reason: "invalid_limits"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sizeDoctorGate(tc.memory, tc.cpus, tc.verify, tc.implement); got != tc.want {
				t.Fatalf("bounds = %+v, want %+v", got, tc.want)
			}
		})
	}
}
