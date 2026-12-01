package mcpserver

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// hostCapacityEnv is this process's host capacity (ADR-094 D4, #4241): every
// host-dispatched agent stage holds one slot of host:<label>:capacity. When it
// is set, this process sends its value as the host-dispatch marker's
// {"capacity"} on every request; when it is unset, nothing is sent. Since
// ADR-094 A5 the server only validates a sent value (a differing one earns a
// capacity_warning) and governs from the host dispatcher's fresh heartbeat
// declaration, else fishhawkd's --default-host-capacity, else 3, so on the
// marker the variable sizes nothing. The host dispatcher's heartbeat DECLARES
// it (resolveHostDeclaration), which is what governs.
const hostCapacityEnv = "FISHHAWK_HOST_CAPACITY"

// Host-capacity sources, as fishhawk_doctor's host_capacity rung reports them.
const (
	hostCapacitySourceEnv     = "env"
	hostCapacitySourceDefault = "default"
	hostCapacitySourceInvalid = "invalid"
)

// defaultHostCapacity, maxHostCapacity, hostScopePrefix and capacityGroupName
// mirror backend/internal/concurrency's DefaultHostCapacity, MaxLimit, the
// host scope and CapacityGroupName. They are copies so the production MCP
// package gains no import edge onto the store package; TestHostCapacityParity
// pins them to the originals.
const (
	defaultHostCapacity = 3
	maxHostCapacity     = 64
	hostScopePrefix     = "host:"
	capacityGroupName   = "capacity"
)

// errInvalidHostCapacity is wrapped by every FISHHAWK_HOST_CAPACITY refusal.
var errInvalidHostCapacity = errors.New("invalid host capacity")

// hostCapacityResolution is this process's host capacity and where it came
// from. Capacity is this process's own value, NOT what the server admits
// against since ADR-094 A5 (fishhawk_doctor reads that governing value from
// the server): the env value for source env, the retained local default for
// source default (nothing is sent), and 0 for source invalid. Raw is the env
// value as set (source env and invalid only).
type hostCapacityResolution struct {
	Capacity int
	Source   string
	Raw      string
}

// declared reports the capacity to send on the marker: the env value for
// source env, and nothing otherwise, so a process with the variable unset is
// byte-identical on the wire to a client that predates it.
func (r hostCapacityResolution) declared() (int, bool) {
	return r.Capacity, r.Source == hostCapacitySourceEnv
}

// resolveHostCapacity reads FISHHAWK_HOST_CAPACITY through lookupEnv
// (os.LookupEnv in production). Unset is the server default (3), sent as
// nothing. A set value is trimmed and parsed with strconv.Atoi, so "+2" and
// " 2 " are 2; an integer in 1..64 is source env. Anything else, including a
// set-but-empty value, is an error wrapping errInvalidHostCapacity that names
// the variable, the value and the accepted range, with a source-invalid
// resolution for the doctor rung.
func resolveHostCapacity(lookupEnv func(string) (string, bool)) (hostCapacityResolution, error) {
	raw, ok := lookupEnv(hostCapacityEnv)
	if !ok {
		return hostCapacityResolution{Capacity: defaultHostCapacity, Source: hostCapacitySourceDefault}, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > maxHostCapacity {
		return hostCapacityResolution{Source: hostCapacitySourceInvalid, Raw: raw},
			fmt.Errorf("%w: %s=%q is not an integer in 1..%d (unset it for the default %d)",
				errInvalidHostCapacity, hostCapacityEnv, raw, maxHostCapacity, defaultHostCapacity)
	}
	return hostCapacityResolution{Capacity: n, Source: hostCapacitySourceEnv, Raw: raw}, nil
}

// hostImplementLimitEnv is the host's declared implement limit (ADR-104 A3
// item 2): `fishhawk-mcp host-dispatch` sends it as the heartbeat's
// host_implement_limit, which caps local-implement:<label> on the server
// (ADR-094 A5). Unset declares nothing.
const hostImplementLimitEnv = "FISHHAWK_HOST_IMPLEMENT_LIMIT"

// errInvalidHostImplementLimit is wrapped by every
// FISHHAWK_HOST_IMPLEMENT_LIMIT refusal.
var errInvalidHostImplementLimit = errors.New("invalid host implement limit")

// resolveHostImplementLimit reads FISHHAWK_HOST_IMPLEMENT_LIMIT through
// lookupEnv with FISHHAWK_HOST_CAPACITY's parse rules (ADR-094 A2 item 7):
// trimmed, strconv.Atoi, then 1..64. Unset is not set and no error. Anything
// else, including a set-but-empty value, is an error wrapping
// errInvalidHostImplementLimit that names the variable, the value and the
// accepted range.
func resolveHostImplementLimit(lookupEnv func(string) (string, bool)) (limit int, set bool, err error) {
	raw, ok := lookupEnv(hostImplementLimitEnv)
	if !ok {
		return 0, false, nil
	}
	n, aerr := strconv.Atoi(strings.TrimSpace(raw))
	if aerr != nil || n < 1 || n > maxHostCapacity {
		return 0, false, fmt.Errorf("%w: %s=%q is not an integer in 1..%d (unset it to declare no implement limit)",
			errInvalidHostImplementLimit, hostImplementLimitEnv, raw, maxHostCapacity)
	}
	return n, true, nil
}

// errInvalidHostGroupLimits is wrapped by every FISHHAWK_HOST_GROUP_LIMITS
// refusal.
var errInvalidHostGroupLimits = errors.New("invalid host group limits")

// resolveHostGroupLimits reads FISHHAWK_HOST_GROUP_LIMITS (hostGroupLimitsEnv,
// a comma-separated <name>=<n> list, ADR-104 A4 item 1) through lookupEnv,
// with fishhawkd's entry grammar (hostdispatcher.ParseHostGroupLimitList).
// Unset is (nil, nil). A set-but-empty or whitespace-only value is refused,
// unlike fishhawkd's fallback, which reads it as unset. Every refusal wraps
// errInvalidHostGroupLimits and names the variable.
func resolveHostGroupLimits(lookupEnv func(string) (string, bool)) (map[string]int, error) {
	raw, ok := lookupEnv(hostGroupLimitsEnv)
	if !ok {
		return nil, nil
	}
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("%w: %s=%q is set but empty (unset it to declare no host group limits)",
			errInvalidHostGroupLimits, hostGroupLimitsEnv, raw)
	}
	limits, err := hostdispatcher.ParseHostGroupLimitList(strings.Split(raw, ","))
	if err != nil {
		return nil, fmt.Errorf("%w: %s=%q: %v (each entry is <name>=<n> with n in %d..%d, at most %d entries; capacity and implement are reserved; unset it to declare no host group limits)",
			errInvalidHostGroupLimits, hostGroupLimitsEnv, raw, err,
			hostdispatcher.MinDeclaredLimit, hostdispatcher.MaxDeclaredLimit, hostdispatcher.MaxHostGroupLimits)
	}
	return limits, nil
}

// hostDeclaration is what the dispatcher's heartbeat declares for its host
// (ADR-104 A3 item 2, A4): Capacity from FISHHAWK_HOST_CAPACITY,
// ImplementLimit from FISHHAWK_HOST_IMPLEMENT_LIMIT and GroupLimits from
// FISHHAWK_HOST_GROUP_LIMITS (sent as host_group_limits), each nil when its
// variable is unset. An unset FISHHAWK_HOST_CAPACITY is nil, never the
// default 3: the server applies its own default to an undeclared host.
type hostDeclaration struct {
	Capacity       *int
	ImplementLimit *int
	GroupLimits    map[string]int
}

// configured reports whether the dispatcher declares any of the three parts
// (capacity, implement limit, group limits): such a dispatcher must have its
// declaration retained by the server before its first marker POST (ADR-104
// A3 item 2, A4).
func (d hostDeclaration) configured() bool {
	return d.Capacity != nil || d.ImplementLimit != nil || len(d.GroupLimits) > 0
}

// resolveHostDeclaration reads all three declaration variables through
// lookupEnv (os.LookupEnv in production). An invalid value of any of them is
// an error, so RunHostDispatcher refuses to start before it touches the state
// dir.
func resolveHostDeclaration(lookupEnv func(string) (string, bool)) (hostDeclaration, error) {
	var d hostDeclaration
	capRes, err := resolveHostCapacity(lookupEnv)
	if err != nil {
		return hostDeclaration{}, err
	}
	if n, ok := capRes.declared(); ok {
		d.Capacity = &n
	}
	limit, set, err := resolveHostImplementLimit(lookupEnv)
	if err != nil {
		return hostDeclaration{}, err
	}
	if set {
		d.ImplementLimit = &limit
	}
	groups, err := resolveHostGroupLimits(lookupEnv)
	if err != nil {
		return hostDeclaration{}, err
	}
	d.GroupLimits = groups
	return d, nil
}

// ValidateHostCapacityEnv refuses an invalid FISHHAWK_HOST_CAPACITY. The
// fishhawk-mcp command calls it at startup with os.LookupEnv so a bad value
// fails the process before it serves anything; RunHostDispatcher reads the
// same variable through resolveHostDeclaration before taking its state-dir
// lock. fishhawkd's /mcp route does not: it reads
// the variable lazily (processHostCapacity), so a bad value there fails each
// host-dispatch marker closed instead.
func ValidateHostCapacityEnv(lookupEnv func(string) (string, bool)) error {
	_, err := resolveHostCapacity(lookupEnv)
	return err
}

// resolveProcessHostCapacity is the production host-capacity read:
// resolveHostCapacity over this process's real environment. It is a named
// function, not an inline closure, so TestResolveProcessHostCapacity runs the
// production read itself (the test binary's init pins processHostCapacity).
func resolveProcessHostCapacity() (hostCapacityResolution, error) {
	return resolveHostCapacity(os.LookupEnv)
}

// processHostCapacity is this process's host capacity, resolved lazily and
// once, on first use (the first host-dispatch marker or fishhawk_doctor call),
// like processHostLabel. Config.internal and RunHostDispatcher wire it.
var processHostCapacity = sync.OnceValues(resolveProcessHostCapacity)

// capacityGroupKeyFor is the host capacity group key for label:
// concurrency.CapacityGroupKey, mirrored. An empty label is the server's
// unknown host.
func capacityGroupKeyFor(label string) string {
	if label == "" {
		label = unknownHostLabel
	}
	return hostScopePrefix + label + ":" + capacityGroupName
}
