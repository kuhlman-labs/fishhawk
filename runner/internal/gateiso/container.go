package gateiso

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// In-container mount points. The checkout is the working directory. The module
// cache is always a per-exec throwaway directory (cache.go); GOCACHE and the
// lint cache are either per-exec throwaway directories too (the bind form) or
// live in the runner process's cache volume at MountGateCache (the volume
// form, ContainerSpec.CacheVolume, cachevolume.go).
const (
	MountWork       = "/work"
	MountGoCache    = "/gocache"
	MountGoModCache = "/gomodcache"
	MountLintCache  = "/lintcache"
	MountPasswd     = "/etc/passwd"
)

// GateContainerMarker is pinned on EVERY container exec so in-gate code can
// tell it runs in the network-less gate container (pgtest fails closed there
// without a provisioned database instead of attempting testcontainers).
const GateContainerMarker = "FISHHAWK_GATE_CONTAINER=1"

// DefaultMaxMountDepth bounds the socket walk under each bind-mount source.
// A socket deeper than this is NOT detected — a documented, test-pinned limit
// (TestForbidSocketMounts_DepthBound), not a control.
const DefaultMaxMountDepth = 8

// ContainerSpec describes one gate container exec. BuildArgv renders it.
type ContainerSpec struct {
	Runtime Runtime
	Image   string
	// Name is the container name (NewContainerName); KillArgv removes it.
	Name string
	// Checkout, GoCache, GoModCache, LintCache are the four host-side
	// bind-mount sources, each guarded by ForbidSocketMounts. With
	// CacheVolume set only Checkout and GoModCache are required; GoCache and
	// LintCache are then neither rendered nor guarded.
	Checkout   string
	GoCache    string
	GoModCache string
	LintCache  string
	// CacheVolume is the runner process's gate cache volume (#3967), mounted
	// read-write at /gatecache in place of the GoCache and LintCache binds.
	// BuildArgv refuses any name not shaped like a cache volume name, so a
	// host path or the daemon socket can never ride in as the cache. Empty →
	// the bind form, byte-identical to the pre-#3967 argv.
	CacheVolume string
	// PasswdFile is an optional HOST file (WritePasswdFile) mounted
	// read-only at /etc/passwd; guarded by ForbidSocketMounts with the
	// other sources. Empty → no passwd mount.
	PasswdFile string
	// ServiceMounts are runner-provisioned service volumes (#2137), each
	// mounted read-only. BuildArgv refuses any volume not shaped like a
	// service volume name, so a host path or the daemon socket can never
	// ride in as a "volume".
	ServiceMounts []ServiceMount
	// UID/GID own the bind-mount writes (--user uid:gid; rootless podman uses
	// --userns=keep-id instead).
	UID int
	GID int
	// Env is the in-container environment (ContainerEnv), passed via -e.
	// BuildArgv composes the /work safe.directory pin (#4390) onto it, after
	// any GIT_CONFIG_* pairs already present, and refuses a malformed or
	// incomplete GIT_CONFIG_COUNT/KEY_n/VALUE_n set (ErrContainerSpec).
	Env []string
	// Argv is the gate command executed after `--entrypoint ''` resets the
	// image's ENTRYPOINT.
	Argv []string
	// Resources are the optional runtime bounds (#5663), rendered as
	// --memory=<m> / --cpus=<c> after --security-opt=no-new-privileges. The
	// zero value renders no token, so the argv is byte-identical to an
	// unbounded runner; BuildArgv refuses a malformed value (ErrContainerSpec).
	Resources Resources
	// RetainOnExit keeps the container after its command exits (ADR-102 A2,
	// #5807): BuildArgv omits --rm and labels the container
	// GateContainerLabel right after --name, so the runner can read the
	// runtime's own State.OOMKilled (OOMKilledInspectArgv) before removing it
	// itself (KillArgv). Only a memory-bounded runner sets it. The zero value
	// renders `run --rm --name <name>`, byte-identical to the pre-#5807 argv.
	RetainOnExit bool
}

// GateContainerLabel marks a retained gate container (RetainOnExit) so an
// operator can find one a crashed runner left behind (an EXITED container
// carrying it is safe to `rm`). It is a fixed runner-authored token.
const GateContainerLabel = "org.fishhawk.gate-container=1"

// ServiceMount is one read-only service volume in the gate container.
type ServiceMount struct {
	// Volume must match fishhawk-gate-svc-<12 hex> (PostgresService.Name).
	Volume string
	// Target is the absolute, clean, non-root in-container mount point.
	Target string
	// ReadOnly must be true; a writable service mount is refused.
	ReadOnly bool
}

// validate refuses every ServiceMount BuildArgv must not render.
func (m ServiceMount) validate() error {
	switch {
	case !serviceNamePattern.MatchString(m.Volume):
		return fmt.Errorf("service mount volume %q refused: not a gate service volume (%s)", m.Volume, serviceNamePattern)
	case !filepath.IsAbs(m.Target) || filepath.Clean(m.Target) != m.Target || m.Target == "/":
		return fmt.Errorf("service mount target %q refused: must be an absolute, clean, non-root path", m.Target)
	case !m.ReadOnly:
		return fmt.Errorf("service mount %q refused: service mounts must be read-only", m.Volume)
	}
	return nil
}

// NewContainerName returns a fresh, runtime-legal container name.
func NewContainerName() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("gateiso: crypto/rand unavailable: " + err.Error())
	}
	return "fishhawk-gate-" + hex.EncodeToString(b[:])
}

// MountPolicy parameterises ForbidSocketMounts.
type MountPolicy struct {
	// Permitted are the roots a SYMLINKED source may resolve into; a source
	// whose resolved path differs from its literal path and lies outside
	// every permitted root is refused.
	Permitted []string
	// DaemonSocket is the detected runtime socket (Runtime.SocketPath); a
	// source equal to or containing it is refused.
	DaemonSocket string
	// MaxDepth bounds the socket walk (0 → DefaultMaxMountDepth).
	MaxDepth int
}

// forbiddenRoots are refused as resolved mount prefixes: daemon sockets and
// other runtime state live here on every supported host (macOS /var/run
// resolves to /private/var/run and is matched after resolution).
var forbiddenRoots = []string{"/run", "/var/run"}

// ForbidSocketMounts refuses any bind-mount source that could hand the gate
// container a daemon socket. Every source is resolved with EvalSymlinks
// first, so an innocuously named symlink cannot dodge the checks; a source is
// refused when it is empty or relative, unresolvable, resolved under /run or
// /var/run, a symlink resolving outside policy.Permitted, itself a socket,
// equal to or containing policy.DaemonSocket, or a directory containing a
// socket (a symlink whose target is a socket counts) within policy.MaxDepth.
// The walk never follows symlinks into other trees.
func ForbidSocketMounts(policy MountPolicy, sources ...string) error {
	maxDepth := policy.MaxDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxMountDepth
	}
	forbidden := resolvedRoots(forbiddenRoots)
	permitted := resolvedRoots(policy.Permitted)
	var daemon string
	if policy.DaemonSocket != "" {
		daemon = policy.DaemonSocket
		if r, err := filepath.EvalSymlinks(policy.DaemonSocket); err == nil {
			daemon = r
		}
	}
	for _, src := range sources {
		if src == "" || !filepath.IsAbs(src) {
			return fmt.Errorf("mount source %q refused: must be an absolute path", src)
		}
		resolved, err := filepath.EvalSymlinks(src)
		if err != nil {
			return fmt.Errorf("mount source %q refused: unresolvable: %w", src, err)
		}
		for _, root := range forbidden {
			if underRoot(resolved, root) {
				return fmt.Errorf("mount source %q refused: resolves to %q under forbidden root %q", src, resolved, root)
			}
		}
		if resolved != filepath.Clean(src) {
			ok := false
			for _, root := range permitted {
				if underRoot(resolved, root) {
					ok = true
					break
				}
			}
			if !ok {
				return fmt.Errorf("mount source %q refused: symlink resolves to %q outside the permitted roots %v", src, resolved, policy.Permitted)
			}
		}
		fi, err := os.Lstat(resolved)
		if err != nil {
			return fmt.Errorf("mount source %q refused: cannot stat %q: %w", src, resolved, err)
		}
		if fi.Mode()&os.ModeSocket != 0 {
			return fmt.Errorf("mount source %q refused: %q is a unix socket", src, resolved)
		}
		if daemon != "" && (resolved == daemon || underRoot(daemon, resolved)) {
			return fmt.Errorf("mount source %q refused: contains the runtime daemon socket %q", src, daemon)
		}
		if !fi.IsDir() {
			continue
		}
		if err := walkForSockets(resolved, maxDepth); err != nil {
			return fmt.Errorf("mount source %q refused: %w", src, err)
		}
	}
	return nil
}

// walkForSockets refuses the first socket found under root within maxDepth
// components. Directory entries at maxDepth are not descended; symlink
// entries are Stat'd (following) to catch a link to a socket but are never
// descended into.
func walkForSockets(root string, maxDepth int) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("cannot walk %q for sockets: %w", path, err)
		}
		if path == root {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		depth := strings.Count(rel, string(filepath.Separator)) + 1
		t := d.Type()
		switch {
		case t&os.ModeSocket != 0:
			return fmt.Errorf("%q is a unix socket (depth %d)", path, depth)
		case t&os.ModeSymlink != 0:
			if fi, serr := os.Stat(path); serr == nil && fi.Mode()&os.ModeSocket != 0 {
				return fmt.Errorf("%q is a symlink to unix socket %q (depth %d)", path, fi.Name(), depth)
			}
			return nil
		case d.IsDir():
			if depth >= maxDepth {
				return filepath.SkipDir
			}
		}
		return nil
	})
}

// resolvedRoots EvalSymlinks each root, keeping the literal when unresolvable
// (a missing /var/run on a host without it matches nothing).
func resolvedRoots(roots []string) []string {
	out := make([]string, 0, len(roots)*2)
	for _, r := range roots {
		if r == "" {
			continue
		}
		out = append(out, filepath.Clean(r))
		if res, err := filepath.EvalSymlinks(r); err == nil && res != filepath.Clean(r) {
			out = append(out, res)
		}
	}
	return out
}

// underRoot reports whether path equals root or lies beneath it by PATH
// COMPONENT (so /runway is not under /run).
func underRoot(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	if root == string(filepath.Separator) {
		return true
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

// ErrContainerSpec is wrapped by BuildArgv for an incomplete spec.
var ErrContainerSpec = errors.New("incomplete container spec")

// Endpoint binding. DetectRuntime validates the endpoint the CLI would talk
// to at SELECTION time, but the CLI re-resolves its endpoint on EVERY
// invocation from mutable state — the active docker context
// (~/.docker/config.json, `docker context use`), DOCKER_HOST/DOCKER_CONTEXT,
// CONTAINER_HOST/CONTAINER_CONNECTION, containers.conf — so a context switch
// between two gates would otherwise send the next bind-mount request to a
// daemon nobody validated. Every runtime invocation the runner builds
// therefore BINDS the validated socket explicitly, in the argv (EndpointArgs:
// `docker --host unix://<socket>` / `podman --url unix://<socket>`, the
// global flag that overrides the context store and the environment) AND in
// the exec environment (BindEndpointEnv: the override variables dropped and
// DOCKER_HOST / CONTAINER_HOST re-pinned to the same socket). A Runtime with
// no validated SocketPath cannot be rendered at all.
//
// The same seam pins the CLI's CONFIG dir (E51.26 / #4046): an inherited
// DOCKER_CONFIG / REGISTRY_AUTH_FILE is dropped and DOCKER_CONFIG (plus
// podman's REGISTRY_AUTH_FILE) re-pinned to the docker config the runner
// chose (DockerConfig), so no runtime call reaches the operator's
// interactive credential store.

// endpointOverrideVars are the environment variables through which the
// docker / podman CLI's effective endpoint can be redirected; BindEndpointEnv
// drops every one of them before re-pinning the validated socket.
var endpointOverrideVars = []string{"DOCKER_HOST", "DOCKER_CONTEXT", "CONTAINER_HOST", "CONTAINER_CONNECTION"}

// configOverrideVars are the environment variables through which the CLI's
// config dir (and with it its credential store) can be redirected;
// BindEndpointEnv drops both before re-pinning the runner's choice.
var configOverrideVars = []string{"DOCKER_CONFIG", "REGISTRY_AUTH_FILE"}

// EndpointArgs returns the runtime CLI's global endpoint flag bound to the
// validated socket: the tokens go between the binary and the subcommand. It
// fails (ErrContainerSpec) for an unsupported kind or an empty SocketPath.
func (r Runtime) EndpointArgs() ([]string, error) {
	if r.SocketPath == "" {
		return nil, fmt.Errorf("%w: runtime %q has no validated socket path to bind", ErrContainerSpec, r.Kind)
	}
	switch r.Kind {
	case KindDocker:
		return []string{"--host", "unix://" + r.SocketPath}, nil
	case KindPodman:
		return []string{"--url", "unix://" + r.SocketPath}, nil
	}
	return nil, fmt.Errorf("%w: runtime kind %q", ErrContainerSpec, r.Kind)
}

// BindEndpointEnv returns base with every endpoint and config override
// variable removed, the validated socket re-pinned (DOCKER_HOST for docker,
// CONTAINER_HOST for podman) and the CLI's config pinned to dockerConfigDir:
// DOCKER_CONFIG=<dir>, plus REGISTRY_AUTH_FILE=<dir>/config.json for podman.
// An empty or relative dockerConfigDir is refused (ErrContainerSpec): no
// runtime call may fall back to the operator's interactive config. It never
// reads the process environment; the caller supplies base (the runtime CLI
// needs PATH from it).
func (r Runtime) BindEndpointEnv(base []string, dockerConfigDir string) ([]string, error) {
	if r.SocketPath == "" {
		return nil, fmt.Errorf("%w: runtime %q has no validated socket path to bind", ErrContainerSpec, r.Kind)
	}
	if !filepath.IsAbs(dockerConfigDir) {
		return nil, fmt.Errorf("%w: runtime %q has no absolute docker config dir to pin (got %q)", ErrContainerSpec, r.Kind, dockerConfigDir)
	}
	pins := []string{"", "DOCKER_CONFIG=" + dockerConfigDir}
	switch r.Kind {
	case KindDocker:
		pins[0] = "DOCKER_HOST=unix://" + r.SocketPath
	case KindPodman:
		pins[0] = "CONTAINER_HOST=unix://" + r.SocketPath
		pins = append(pins, "REGISTRY_AUTH_FILE="+filepath.Join(dockerConfigDir, dockerConfigFile))
	default:
		return nil, fmt.Errorf("%w: runtime kind %q", ErrContainerSpec, r.Kind)
	}
	out := make([]string, 0, len(base)+len(pins))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(endpointOverrideVars, k) && !slices.Contains(configOverrideVars, k) {
			out = append(out, kv)
		}
	}
	return append(out, pins...), nil
}

// BuildArgv renders the runtime command line. It validates the cache volume,
// applies ForbidSocketMounts to every bind-mount source (the passwd file
// included) and validates every ServiceMount BEFORE emitting any -v token, and
// returns the refusal with no argv. The exact shape is:
//
//	<runtime> <endpoint…> run (--rm --name <name> | --name <name> --label org.fishhawk.gate-container=1)
//	  --network=none --cap-drop=ALL
//	  --security-opt=no-new-privileges [--memory=<m>] [--cpus=<c>] --workdir /work
//	  (--user uid:gid | --userns=keep-id)
//	  -v checkout:/work
//	  ( -v gocache:/gocache -v gomodcache:/gomodcache -v lintcache:/lintcache
//	  | -v gomodcache:/gomodcache -v <cache-volume>:/gatecache )
//	  [-v passwdfile:/etc/passwd:ro]
//	  [-v <service-volume>:<target>:ro…] -e K=V…
//	  -e GIT_CONFIG_COUNT=<n+1> -e GIT_CONFIG_KEY_<n>=safe.directory
//	  -e GIT_CONFIG_VALUE_<n>=/work --entrypoint '' <image> <argv…>
//
// The first alternative is the bind form (CacheVolume empty); the second the
// volume form, whose cache mount is read-write. The `run` alternatives are
// RetainOnExit false (the default, removed on exit) and true (retained and
// labelled, for the ADR-102 A2 OOM inspect).
//
// --entrypoint with an EMPTY value precedes the image so an image whose ENTRYPOINT is git
// (docker.io/alpine/git) cannot swallow or reinterpret the gate command; the
// full argv is supplied explicitly after the image.
func (s ContainerSpec) BuildArgv(policy MountPolicy) ([]string, error) {
	bin := s.Runtime.Kind.Binary()
	switch {
	case bin == "":
		return nil, fmt.Errorf("%w: runtime kind %q", ErrContainerSpec, s.Runtime.Kind)
	case s.Image == "":
		return nil, fmt.Errorf("%w: image is empty", ErrContainerSpec)
	case s.Name == "":
		return nil, fmt.Errorf("%w: container name is empty", ErrContainerSpec)
	case len(s.Argv) == 0:
		return nil, fmt.Errorf("%w: argv is empty", ErrContainerSpec)
	case s.CacheVolume != "" && (s.Checkout == "" || s.GoModCache == ""):
		return nil, fmt.Errorf("%w: every mount source (checkout, gomodcache) must be set", ErrContainerSpec)
	case s.CacheVolume == "" && (s.Checkout == "" || s.GoCache == "" || s.GoModCache == "" || s.LintCache == ""):
		return nil, fmt.Errorf("%w: every mount source (checkout, gocache, gomodcache, lintcache) must be set", ErrContainerSpec)
	}
	endpoint, err := s.Runtime.EndpointArgs()
	if err != nil {
		return nil, err
	}
	if s.CacheVolume != "" {
		if err := (CacheVolume{Name: s.CacheVolume}).validate(); err != nil {
			return nil, err
		}
	}
	sources := []string{s.Checkout, s.GoCache, s.GoModCache, s.LintCache}
	if s.CacheVolume != "" {
		sources = []string{s.Checkout, s.GoModCache}
	}
	if s.PasswdFile != "" {
		sources = append(sources, s.PasswdFile)
	}
	if err := ForbidSocketMounts(policy, sources...); err != nil {
		return nil, err
	}
	for _, m := range s.ServiceMounts {
		if err := m.validate(); err != nil {
			return nil, err
		}
	}
	if err := s.Resources.validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrContainerSpec, err)
	}
	env, err := withGitSafeDirectory(s.Env, MountWork)
	if err != nil {
		return nil, err
	}
	argv := append([]string{bin}, endpoint...)
	if s.RetainOnExit {
		argv = append(argv, "run", "--name", s.Name, "--label", GateContainerLabel)
	} else {
		argv = append(argv, "run", "--rm", "--name", s.Name)
	}
	argv = append(argv, "--network=none", "--cap-drop=ALL", "--security-opt=no-new-privileges")
	argv = append(argv, s.Resources.Args()...)
	argv = append(argv, "--workdir", MountWork)
	argv = append(argv, userArgs(s.Runtime, s.UID, s.GID)...)
	if s.CacheVolume != "" {
		argv = append(argv,
			"-v", s.Checkout+":"+MountWork,
			"-v", s.GoModCache+":"+MountGoModCache,
			"-v", s.CacheVolume+":"+MountGateCache,
		)
	} else {
		argv = append(argv,
			"-v", s.Checkout+":"+MountWork,
			"-v", s.GoCache+":"+MountGoCache,
			"-v", s.GoModCache+":"+MountGoModCache,
			"-v", s.LintCache+":"+MountLintCache,
		)
	}
	if s.PasswdFile != "" {
		argv = append(argv, "-v", s.PasswdFile+":"+MountPasswd+":ro")
	}
	for _, m := range s.ServiceMounts {
		argv = append(argv, "-v", m.Volume+":"+m.Target+":ro")
	}
	for _, kv := range env {
		argv = append(argv, "-e", kv)
	}
	argv = append(argv, "--entrypoint", "", s.Image)
	argv = append(argv, s.Argv...)
	return argv, nil
}

// KillArgv is the command that removes the container after a timeout: killing
// the CLI does not stop the container, so the runner runs this on a detached
// context whenever the exec returns -1, and after every exec of a RetainOnExit
// container (#5807). It carries the same endpoint binding
// as BuildArgv, so cleanup reaches the daemon that ran the container and no
// other; it is nil when the runtime has no validated socket.
func (s ContainerSpec) KillArgv() []string {
	endpoint, err := s.Runtime.EndpointArgs()
	if err != nil {
		return nil
	}
	argv := append([]string{s.Runtime.Kind.Binary()}, endpoint...)
	return append(argv, "rm", "-f", s.Name)
}

// containerEnvPins are appended (drop-then-append) after the allow-list.
var containerEnvPins = []string{
	"HOME=/tmp",
	"GOPATH=/tmp/gopath",
	"GOCACHE=" + MountGoCache,
	"GOMODCACHE=" + MountGoModCache,
	"GOLANGCI_LINT_CACHE=" + MountLintCache,
	"GOPROXY=off",
	"GOTOOLCHAIN=local",
	"GIT_CONFIG_GLOBAL=/dev/null",
	"GIT_CONFIG_SYSTEM=/dev/null",
	GateContainerMarker,
}

// containerEnvAllowGo is the explicit set of Go variable names that cross into
// the container, admitted by EXACT match. It replaces a bare "GO" allow-prefix
// that forwarded every host-specific Go variable into a Linux container whose
// toolchain, GOROOT and GOOS/GOARCH are baked into the image (#4048): a
// toolchain-switching host exports a darwin GOROOT to the runner process, so
// the prefix put `-e GOROOT=<darwin toolchain>` in the argv and broke every
// in-container `go`; GOOS/GOARCH silently cross-compile; GOBIN, GOWORK, GOENV,
// GOTOOLDIR, GOCACHEPROG, GOCOVERDIR and GOTMPDIR name host paths that do not
// exist in the container; and the prefix also admitted GOOGLE_*. Only the
// platform-independent tuning knobs below survive. Keys the runner pins
// (GOPATH, GOCACHE, GOMODCACHE, GOLANGCI_LINT_CACHE, GOPROXY, GOTOOLCHAIN) need
// no entry: the pins drop-then-append them. GOFLAGS is admitted only through
// containerGoflags. Kept sorted, one per line.
var containerEnvAllowGo = map[string]struct{}{
	"GO111MODULE":  {},
	"GODEBUG":      {},
	"GOEXPERIMENT": {},
	"GOFIPS140":    {},
	"GOFLAGS":      {},
	"GOGC":         {},
	"GOMAXPROCS":   {},
	"GOMEMLIMIT":   {},
	"GOTRACEBACK":  {},
}

// containerEnvAllowed reports whether a sanitized-env key crosses into the
// container: TZ/LANG/TERM, LC_*, CGO_*, and the explicit containerEnvAllowGo
// name set (no bare GO prefix).
func containerEnvAllowed(key string) bool {
	switch key {
	case "TZ", "LANG", "TERM":
		return true
	}
	if strings.HasPrefix(key, "LC_") || strings.HasPrefix(key, "CGO_") {
		return true
	}
	_, ok := containerEnvAllowGo[key]
	return ok
}

// containerGoflags sanitizes a GOFLAGS value for the container. A field of the
// form -name=value / --name=value whose value is an absolute path (-modfile,
// -overlay, -pgo, -pkgdir, -toolexec, ...) names a host file that does not
// exist in the container, so it is dropped; bare and relative-valued flags are
// kept. A value carrying a quote character is dropped whole (fail closed): Go
// splits GOFLAGS with a quote-aware splitter, so a quoted field could hide a
// host path from the whitespace split below. ok is false when nothing survives,
// so the caller omits the key rather than emitting an empty GOFLAGS.
func containerGoflags(value string) (string, bool) {
	if strings.ContainsAny(value, `'"`) {
		return "", false
	}
	var kept []string
	for _, f := range strings.Fields(value) {
		if strings.HasPrefix(f, "-") {
			if _, v, ok := strings.Cut(f, "="); ok && strings.HasPrefix(v, "/") {
				continue
			}
		}
		kept = append(kept, f)
	}
	if len(kept) == 0 {
		return "", false
	}
	return strings.Join(kept, " "), true
}

// ContainerEnv projects the runner's sanitized gate env into the container:
// only the TZ/LANG/TERM/LC_*/CGO_* and explicit Go tuning-name (containerEnvAllowGo)
// allow-list survives, with GOFLAGS sanitized by containerGoflags, then the
// cache and toolchain pins are appended drop-then-append (HOME, GOPATH, GOCACHE,
// GOMODCACHE, GOLANGCI_LINT_CACHE, GOPROXY=off, GOTOOLCHAIN=local,
// GIT_CONFIG_GLOBAL/SYSTEM=/dev/null, FISHHAWK_GATE_CONTAINER=1), then extras
// drop-then-append so a caller-supplied value wins over both. The runner's
// image ref (WithGateImageEnv), a bounded gate's GOMAXPROCS / FISHHAWK_TEST_P
// pins (WithResourceEnv, #5663: lowered to the CPU bound's derived values,
// never raised), the volume form's cache env (WithCacheVolumeEnv) and then the
// service env (WithServiceEnv) are applied after all of it, in that order. An
// unbounded gate gets no resource pin: GOMAXPROCS stays the inherited value.
func ContainerEnv(sanitized []string, extras []string) []string {
	var out []string
	for _, kv := range sanitized {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !containerEnvAllowed(k) {
			continue
		}
		if k == "GOFLAGS" {
			clean, keep := containerGoflags(v)
			if !keep {
				continue
			}
			kv = k + "=" + clean
		}
		out = append(out, kv)
	}
	for _, kv := range containerEnvPins {
		out = dropThenAppend(out, kv)
	}
	for _, kv := range extras {
		if _, _, ok := strings.Cut(kv, "="); !ok {
			continue
		}
		out = dropThenAppend(out, kv)
	}
	return out
}

// GateImageRefEnvKey names the image the gate container runs, set by the
// runner on every container exec (WithGateImageEnv, #5453) so the in-gate
// scripts/test can name a stale image in its gate_image_stale line. It is
// deliberately NOT FISHHAWK_GATE_IMAGE: that is the runner's OWN configuration
// variable (gateImageEnvVar), which never crosses into the container. The
// value is an image reference (a tag, name@digest or a fishhawk-gate-build
// tag), never a credential, so it bypasses the containerEnvAllowed allow-list
// by design, exactly like the containerEnvPins.
const GateImageRefEnvKey = "FISHHAWK_GATE_IMAGE_REF"

// WithGateImageEnv returns a copy of env with FISHHAWK_GATE_IMAGE_REF=image
// applied drop-then-append, so the runner's resolved image wins over any
// sanitized or extra value of the key. An empty image leaves env unchanged
// (still a copy). It never mutates env.
func WithGateImageEnv(env []string, image string) []string {
	out := append([]string(nil), env...)
	if image == "" {
		return out
	}
	return dropThenAppend(out, GateImageRefEnvKey+"="+image)
}

// WithServiceEnv applies a provisioned service's env (PostgresService.GateEnv)
// LAST, drop-then-append over a ContainerEnv result, so neither the sanitized
// env nor extras can override the DSN the runner provisioned.
func WithServiceEnv(env, serviceEnv []string) []string {
	out := append([]string(nil), env...)
	for _, kv := range serviceEnv {
		if _, _, ok := strings.Cut(kv, "="); !ok {
			continue
		}
		out = dropThenAppend(out, kv)
	}
	return out
}

// gitEnvValue returns the value of the LAST key= entry in env (the runtime CLI
// gives the last -e for a key precedence). An entry with an empty value counts
// as present: git accepts an empty GIT_CONFIG_VALUE_n.
func gitEnvValue(env []string, key string) (string, bool) {
	var val string
	var found bool
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			val, found = v, true
		}
	}
	return val, found
}

// withGitSafeDirectory returns env with dir declared a git safe.directory
// through command-scope config: GIT_CONFIG_COUNT is raised by one and the new
// GIT_CONFIG_KEY_n=safe.directory / GIT_CONFIG_VALUE_n=dir pair is appended
// after the pairs already present, never over them. It never mutates env.
//
// Docker Desktop 4.95 presents a bind-mount root as uid 0, so git refuses /work
// as "detected dubious ownership" for the non-root gate user and Go VCS
// stamping fails every typecheck (#4390). Command scope is protected
// configuration (git-config(1) SCOPES), the only scope safe.directory honours
// besides the system and global files, so the pin survives the
// GIT_CONFIG_GLOBAL/SYSTEM=/dev/null pins (#3102). The exact dir value is
// deliberately narrower than scripts/test --in-gate-image's `*`.
// -buildvcs=false is rejected: it would silently degrade scripts/test's
// git-dependent legs.
//
// An existing GIT_CONFIG_COUNT that is not a decimal count of the
// GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n pairs present is refused
// (ErrContainerSpec) rather than repaired. A stale pair at index n or beyond is
// overwritten, so the safe.directory entry always wins its own index.
func withGitSafeDirectory(env []string, dir string) ([]string, error) {
	n := 0
	if v, ok := gitEnvValue(env, "GIT_CONFIG_COUNT"); ok {
		parsed, err := strconv.Atoi(v)
		if err != nil || v == "" || strings.Trim(v, "0123456789") != "" || parsed > len(env) {
			return nil, fmt.Errorf("%w: GIT_CONFIG_COUNT=%q is not a decimal count of the GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n pairs present", ErrContainerSpec, v)
		}
		n = parsed
	}
	for i := 0; i < n; i++ {
		for _, prefix := range []string{"GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_"} {
			if _, ok := gitEnvValue(env, prefix+strconv.Itoa(i)); !ok {
				return nil, fmt.Errorf("%w: GIT_CONFIG_COUNT=%d but %s%d is unset", ErrContainerSpec, n, prefix, i)
			}
		}
	}
	out := append([]string(nil), env...)
	out = dropThenAppend(out, "GIT_CONFIG_COUNT="+strconv.Itoa(n+1))
	out = dropThenAppend(out, "GIT_CONFIG_KEY_"+strconv.Itoa(n)+"=safe.directory")
	out = dropThenAppend(out, "GIT_CONFIG_VALUE_"+strconv.Itoa(n)+"="+dir)
	return out, nil
}

func dropThenAppend(env []string, kv string) []string {
	key, _, _ := strings.Cut(kv, "=")
	out := env[:0:0]
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k == key {
			continue
		}
		out = append(out, e)
	}
	return append(out, kv)
}
