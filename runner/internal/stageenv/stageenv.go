// Package stageenv allocates the host-local per-stage environment an
// acceptance stage opts into with `target.stage_environment` (ADR-115, #4019):
// a 10-port block guarded by an exclusive flock and a bind check, a namespace
// token, and the three FISHHAWK_STAGE_* variables the named provisioner's
// hooks and the acceptance agent consume. It also owns the authority helpers
// that rebind the declared target to the allocated port and back.
//
// The runner is unix-only, so this package uses flock(2), O_NOFOLLOW and
// syscall.Stat_t directly. Contract: README.md.
package stageenv

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// BlockSize is the number of consecutive ports in one stage's block. The
// stage's preview binds the block's first port (FISHHAWK_STAGE_PORT_BASE);
// the rest are the project's to use for companion services.
const BlockSize = 10

// Environment variable names. PoolEnv configures the runner; the other three
// are exported to the provision and teardown hooks and to the agent.
const (
	PoolEnv      = "FISHHAWK_STAGE_PORT_POOL"
	EnvPortBase  = "FISHHAWK_STAGE_PORT_BASE"
	EnvNamespace = "FISHHAWK_STAGE_NAMESPACE"
	EnvStageID   = "FISHHAWK_STAGE_ID"
)

// Sentinel errors. Callers classify with errors.Is; every returned error wraps
// at most one of them and carries the detail an operator needs to act.
var (
	// ErrUnsupportedHost: the declared target host is not `localhost`
	// (any case) or the literal `127.0.0.1`, so no loopback port can be
	// bound for it.
	ErrUnsupportedHost = errors.New("stageenv: target host must be localhost or 127.0.0.1 with a port")
	// ErrLockDirUnsafe: the lock directory is not a real directory owned
	// by the runner uid with no group or other permission bits.
	ErrLockDirUnsafe = errors.New("stageenv: lock directory unsafe")
	// ErrLockFileUnsafe: a block's lock file is a symlink or not a
	// regular file.
	ErrLockFileUnsafe = errors.New("stageenv: lock file unsafe")
	// ErrPoolExhausted: every block in the pool is held by another stage
	// or has a port in use.
	ErrPoolExhausted = errors.New("stageenv: port pool exhausted")
)

// Pool is an inclusive port range [Lo, Hi], aligned to BlockSize at both
// ends so a block's identity is its absolute base port.
type Pool struct {
	Lo, Hi int
}

// DefaultPool is used when FISHHAWK_STAGE_PORT_POOL is unset. It sits below
// the Linux (32768-60999) and IANA/macOS (49152-65535) ephemeral ranges.
var DefaultPool = Pool{Lo: 24000, Hi: 25999}

// String renders the pool in its FISHHAWK_STAGE_PORT_POOL form.
func (p Pool) String() string {
	return fmt.Sprintf("%d-%d", p.Lo, p.Hi)
}

func (p Pool) blocks() int {
	return (p.Hi - p.Lo + 1) / BlockSize
}

// ParsePool parses a FISHHAWK_STAGE_PORT_POOL value, `<lo>-<hi>`. Every
// refusal names the variable.
func ParsePool(s string) (Pool, error) {
	loS, hiS, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return Pool{}, fmt.Errorf("%s=%q: want <lo>-<hi>, e.g. %s", PoolEnv, s, DefaultPool)
	}
	lo, loErr := strconv.Atoi(strings.TrimSpace(loS))
	hi, hiErr := strconv.Atoi(strings.TrimSpace(hiS))
	if loErr != nil || hiErr != nil {
		return Pool{}, fmt.Errorf("%s=%q: want <lo>-<hi> with numeric ports, e.g. %s", PoolEnv, s, DefaultPool)
	}
	if err := validatePool(lo, hi); err != nil {
		return Pool{}, err
	}
	return Pool{Lo: lo, Hi: hi}, nil
}

// validatePool is shared by ParsePool and Allocate, so a hand-built Pool
// meets the same rules as a configured one.
func validatePool(lo, hi int) error {
	if lo < 1024 {
		return fmt.Errorf("%s=%d-%d: lo %d is a privileged port; want lo >= 1024", PoolEnv, lo, hi, lo)
	}
	if hi > 65535 {
		return fmt.Errorf("%s=%d-%d: hi %d exceeds 65535", PoolEnv, lo, hi, hi)
	}
	if lo > hi {
		return fmt.Errorf("%s=%d-%d: lo is greater than hi", PoolEnv, lo, hi)
	}
	if hi-lo+1 < BlockSize {
		return fmt.Errorf("%s=%d-%d: pool is narrower than one %d-port block", PoolEnv, lo, hi, BlockSize)
	}
	if lo%BlockSize != 0 || (hi+1)%BlockSize != 0 {
		return fmt.Errorf("%s=%d-%d: pool must be aligned to %d-port blocks (lo a multiple of %d, hi one below a multiple of %d), so every runner on the host agrees on block identity", PoolEnv, lo, hi, BlockSize, BlockSize, BlockSize)
	}
	return nil
}

// Namespace returns the stage's isolation token: "fh" plus the first 16
// lowercase hex characters of sha256(stageID). Projects prefix database,
// schema, container, pid-file and cache names with it.
func Namespace(stageID string) string {
	sum := sha256.Sum256([]byte(stageID))
	return "fh" + hex.EncodeToString(sum[:])[:16]
}

// startBlock is the pool-relative block index a stage's walk starts at, so
// concurrent stages usually try different blocks first.
func startBlock(stageID string, nBlocks int) int {
	sum := sha256.Sum256([]byte(stageID))
	return int(binary.BigEndian.Uint64(sum[:8]) % uint64(nBlocks))
}

// TargetHost returns the host of a declared `localhost:<port>` (ASCII
// case-insensitive) or `127.0.0.1:<port>` authority, spelled as declared, or
// ErrUnsupportedHost for anything else (another 127/8 literal, ::1, a missing
// or invalid port, a remote host).
func TargetHost(declared string) (string, error) {
	host, port, err := net.SplitHostPort(declared)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %v", ErrUnsupportedHost, declared, err)
	}
	if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("%w: %q: port must be 1-65535", ErrUnsupportedHost, declared)
	}
	if loopbackBindAddrs(host) == nil {
		return "", fmt.Errorf("%w: %q", ErrUnsupportedHost, declared)
	}
	return host, nil
}

// RebindTargetHost returns `<declared host>:<portBase>`, keeping the declared
// host spelling.
func RebindTargetHost(declared string, portBase int) (string, error) {
	host, err := TargetHost(declared)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(portBase)), nil
}

// loopbackBindAddrs returns every loopback address a dial to host can reach:
// 127.0.0.1 for `127.0.0.1`; 127.0.0.1 and ::1 for `localhost` (RFC 6761
// §6.3: either family, and Go's dialer may try ::1 first); nil otherwise.
func loopbackBindAddrs(host string) []string {
	switch {
	case host == "127.0.0.1":
		return []string{"127.0.0.1"}
	case strings.EqualFold(host, "localhost"):
		return []string{"127.0.0.1", "::1"}
	default:
		return nil
	}
}

// RewriteAuthority replaces every occurrence of from in text that is not
// followed by another digit (so `localhost:8090` never matches inside
// `localhost:80901`) and returns the result with the replacement count. It
// works in either direction: declared to allocated for the prompt, allocated
// to declared for persisted scenario rows.
func RewriteAuthority(text, from, to string) (string, int) {
	if from == "" {
		return text, 0
	}
	var b strings.Builder
	n := 0
	rest := text
	for {
		i := strings.Index(rest, from)
		if i < 0 {
			break
		}
		end := i + len(from)
		b.WriteString(rest[:i])
		if end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			b.WriteString(from)
		} else {
			b.WriteString(to)
			n++
		}
		rest = rest[end:]
	}
	if n == 0 {
		return text, 0
	}
	b.WriteString(rest)
	return b.String(), n
}

// Allocator hands out port blocks from Pool, serialised across every process
// on the host through flock'd files in LockDir.
type Allocator struct {
	// LockDir holds one `port-<absolute base>.lock` file per block. It is
	// created 0700 and refused unless it is a real directory owned by the
	// runner uid with no group or other permission bits. Runners on one
	// host must share it (the default is under $TMPDIR).
	LockDir string
	// Pool is the port range to allocate from.
	Pool Pool
	// Listen probes one port; nil means net.Listen("tcp", addr).
	Listen func(addr string) (net.Listener, error)

	// uid is the test seam for the runner uid; nil means os.Getuid.
	uid func() int
}

func (a *Allocator) uidOrDefault() int {
	if a.uid != nil {
		return a.uid()
	}
	return os.Getuid()
}

func (a *Allocator) listen(addr string) (net.Listener, error) {
	if a.Listen != nil {
		return a.Listen(addr)
	}
	return net.Listen("tcp", addr)
}

// Lease is one stage's allocated block. Its flock is held until Release.
type Lease struct {
	portBase  int
	namespace string
	stageID   string

	mu   sync.Mutex
	file *os.File
}

// PortBase is the block's first port.
func (l *Lease) PortBase() int { return l.portBase }

// Namespace is the stage's isolation token (see Namespace).
func (l *Lease) Namespace() string { return l.namespace }

// StageID is the stage the lease was allocated for.
func (l *Lease) StageID() string { return l.stageID }

// Env returns exactly the three FISHHAWK_STAGE_* KEY=VALUE entries, in a
// fixed order: port base, namespace, stage id.
func (l *Lease) Env() []string {
	return []string{
		EnvPortBase + "=" + strconv.Itoa(l.portBase),
		EnvNamespace + "=" + l.namespace,
		EnvStageID + "=" + l.stageID,
	}
}

// Release drops the block's flock by closing the lock file. It is idempotent
// and nil-safe. The lock file itself is never unlinked: unlinking a flock'd
// path would let a new opener lock a different inode at the same name.
func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// Allocate leases a free block for stageID whose every port is bindable on
// every loopback address host can dial. host is the declared target host
// (TargetHost's result).
func (a *Allocator) Allocate(stageID, host string) (*Lease, error) {
	addrs := loopbackBindAddrs(host)
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: host %q", ErrUnsupportedHost, host)
	}
	if err := validatePool(a.Pool.Lo, a.Pool.Hi); err != nil {
		return nil, err
	}
	if err := a.checkLockDir(); err != nil {
		return nil, err
	}

	n := a.Pool.blocks()
	start := startBlock(stageID, n)
	locked, busy := 0, 0
	for i := 0; i < n; i++ {
		base := a.Pool.Lo + ((start+i)%n)*BlockSize
		f, err := a.lockBlock(base)
		if err != nil {
			return nil, err
		}
		if f == nil {
			locked++
			continue
		}
		if !a.blockPortsFree(addrs, base) {
			_ = f.Close()
			busy++
			continue
		}
		return &Lease{portBase: base, namespace: Namespace(stageID), stageID: stageID, file: f}, nil
	}
	return nil, fmt.Errorf("%w: %s has %d blocks: %d held by other stages, %d with a port in use on %s; widen %s or wait for a stage to finish",
		ErrPoolExhausted, a.Pool, n, locked, busy, strings.Join(addrs, " and "), PoolEnv)
}

// checkLockDir creates LockDir 0700 if absent, then refuses it unless Lstat
// shows a real directory owned by the runner uid with no group or other
// permission bits. An unsafe directory is refused, never repaired: nothing in
// this package calls Chmod.
func (a *Allocator) checkLockDir() error {
	// MkdirAll's own error is not final: on a pre-existing non-directory it
	// fails with ENOTDIR, and the Lstat guards below classify that path
	// (naming what was found) as ErrLockDirUnsafe.
	mkdirErr := os.MkdirAll(a.LockDir, 0o700)
	dirInfo, err := os.Lstat(a.LockDir)
	if err != nil {
		if mkdirErr != nil {
			err = mkdirErr
		}
		return fmt.Errorf("stageenv: create lock directory %s: %w", a.LockDir, err)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("%w: %s is not a directory (mode %s); remove it or point TMPDIR at a per-user directory", ErrLockDirUnsafe, a.LockDir, dirInfo.Mode())
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: %s: owner unavailable", ErrLockDirUnsafe, a.LockDir)
	}
	if dirStat.Uid != uint32(a.uidOrDefault()) {
		return fmt.Errorf("%w: %s is owned by uid %d, not the runner uid %d; use a per-user TMPDIR shared by every runner of this user", ErrLockDirUnsafe, a.LockDir, dirStat.Uid, a.uidOrDefault())
	}
	if dirInfo.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s has mode %#o; group and other permission bits must be clear (want 0700, never repaired automatically)", ErrLockDirUnsafe, a.LockDir, dirInfo.Mode().Perm())
	}
	return nil
}

// lockBlock opens the block's lock file and takes an exclusive non-blocking
// flock. It returns (nil, nil) when another holder has the block.
func (a *Allocator) lockBlock(base int) (*os.File, error) {
	path := filepath.Join(a.LockDir, "port-"+strconv.Itoa(base)+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s is a symlink", ErrLockFileUnsafe, path)
		}
		return nil, fmt.Errorf("stageenv: open %s: %w", path, err)
	}
	// Checked on the opened handle (fstat), not the path.
	lockInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stageenv: stat %s: %w", path, err)
	}
	if !lockInfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %s is not a regular file (mode %s)", ErrLockFileUnsafe, path, lockInfo.Mode())
	}
	raw, err := f.SyscallConn()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stageenv: lock %s: %w", path, err)
	}
	var flockErr error
	if err := raw.Control(func(fd uintptr) {
		flockErr = syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB)
	}); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stageenv: lock %s: %w", path, err)
	}
	if flockErr != nil {
		_ = f.Close()
		if errors.Is(flockErr, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, fmt.Errorf("stageenv: flock %s: %w", path, flockErr)
	}
	return f, nil
}

// blockPortsFree reports whether every port of the block can be bound on
// every address in addrs. EADDRNOTAVAIL on ::1 counts as free for that
// address: the host has no IPv6 loopback, so nothing can listen or be
// dialled there. Any other Listen error marks the block busy.
func (a *Allocator) blockPortsFree(addrs []string, base int) bool {
	for port := base; port < base+BlockSize; port++ {
		for _, addr := range addrs {
			ln, err := a.listen(net.JoinHostPort(addr, strconv.Itoa(port)))
			if err != nil {
				if addr == "::1" && errors.Is(err, syscall.EADDRNOTAVAIL) {
					continue
				}
				return false
			}
			_ = ln.Close()
		}
	}
	return true
}
