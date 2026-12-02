package stageenv

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// helperEnv makes the test binary act as a lock-holding child process for
// TestAllocate_LockReleasedWhenHolderProcessExits.
const helperEnv = "STAGEENV_TEST_HOLD_LOCK_DIR"

func TestMain(m *testing.M) {
	if dir := os.Getenv(helperEnv); dir != "" {
		holdLockUntilStdinCloses(dir)
	}
	os.Exit(m.Run())
}

// holdLockUntilStdinCloses allocates the one block of a one-block pool,
// reports it, and exits WITHOUT Release once stdin closes, so only process
// exit can drop the flock.
func holdLockUntilStdinCloses(dir string) {
	a := &Allocator{LockDir: dir, Pool: Pool{Lo: 24000, Hi: 24009}, Listen: alwaysFree}
	lease, err := a.Allocate("holder", "127.0.0.1")
	if err != nil {
		fmt.Println("ERR", err)
		os.Exit(2)
	}
	fmt.Println("HELD", lease.PortBase())
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

type fakeListener struct{}

func (fakeListener) Accept() (net.Conn, error) { return nil, errors.New("fake listener") }
func (fakeListener) Close() error              { return nil }
func (fakeListener) Addr() net.Addr            { return &net.TCPAddr{} }

// alwaysFree is the Listen seam for tests that do not exercise the bind
// check, so host port usage cannot flake them.
func alwaysFree(string) (net.Listener, error) { return fakeListener{}, nil }

// lockDir returns a not-yet-existing lock directory path. Never t.TempDir()
// itself: testing.T.TempDir creates it 0777 &^ umask, which carries group and
// other bits the permission guard correctly refuses.
func lockDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "locks")
}

func newAllocator(t *testing.T, pool Pool) *Allocator {
	t.Helper()
	return &Allocator{LockDir: lockDir(t), Pool: pool, Listen: alwaysFree}
}

// mkdirMode creates dir and sets its mode explicitly, so umask cannot mask it.
func mkdirMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(dir, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
}

func assertNoLockFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("lock files were created in %s: %v", dir, entries)
	}
}

var onePool = Pool{Lo: 24000, Hi: 24009}

func TestParsePool(t *testing.T) {
	good := []struct {
		in   string
		want Pool
	}{
		{"24000-25999", DefaultPool},
		{" 24000-24009 ", Pool{Lo: 24000, Hi: 24009}},
		{"1030-1039", Pool{Lo: 1030, Hi: 1039}},
		{"65520-65529", Pool{Lo: 65520, Hi: 65529}},
	}
	for _, row := range good {
		got, err := ParsePool(row.in)
		if err != nil || got != row.want {
			t.Errorf("ParsePool(%q) = %v, %v; want %v", row.in, got, err, row.want)
		}
	}
	bad := []struct {
		in, wantMsg string
	}{
		{"", "want <lo>-<hi>"},
		{"24000", "want <lo>-<hi>"},
		{"24000-", "numeric"},
		{"-24009", "numeric"},
		{"a-b", "numeric"},
		{"24000-24009-1", "numeric"},
		{"1000-1009", "privileged"},
		{"65530-65539", "exceeds 65535"},
		{"24010-24009", "greater than"},
		{"24000-24005", "narrower than"},
		{"24005-24024", "aligned"},
		{"24000-24014", "aligned"},
	}
	for _, row := range bad {
		_, err := ParsePool(row.in)
		if err == nil {
			t.Errorf("ParsePool(%q) parsed; want a refusal", row.in)
			continue
		}
		if !strings.Contains(err.Error(), PoolEnv) || !strings.Contains(err.Error(), row.wantMsg) {
			t.Errorf("ParsePool(%q) = %v; want it to name %s and %q", row.in, err, PoolEnv, row.wantMsg)
		}
	}
}

func TestAllocate_RefusesInvalidPool(t *testing.T) {
	for _, pool := range []Pool{{}, {Lo: 24005, Hi: 24024}} {
		a := newAllocator(t, pool)
		lease, err := a.Allocate("stage", "localhost")
		if err == nil || !strings.Contains(err.Error(), PoolEnv) {
			t.Fatalf("Allocate with pool %v = %v, %v; want a %s refusal", pool, lease, err, PoolEnv)
		}
		if _, serr := os.Lstat(a.LockDir); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("lock directory touched for an invalid pool: %v", serr)
		}
	}
}

func TestAllocate_HeldBlockIsExclusive(t *testing.T) {
	a := newAllocator(t, onePool)
	leaseA, err := a.Allocate("stage-a", "localhost")
	if err != nil {
		t.Fatalf("stage A: %v", err)
	}
	if leaseB, err := a.Allocate("stage-b", "localhost"); !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("stage B while A holds the only block = %v, %v; want ErrPoolExhausted", leaseB, err)
	}
	leaseA.Release()
	leaseB, err := a.Allocate("stage-b", "localhost")
	if err != nil {
		t.Fatalf("stage B after A released: %v", err)
	}
	defer leaseB.Release()
	if leaseB.PortBase() != leaseA.PortBase() {
		t.Fatalf("stage B base = %d; want A's released base %d", leaseB.PortBase(), leaseA.PortBase())
	}
}

// sameStartIDs returns two stage ids whose walks start at the same block.
func sameStartIDs(t *testing.T, nBlocks int) (string, string) {
	t.Helper()
	first := "concurrent-0"
	for i := 1; i < 1000; i++ {
		id := "concurrent-" + strconv.Itoa(i)
		if startBlock(id, nBlocks) == startBlock(first, nBlocks) {
			return first, id
		}
	}
	t.Fatal("no stage id pair with the same start block")
	return "", ""
}

func TestAllocate_ConcurrentLeasesAreDisjoint(t *testing.T) {
	a := newAllocator(t, Pool{Lo: 24000, Hi: 24019})
	idA, idB := sameStartIDs(t, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	leases := make([]*Lease, 2)
	errs := make([]error, 2)
	for i, id := range []string{idA, idB} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			leases[i], errs[i] = a.Allocate(id, "127.0.0.1")
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("allocation %d: %v", i, err)
		}
		defer leases[i].Release()
	}
	if leases[0].PortBase() == leases[1].PortBase() {
		t.Fatalf("concurrent leases share base %d", leases[0].PortBase())
	}
}

func TestAllocate_OverlappingAlignedPoolsNeverShareABase(t *testing.T) {
	dir := lockDir(t)
	a := &Allocator{LockDir: dir, Pool: Pool{Lo: 24000, Hi: 24019}, Listen: alwaysFree}
	b := &Allocator{LockDir: dir, Pool: Pool{Lo: 24010, Hi: 24029}, Listen: alwaysFree}
	var got []int
	for _, id := range []string{"a1", "a2"} {
		l, err := a.Allocate(id, "localhost")
		if err != nil {
			t.Fatalf("pool A %s: %v", id, err)
		}
		defer l.Release()
		got = append(got, l.PortBase())
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{24000, 24010}) {
		t.Fatalf("pool A bases = %v; want [24000 24010]", got)
	}
	lb, err := b.Allocate("b1", "localhost")
	if err != nil {
		t.Fatalf("pool B first allocation: %v; want base 24020 (24010 is held by pool A)", err)
	}
	defer lb.Release()
	if lb.PortBase() != 24020 {
		t.Fatalf("pool B base = %d; want 24020", lb.PortBase())
	}
	if l, err := b.Allocate("b2", "localhost"); !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("pool B second allocation = %v, %v; want ErrPoolExhausted", l, err)
	}
}

// busyListener binds a kernel-chosen port on addr, so the busy socket is on a
// port that was free a moment ago and sits below 65530 (a whole block fits).
func busyListener(t *testing.T, addr string) net.Listener {
	t.Helper()
	for range 20 {
		ln, err := net.Listen("tcp", net.JoinHostPort(addr, "0"))
		if err != nil {
			if addr == "::1" {
				t.Skipf("host cannot listen on [::1]: %v (REPORT this skip)", err)
			}
			t.Fatal(err)
		}
		if ln.Addr().(*net.TCPAddr).Port < 65520 {
			t.Cleanup(func() { _ = ln.Close() })
			return ln
		}
		_ = ln.Close()
	}
	t.Fatal("no busy port below 65520")
	return nil
}

// poolStartingAt returns an aligned pool containing port's block and a stage
// id whose walk starts at that block.
func poolStartingAt(t *testing.T, port int) (Pool, string) {
	t.Helper()
	base := port - port%BlockSize
	lo := max(base-5*BlockSize, 1030)
	hi := min(lo+20*BlockSize-1, 65529)
	pool := Pool{Lo: lo, Hi: hi}
	idx := (base - lo) / BlockSize
	for i := range 10000 {
		id := "busy-" + strconv.Itoa(i)
		if startBlock(id, pool.blocks()) == idx {
			return pool, id
		}
	}
	t.Fatal("no stage id starting at the busy block")
	return Pool{}, ""
}

func TestAllocate_SkipsBusyPort(t *testing.T) {
	rows := []struct{ name, host, busyAddr string }{
		{"127.0.0.1 host, busy 127.0.0.1", "127.0.0.1", "127.0.0.1"},
		{"localhost host, busy 127.0.0.1", "localhost", "127.0.0.1"},
		{"localhost host, busy [::1]", "localhost", "::1"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			ln := busyListener(t, row.busyAddr)
			port := ln.Addr().(*net.TCPAddr).Port
			pool, id := poolStartingAt(t, port)
			a := &Allocator{LockDir: lockDir(t), Pool: pool} // real Listen
			lease, err := a.Allocate(id, row.host)
			if err != nil {
				t.Fatalf("Allocate: %v", err)
			}
			defer lease.Release()
			if busyBase := port - port%BlockSize; lease.PortBase() == busyBase {
				t.Fatalf("lease landed on block %d although port %d is in use on %s", busyBase, port, row.busyAddr)
			}
		})
	}
}

func listenErr(err syscall.Errno) error {
	return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", err)}
}

func TestAllocate_IPv6LoopbackUnavailableCountsFree(t *testing.T) {
	var mu sync.Mutex
	var probed []string
	a := newAllocator(t, onePool)
	a.Listen = func(addr string) (net.Listener, error) {
		mu.Lock()
		probed = append(probed, addr)
		mu.Unlock()
		if strings.HasPrefix(addr, "[::1]:") {
			return nil, listenErr(syscall.EADDRNOTAVAIL)
		}
		return fakeListener{}, nil
	}
	lease, err := a.Allocate("stage", "localhost")
	if err != nil {
		t.Fatalf("EADDRNOTAVAIL on [::1] = %v; want it counted free", err)
	}
	lease.Release()
	for port := 24000; port < 24010; port++ {
		for _, host := range []string{"127.0.0.1", "::1"} {
			if want := net.JoinHostPort(host, strconv.Itoa(port)); !slices.Contains(probed, want) {
				t.Fatalf("bind check never probed %s; probed %v", want, probed)
			}
		}
	}

	busyRows := []struct {
		name   string
		prefix string
		errno  syscall.Errno
	}{
		{"EACCES on [::1] is busy", "[::1]:", syscall.EACCES},
		{"EADDRNOTAVAIL on 127.0.0.1 is busy", "127.0.0.1:", syscall.EADDRNOTAVAIL},
	}
	for _, row := range busyRows {
		t.Run(row.name, func(t *testing.T) {
			a := newAllocator(t, onePool)
			a.Listen = func(addr string) (net.Listener, error) {
				if strings.HasPrefix(addr, row.prefix) {
					return nil, listenErr(row.errno)
				}
				return fakeListener{}, nil
			}
			if l, err := a.Allocate("stage", "localhost"); !errors.Is(err, ErrPoolExhausted) {
				t.Fatalf("Allocate = %v, %v; want ErrPoolExhausted", l, err)
			}
		})
	}
}

func TestAllocate_RefusesUnsupportedHost(t *testing.T) {
	for _, host := range []string{"127.0.0.2", "example.com", "", "::1"} {
		a := newAllocator(t, onePool)
		lease, err := a.Allocate("stage", host)
		if !errors.Is(err, ErrUnsupportedHost) {
			t.Fatalf("Allocate(host %q) = %v, %v; want ErrUnsupportedHost", host, lease, err)
		}
		if _, serr := os.Lstat(a.LockDir); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("host %q: lock directory was touched: %v", host, serr)
		}
	}
}

// TestAllocate_RefusesLockDirRegularFile is the IsDir guard's isolating
// fixture (approval condition C2): a regular file, mode 0700, owned by the
// runner uid, passes the owner and permission guards, so only IsDir refuses
// it. Without IsDir the lock-file open fails ENOTDIR, which is not
// ErrLockDirUnsafe.
func TestAllocate_RefusesLockDirRegularFile(t *testing.T) {
	a := newAllocator(t, onePool)
	if err := os.WriteFile(a.LockDir, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.LockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := a.Allocate("stage", "localhost")
	if !errors.Is(err, ErrLockDirUnsafe) || !strings.Contains(err.Error(), "not a directory (mode -rwx------)") {
		t.Fatalf("Allocate = %v, %v; want ErrLockDirUnsafe naming the mode", lease, err)
	}
	info, serr := os.Lstat(a.LockDir)
	if serr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o700 {
		t.Fatalf("lock path changed: %v, %v", info, serr)
	}
}

// TestAllocate_RefusesLockDirSymlink pins that a symlinked LockDir is refused.
// It does NOT isolate the IsDir guard: a symlink's own Lstat mode carries
// group/other bits (0777 on Linux, 0755 on macOS), so the permission guard
// refuses it too.
func TestAllocate_RefusesLockDirSymlink(t *testing.T) {
	target := filepath.Join(t.TempDir(), "real")
	mkdirMode(t, target, 0o700)
	a := newAllocator(t, onePool)
	if err := os.Symlink(target, a.LockDir); err != nil {
		t.Fatal(err)
	}
	if lease, err := a.Allocate("stage", "localhost"); !errors.Is(err, ErrLockDirUnsafe) {
		t.Fatalf("Allocate through a symlinked lock dir = %v, %v; want ErrLockDirUnsafe", lease, err)
	}
	assertNoLockFiles(t, target)
}

func TestAllocate_RefusesLockDirNotOwned(t *testing.T) {
	a := newAllocator(t, onePool)
	mkdirMode(t, a.LockDir, 0o700)
	want := os.Getuid() + 1
	a.uid = func() int { return want }
	lease, err := a.Allocate("stage", "localhost")
	if !errors.Is(err, ErrLockDirUnsafe) {
		t.Fatalf("Allocate = %v, %v; want ErrLockDirUnsafe", lease, err)
	}
	if msg := fmt.Sprintf("owned by uid %d, not the runner uid %d", os.Getuid(), want); !strings.Contains(err.Error(), msg) {
		t.Fatalf("refusal %q does not name both uids (%q)", err, msg)
	}
	assertNoLockFiles(t, a.LockDir)
}

func TestAllocate_RefusesLockDirGroupOrOtherBits(t *testing.T) {
	for _, mode := range []os.FileMode{0o750, 0o705, 0o770, 0o777} {
		t.Run(fmt.Sprintf("%#o", mode), func(t *testing.T) {
			a := newAllocator(t, onePool)
			mkdirMode(t, a.LockDir, mode)
			lease, err := a.Allocate("stage", "localhost")
			if !errors.Is(err, ErrLockDirUnsafe) || !strings.Contains(err.Error(), fmt.Sprintf("has mode %#o", mode)) {
				t.Fatalf("Allocate = %v, %v; want ErrLockDirUnsafe naming mode %#o", lease, err, mode)
			}
			info, serr := os.Lstat(a.LockDir)
			if serr != nil || info.Mode().Perm() != mode {
				t.Fatalf("lock dir mode after refusal = %v, %v; want %#o (refused, never chmod'ed)", info, serr, mode)
			}
			assertNoLockFiles(t, a.LockDir)
		})
	}
}

func TestAllocate_RefusesSymlinkedLockFile(t *testing.T) {
	a := newAllocator(t, onePool)
	mkdirMode(t, a.LockDir, 0o700)
	target := filepath.Join(t.TempDir(), "elsewhere.lock")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(a.LockDir, "port-24000.lock")); err != nil {
		t.Fatal(err)
	}
	if lease, err := a.Allocate("stage", "localhost"); !errors.Is(err, ErrLockFileUnsafe) {
		t.Fatalf("Allocate through a symlinked lock file = %v, %v; want ErrLockFileUnsafe", lease, err)
	}
}

func TestAllocate_RefusesNonRegularLockFile(t *testing.T) {
	a := newAllocator(t, onePool)
	mkdirMode(t, a.LockDir, 0o700)
	if err := syscall.Mkfifo(filepath.Join(a.LockDir, "port-24000.lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if lease, err := a.Allocate("stage", "localhost"); !errors.Is(err, ErrLockFileUnsafe) {
		t.Fatalf("Allocate with a FIFO lock file = %v, %v; want ErrLockFileUnsafe", lease, err)
	}
}

func TestAllocate_LockReleasedWhenHolderProcessExits(t *testing.T) {
	dir := lockDir(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"="+dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "HELD 24000" {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("child holder reported %q, %v; want HELD 24000", line, err)
	}
	a := &Allocator{LockDir: dir, Pool: onePool, Listen: alwaysFree}
	if l, err := a.Allocate("parent", "127.0.0.1"); !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("parent while child holds = %v, %v; want ErrPoolExhausted", l, err)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child: %v", err)
	}
	lease, err := a.Allocate("parent", "127.0.0.1")
	if err != nil {
		t.Fatalf("parent after the holder exited: %v", err)
	}
	defer lease.Release()
	if lease.PortBase() != 24000 {
		t.Fatalf("parent base = %d; want 24000", lease.PortBase())
	}
}

func TestLease_ReleaseIdempotent(t *testing.T) {
	a := newAllocator(t, onePool)
	lease, err := a.Allocate("stage", "localhost")
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	lease.Release()
	var nilLease *Lease
	nilLease.Release()
	again, err := a.Allocate("other", "localhost")
	if err != nil {
		t.Fatalf("allocate after release: %v", err)
	}
	again.Release()
}

func TestNamespace(t *testing.T) {
	ns := Namespace("stage-1")
	if !regexp.MustCompile(`^fh[0-9a-f]{16}$`).MatchString(ns) {
		t.Fatalf("Namespace = %q; want fh + 16 lowercase hex", ns)
	}
	sum := sha256.Sum256([]byte("stage-1"))
	if want := "fh" + hex.EncodeToString(sum[:8]); ns != want {
		t.Fatalf("Namespace = %q; want %q", ns, want)
	}
	if Namespace("stage-1") != ns {
		t.Fatal("Namespace is not deterministic")
	}
	if Namespace("stage-2") == ns {
		t.Fatal("distinct stage ids share a namespace")
	}
}

func TestLeaseEnv(t *testing.T) {
	a := newAllocator(t, onePool)
	lease, err := a.Allocate("stage-env", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if lease.PortBase() != 24000 || lease.StageID() != "stage-env" || lease.Namespace() != Namespace("stage-env") {
		t.Fatalf("accessors = %d %q %q", lease.PortBase(), lease.StageID(), lease.Namespace())
	}
	want := []string{
		"FISHHAWK_STAGE_PORT_BASE=24000",
		"FISHHAWK_STAGE_NAMESPACE=" + Namespace("stage-env"),
		"FISHHAWK_STAGE_ID=stage-env",
	}
	if got := lease.Env(); !slices.Equal(got, want) {
		t.Fatalf("Env = %v; want %v", got, want)
	}
}

func TestTargetHostAndRebind(t *testing.T) {
	ok := []struct{ declared, host, rebound string }{
		{"localhost:8090", "localhost", "localhost:24000"},
		{"LOCALHOST:8090", "LOCALHOST", "LOCALHOST:24000"},
		{"127.0.0.1:9000", "127.0.0.1", "127.0.0.1:24000"},
	}
	for _, row := range ok {
		host, err := TargetHost(row.declared)
		if err != nil || host != row.host {
			t.Errorf("TargetHost(%q) = %q, %v; want %q", row.declared, host, err, row.host)
		}
		rebound, err := RebindTargetHost(row.declared, 24000)
		if err != nil || rebound != row.rebound {
			t.Errorf("RebindTargetHost(%q) = %q, %v; want %q", row.declared, rebound, err, row.rebound)
		}
	}
	for _, declared := range []string{
		"127.0.0.2:9000", "[::1]:9000", "localhost", "localhost:0", "localhost:65536",
		"localhost:http", "staging.example.com:443", "",
	} {
		if host, err := TargetHost(declared); !errors.Is(err, ErrUnsupportedHost) {
			t.Errorf("TargetHost(%q) = %q, %v; want ErrUnsupportedHost", declared, host, err)
		}
		if rebound, err := RebindTargetHost(declared, 24000); !errors.Is(err, ErrUnsupportedHost) {
			t.Errorf("RebindTargetHost(%q) = %q, %v; want ErrUnsupportedHost", declared, rebound, err)
		}
	}
}

func TestRewriteAuthority(t *testing.T) {
	const declared, allocated = "localhost:8090", "localhost:24000"
	rows := []struct {
		in, want string
		n        int
	}{
		{"Target instance URL: http://localhost:8090\nGET http://localhost:8090/healthz", "Target instance URL: http://localhost:24000\nGET http://localhost:24000/healthz", 2},
		{"keep localhost:80901, move localhost:8090", "keep localhost:80901, move localhost:24000", 1},
		{"ends with localhost:8090", "ends with localhost:24000", 1},
		{"nothing to rewrite", "nothing to rewrite", 0},
	}
	for _, row := range rows {
		got, n := RewriteAuthority(row.in, declared, allocated)
		if got != row.want || n != row.n {
			t.Errorf("RewriteAuthority(%q) = %q, %d; want %q, %d", row.in, got, n, row.want, row.n)
		}
		if back, _ := RewriteAuthority(got, allocated, declared); back != row.in {
			t.Errorf("reverse rewrite of %q = %q; want %q", got, back, row.in)
		}
	}
	if got, n := RewriteAuthority("x", "", "y"); got != "x" || n != 0 {
		t.Errorf("empty from = %q, %d; want unchanged", got, n)
	}
}
