package mcpserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// A nonempty runtime identifies a successful measurement. Keep earlier
// failures even on success so a Podman result explains the Docker fallback.
type doctorGateRuntime struct {
	runtime     string
	memoryBytes uint64
	cpus        uint64
	diagnostic  string
}

func (r doctorGateRuntime) note() string {
	const caveat = "This probes the MCP process's configured runtime context, which may be remote. The runner checks safety, tries Docker then Podman and may choose a different runtime or no container path."
	return strings.TrimSpace(caveat + " " + r.diagnostic)
}

type doctorGateProbe struct {
	lookPath func(string) (string, error)
	run      func(context.Context, string, ...string) *doctorGateOutput
	timeout  time.Duration
}

func newDoctorGateProbe() doctorGateProbe {
	return doctorGateProbe{lookPath: exec.LookPath, run: runDoctorGateCommand, timeout: 5 * time.Second}
}

func (p doctorGateProbe) measure(ctx context.Context) doctorGateRuntime {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	end, _ := ctx.Deadline()
	runtimes := [...]struct{ name, format string }{
		{"docker", "{{.MemTotal}} {{.NCPU}}"},
		{"podman", "{{.Host.MemTotal}} {{.Host.CPUs}}"},
	}
	var result doctorGateRuntime
	var failures []string
	for i, cli := range runtimes {
		if ctx.Err() != nil {
			failures = append(failures, "probe "+doctorGateStopReason(ctx.Err()))
			break
		}
		path, err := p.lookPath(cli.name)
		if err != nil || !filepath.IsAbs(path) {
			failures = append(failures, cli.name+" CLI unavailable")
			continue
		}
		// Reserve a share for fallback, including under a shorter caller deadline.
		attempt, stop := context.WithTimeout(ctx, time.Until(end)/time.Duration(len(runtimes)-i))
		out := p.run(attempt, path, "info", "--format", cli.format)
		memory, cpus, cause := out.allotment(attempt.Err())
		stop()
		if cause == "" {
			result.runtime, result.memoryBytes, result.cpus = cli.name, memory, cpus
			break
		}
		failures = append(failures, cli.name+" "+cause)
	}
	result.diagnostic = strings.Join(failures, "; ")
	return result
}

func doctorGateStopReason(err error) string {
	if err == context.DeadlineExceeded {
		return "timed out"
	}
	return "canceled"
}

type doctorGateOutput struct {
	stdout, stderr hdCappedBuffer
	err            error
}

func doctorGateEnv() []string {
	// Preserve the operator's CLI context without passing Fishhawk credentials.
	// A non-nil empty Env also disables inheritance when no key is present.
	env := []string{}
	for _, key := range []string{
		"HOME", "PATH", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "SSH_AUTH_SOCK",
		"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "DOCKER_API_VERSION",
		"CONTAINER_HOST", "CONTAINER_CONNECTION", "CONTAINER_SSHKEY", "CONTAINERS_CONF", "CONTAINERS_CONF_OVERRIDE", "PODMAN_CONNECTIONS_CONF",
	} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func runDoctorGateCommand(ctx context.Context, path string, args ...string) *doctorGateOutput {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = doctorGateEnv()
	// A descendant can keep the pipes open after the CLI exits.
	cmd.WaitDelay = 250 * time.Millisecond
	out := &doctorGateOutput{}
	out.stdout.max, out.stderr.max = 1024, 1024
	cmd.Stdout, cmd.Stderr = &out.stdout, &out.stderr
	out.err = cmd.Run()
	return out
}

func (out *doctorGateOutput) allotment(ctxErr error) (uint64, uint64, string) {
	if ctxErr != nil {
		return 0, 0, doctorGateStopReason(ctxErr)
	}
	if out.err != nil {
		text := strings.ToLower(hostdispatcher.BoundText(out.stderr.buf.String()))
		for _, phrase := range []string{"permission denied", "connection refused"} {
			if strings.Contains(text, phrase) {
				return 0, 0, "command failed (" + phrase + ")"
			}
		}
		return 0, 0, "command failed"
	}
	if out.stdout.overflow {
		return 0, 0, "output exceeded 1024 bytes"
	}
	fields := strings.Fields(out.stdout.buf.String())
	if len(fields) != 2 {
		return 0, 0, "invalid allotment"
	}
	memory, memErr := strconv.ParseUint(fields[0], 10, 64)
	cpus, cpuErr := strconv.ParseUint(fields[1], 10, 64)
	if memErr != nil || cpuErr != nil || memory == 0 || cpus == 0 {
		return 0, 0, "invalid allotment"
	}
	return memory, cpus, ""
}

type doctorGateBounds struct {
	slots        uint64
	memory, cpus string
	reason       string
}

// sizeDoctorGate uses only the two resolved host limits. Mirror the floors
// in runner/internal/gateiso/resources.go and never round up to reach them.
func sizeDoctorGate(memoryBytes, cpus uint64, verify, implement int) doctorGateBounds {
	if verify <= 0 || implement <= 0 {
		return doctorGateBounds{reason: "invalid_limits"}
	}
	n := uint64(verify) + uint64(implement)
	memory := memoryBytes / n
	if memory < 6<<20 {
		return doctorGateBounds{reason: "memory_below_minimum"}
	}
	// Scale only the remainder. The memory floor above bounds n by
	// MaxUint64 / (6 MiB), so even (n-1)*100 fits in uint64.
	whole := cpus / n
	fraction := (cpus % n) * 100 / n
	if whole == 0 && fraction == 0 {
		return doctorGateBounds{reason: "cpus_below_minimum"}
	}
	cpu := strings.TrimRight(fmt.Sprintf("%d.%02d", whole, fraction), "0")
	return doctorGateBounds{slots: n, memory: strconv.FormatUint(memory, 10), cpus: strings.TrimSuffix(cpu, ".")}
}
