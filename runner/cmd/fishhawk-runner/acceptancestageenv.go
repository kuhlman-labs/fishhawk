package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kuhlman-labs/fishhawk/runner/internal/stageenv"
)

/*
 * Per-stage acceptance environment (ADR-115 / #4019). An acceptance stage
 * whose target declares `target.stage_environment: true` is served
 * acceptance_stage_environment on its prompt. For such a stage, run():
 *
 *   resolve  — stageenv.TargetHost on the ONE declared egress target host
 *              (`localhost:<port>` or `127.0.0.1:<port>`); anything else
 *              fails category-C acceptance_stage_environment_unbound with
 *              NO allocation.
 *   allocate — stageEnvAllocate leases a host-local 10-port block and a
 *              namespace token; any error fails category-C
 *              acceptance_stage_environment_unallocated before the proxy,
 *              any hook or the spawn.
 *   rebind   — the target host becomes `<declared host>:<port_base>` for the
 *              egress proxy, the Seatbelt allow-list and the identity gate;
 *              FISHHAWK_STAGE_PORT_BASE / _NAMESPACE / _ID reach the
 *              provision and teardown hooks and the agent.
 *   prompt   — as the LAST prompt mutation, the rendered
 *              `Target instance URL: http://<declared>` line must be present
 *              (else category-C acceptance_stage_environment_unbound before
 *              spawn), then every declared authority is rewritten to the
 *              allocated one.
 *   persist  — scenario rows are rewritten allocated->declared, so the
 *              corpus stays port-stable.
 *   release  — the lease is released by a defer registered BEFORE the gate's
 *              teardown defer, so LIFO releases the block only after the
 *              preview is torn down.
 *
 * A stage that has not opted in touches none of this.
 */

const (
	// acceptanceReasonStageEnvUnbound fails an opted-in stage whose declared
	// target cannot be rebound to its port block: not exactly one egress
	// target host, a host other than localhost / 127.0.0.1, or a prompt
	// missing its rendered target line.
	acceptanceReasonStageEnvUnbound = "acceptance_stage_environment_unbound"
	// acceptanceReasonStageEnvUnallocated fails an opted-in stage whose port
	// block could not be leased (pool config, unsafe lock directory or file,
	// exhaustion).
	acceptanceReasonStageEnvUnallocated = "acceptance_stage_environment_unallocated"
	// acceptanceEventStageEnvAllocated reports the leased block.
	acceptanceEventStageEnvAllocated = "acceptance_stage_environment_allocated"
	// stageEnvLockDirName is the lock directory under os.TempDir(). Every
	// runner on one host must resolve the same TMPDIR to share it.
	stageEnvLockDirName = "fishhawk-stage-ports"
	// acceptanceTargetLinePrefix is the line buildAcceptance renders under
	// `### Target instance` (backend/internal/prompt/prompt.go).
	acceptanceTargetLinePrefix = "Target instance URL: http://"
)

// stageEnvLease is the part of *stageenv.Lease run() consumes, so tests can
// fake allocation through stageEnvAllocate.
type stageEnvLease interface {
	Env() []string
	PortBase() int
	Release()
}

// stageEnvAllocate leases a port block for stageID on the declared target
// host. A package var so run-level tests inject a fake lease. Production
// builds a stageenv.Allocator from FISHHAWK_STAGE_PORT_POOL (unset or empty
// means stageenv.DefaultPool) with its lock directory under os.TempDir().
var stageEnvAllocate = func(stageID, host string) (stageEnvLease, error) {
	pool := stageenv.DefaultPool
	if raw := os.Getenv(stageenv.PoolEnv); raw != "" {
		p, err := stageenv.ParsePool(raw)
		if err != nil {
			return nil, err
		}
		pool = p
	}
	a := &stageenv.Allocator{
		LockDir: filepath.Join(os.TempDir(), stageEnvLockDirName),
		Pool:    pool,
	}
	lease, err := a.Allocate(stageID, host)
	if err != nil {
		return nil, err
	}
	return lease, nil
}

// acceptanceStageEnv is an opted-in stage's leased environment.
type acceptanceStageEnv struct {
	lease stageEnvLease
	// declared is the spec-declared target authority (e.g. localhost:8090);
	// allocated is `<declared host>:<port_base>`.
	declared  string
	allocated string
}

// setupAcceptanceStageEnvironment resolves the declared target host FIRST
// (no allocation for an unsupported host or a host list that is not exactly
// one entry), then leases a block and computes the rebound authority. A
// non-empty failReason is a category-C pre-spawn failure; the caller must
// not start the proxy, run a hook or spawn.
func setupAcceptanceStageEnvironment(runID, stageID string, targetHosts []string, logSink io.Writer) (se *acceptanceStageEnv, failReason, failDetail string) {
	if len(targetHosts) != 1 {
		return nil, acceptanceReasonStageEnvUnbound, fmt.Sprintf(
			"the acceptance stage opts into target.stage_environment but was served %d egress target hosts %q; it needs exactly one, localhost:<port> or 127.0.0.1:<port>",
			len(targetHosts), targetHosts)
	}
	declared := targetHosts[0]
	host, err := stageenv.TargetHost(declared)
	if err != nil {
		return nil, acceptanceReasonStageEnvUnbound, fmt.Sprintf(
			"the acceptance stage opts into target.stage_environment but its egress target host cannot be rebound to a per-stage port block: %v", err)
	}
	lease, err := stageEnvAllocate(stageID, host)
	if err != nil {
		return nil, acceptanceReasonStageEnvUnallocated, fmt.Sprintf(
			"no per-stage port block could be leased for target host %q: %v", declared, err)
	}
	allocated, err := stageenv.RebindTargetHost(declared, lease.PortBase())
	if err != nil {
		lease.Release()
		return nil, acceptanceReasonStageEnvUnbound, fmt.Sprintf(
			"rebind target host %q: %v", declared, err)
	}
	_, _ = fmt.Fprintf(logSink,
		`{"event":%q,"run_id":%q,"stage_id":%q,"port_base":%d,"namespace":%q,"target_host":%q}`+"\n",
		acceptanceEventStageEnvAllocated, runID, stageID, lease.PortBase(), stageenv.Namespace(stageID), allocated)
	return &acceptanceStageEnv{lease: lease, declared: declared, allocated: allocated}, "", ""
}

// promptNamesDeclaredTarget reports whether promptText carries the rendered
// `Target instance URL: http://<declared>` line with the declared authority
// not followed by another digit. The rewrite count cannot serve as this
// check: the output contract's static `http://localhost:8090` example always
// matches a localhost:8090 target.
func promptNamesDeclaredTarget(promptText, declared string) bool {
	needle := acceptanceTargetLinePrefix + declared
	for rest := promptText; ; {
		i := strings.Index(rest, needle)
		if i < 0 {
			return false
		}
		lineStart := i == 0 || rest[i-1] == '\n'
		end := i + len(needle)
		if lineStart && (end == len(rest) || rest[end] < '0' || rest[end] > '9') {
			return true
		}
		rest = rest[end:]
	}
}

// rebindPrompt runs the target-line guard and then rewrites every declared
// authority in promptText to the allocated one. It is the LAST prompt
// mutation before spawn. A non-empty failReason is a category-C pre-spawn
// failure.
func (se *acceptanceStageEnv) rebindPrompt(promptText string) (rewritten, failReason, failDetail string) {
	declared := se.declared
	if !promptNamesDeclaredTarget(promptText, declared) {
		return "", acceptanceReasonStageEnvUnbound, fmt.Sprintf(
			"the acceptance prompt does not carry the rendered %q line for the declared target, so the agent cannot be pointed at the per-stage instance %s",
			acceptanceTargetLinePrefix+declared, se.allocated)
	}
	rewritten, _ = stageenv.RewriteAuthority(promptText, declared, se.allocated)
	return rewritten, "", ""
}

// restoreAuthority maps the allocated authority back to the declared one in a
// persisted scenario row field.
func (se *acceptanceStageEnv) restoreAuthority(s string) string {
	out, _ := stageenv.RewriteAuthority(s, se.allocated, se.declared)
	return out
}
