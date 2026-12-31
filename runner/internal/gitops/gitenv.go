package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This file holds the environment primitives that make the runner's own git
// safe beside concurrent stages in sibling worktrees of one repository
// (ADR-115 D2, #4648). Linked worktrees share $GIT_COMMON_DIR — its config,
// its refs and their lockfiles, and its object store — so a runner git child
// must never persist per-run state into the shared config, must tolerate a
// sibling briefly holding a ref lock, and must not start a repository-wide
// auto-maintenance pass under a sibling's feet.

// maintenancePins are the command-scope config entries every runner git child
// carries: maintenance.auto=false stops porcelain commands (commit, fetch,
// merge, ...) from launching `git maintenance run --auto`, and gc.auto=0
// disables the `git gc --auto` heuristics (git-config(1)). They ride as
// GIT_CONFIG_COUNT/KEY_n/VALUE_n entries, which are command scope and so beat
// repository-local config, and are never written to any config file.
var maintenancePins = [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}}

// signerReadGrace bounds the wait for a pipe left open after the signer
// settings were read.
const signerReadGrace = 250 * time.Millisecond

// gitConfigCountVar is git's command-scope config entry count (git >= 2.31).
const gitConfigCountVar = "GIT_CONFIG_COUNT"

// CommandPolicy selects exceptions at the owning operation. Ordinary Git
// (including partial-clone reads, filters and authenticated transports) keeps
// credential helpers. Only previously protected operations reset them.
type CommandPolicy uint8

// Ordinary, Materialize and Transport share the same eight settings.
// Distinct names keep the intent explicit at each call site.
const (
	Ordinary    CommandPolicy = iota
	Materialize               // checkout, hard reset, apply and worktree add
	Transport                 // fetch and network ls-remote

	// The policies from here on pin the signature programs (signerPins).
	SignerProbe // signing configuration and signed commit-tree
	FinalCommit
	OrdinaryPush
	Strict // conflict resolution, acceptance commit and guarded publication
)

// CommandOptions describes one Git invocation. Env contains only explicit
// runner additions (identity, private index, locale, hook tools or auth).
type CommandOptions struct {
	Dir, Binary string
	Cmd         func(context.Context, string, ...string) *exec.Cmd
	Policy      CommandPolicy
	Env         []string
}

// NewCommand builds a single-use Git child. The zero value runs ordinary
// hardened Git from PATH. Inherited GIT_CONFIG_PARAMETERS is never selected,
// since Git applies it after counted settings, including auth and maintenance.
// Construction failures surface through Run or Output without invoking
// even an injected command factory.
func NewCommand(ctx context.Context, opts CommandOptions, args ...string) *exec.Cmd {
	env, err := commandEnv(os.Environ(), opts.Env)
	if err != nil {
		return &exec.Cmd{Err: err, Env: []string{}}
	}
	prefix := commandPrefix(opts.Policy)
	if opts.Policy >= SignerProbe {
		signer, _, err := signerPins(ctx, opts, args)
		if err != nil {
			return &exec.Cmd{Err: err, Env: []string{}}
		}
		prefix = append(prefix, signer...)
	}
	factory := opts.Cmd
	if factory == nil {
		factory = exec.CommandContext
	}
	cmd := factory(ctx, orDefault(opts.Binary, "git"), append(prefix, args...)...)
	cmd.Dir, cmd.Env = opts.Dir, env
	return cmd
}

// signerSettings are Git's settings that name a signature program, as Git
// prints them, with the value that applies when the operator sets none. That is
// Git's default program. An empty key command runs nothing and signs nothing.
// The first two are one setting to Git.
var signerSettings = [][2]string{
	{"gpg.program", "gpg"},
	{"gpg.openpgp.program", "gpg"},
	{"gpg.x509.program", "gpgsm"},
	{"gpg.ssh.program", "ssh-keygen"},
	{"gpg.ssh.defaultkeycommand", ""},
}

// signerPins reads the signature programs once and pins every one of them,
// even when nothing names it, so a later config change has no effect. The
// program that uses the operator's key is the operator's choice: only system,
// global and command-scope values count. Values from the repository or its
// worktree, including files they include, are ignored and returned by setting
// name. A failed read fails the command instead of leaving the choice open.
func signerPins(ctx context.Context, opts CommandOptions, args []string) (pins, ignored []string, err error) {
	read := []string{"config", "--show-scope", "-z", "--get-regexp", `^gpg\.`}
	// Conditional includes in the operator's config depend on the directory.
	if len(args) > 1 && args[0] == "-C" {
		read = append([]string{"-C", args[1]}, read...)
	}
	cmd := NewCommand(ctx, CommandOptions{Dir: opts.Dir, Binary: opts.Binary, Env: opts.Env}, read...)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = signerReadGrace
	}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
		err = nil // nothing matches
	}
	if exit != nil && err != nil {
		// Hide the exit code. Callers would take it for their own command's.
		return nil, nil, fmt.Errorf("gitops: read signer settings: %v", err)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("gitops: read signer settings: %w", err)
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(out) == 0 {
		fields = nil
	}
	if len(fields)%2 != 0 {
		return nil, nil, errors.New("gitops: read signer settings: unexpected output")
	}
	trusted := map[string]string{}
	for i := 0; i < len(fields); i += 2 {
		key, value, _ := strings.Cut(fields[i+1], "\n")
		if !slices.ContainsFunc(signerSettings, func(s [2]string) bool { return s[0] == key }) {
			continue
		}
		switch fields[i] {
		case "system", "global", "command":
			if key == "gpg.program" {
				key = "gpg.openpgp.program"
			}
			trusted[key] = value
		default:
			if !slices.Contains(ignored, key) {
				ignored = append(ignored, key)
			}
		}
	}
	for _, s := range signerSettings {
		key, value := s[0], s[1]
		if key == "gpg.program" {
			key = "gpg.openpgp.program"
		}
		if set, ok := trusted[key]; ok {
			value = set // even if empty, as Git would
		}
		pins = append(pins, "-c", s[0]+"="+value)
	}
	return pins, ignored, nil
}

// IgnoredSignerSettings names the signature program settings in dir's
// repository config that signing Git calls ignore. It returns fixed setting
// names, never a value.
func IgnoredSignerSettings(ctx context.Context, dir string) []string {
	_, ignored, _ := signerPins(ctx, CommandOptions{Dir: dir}, nil)
	return ignored
}

func commandPrefix(policy CommandPolicy) []string {
	pairs := HardeningArgs()
	prefix := pairs[:0]
	for len(pairs) > 0 {
		key, _, _ := strings.Cut(pairs[1], "=")
		omit := key == "credential.helper" && policy != Strict ||
			key == "core.hooksPath" && (policy == FinalCommit || policy == OrdinaryPush) ||
			key == "commit.gpgsign" && (policy == FinalCommit || policy == SignerProbe)
		if !omit {
			prefix = append(prefix, pairs[:2]...)
		}
		pairs = pairs[2:]
	}
	return prefix
}

// configSlot recognizes only canonical, active Git command-scope slots.
func configSlot(key string, count int) (string, int, bool) {
	for _, prefix := range []string{"GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_"} {
		if raw, ok := strings.CutPrefix(key, prefix); ok {
			n, err := strconv.Atoi(raw)
			return prefix, n, err == nil && n >= 0 && n < count && strconv.Itoa(n) == raw
		}
	}
	return "", 0, false
}

func gitEnvAllowed(key string, count int) bool {
	switch key {
	case "HOME", "PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "TMP", "TEMP", "TERM", "TZ", "LANG",
		"SSH_AUTH_SOCK", "SSH_AGENT_PID", "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", "SSH_SK_PROVIDER",
		"GNUPGHOME", "GPG_TTY", "GPG_AGENT_INFO", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY",
		"DBUS_SESSION_BUS_ADDRESS", "KRB5CCNAME", "KRB5_CONFIG",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", gitConfigCountVar,
		"GIT_SSH_COMMAND", "GIT_SSH", "GIT_SSH_VARIANT", "GIT_ALLOW_PROTOCOL", "GIT_PROTOCOL_FROM_USER",
		"GIT_LFS_SKIP_SMUDGE", "GIT_PROXY_COMMAND", "GIT_HTTP_PROXY_AUTHMETHOD",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS",
		"GIT_SSL_NO_VERIFY", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH", "GIT_SSL_CERT", "GIT_SSL_KEY",
		"GIT_SSL_CERT_PASSWORD_PROTECTED", "GIT_PROXY_SSL_CAINFO", "GIT_PROXY_SSL_CERT", "GIT_PROXY_SSL_KEY":
		return true
	}
	_, _, active := configSlot(key, count)
	return active || strings.HasPrefix(key, "LC_") || strings.HasPrefix(key, "XDG_")
}

func commandEnv(parent, extra []string) ([]string, error) {
	count, err := inheritedConfigCount(parent)
	if err != nil {
		return nil, err
	}
	base := make([]string, 0, len(parent))
	for _, entry := range parent {
		key, _, _ := strings.Cut(entry, "=")
		if gitEnvAllowed(key, count) {
			base = append(base, entry)
		}
	}
	env, err := AppendConfigEnv(base)
	if err != nil {
		return nil, err
	}

	// ConfigEnv is a standalone set starting at zero. Append its active
	// entries after the operator's set, skipping just its maintenance prefix.
	n, err := inheritedConfigCount(extra)
	if err != nil {
		return nil, err
	}
	offset := 0
	if n >= len(maintenancePins) && maintenancePinsTrailing(extra, len(maintenancePins)) {
		offset = len(maintenancePins)
	}
	if !maintenancePinsTrailing(base, count) {
		count += len(maintenancePins)
	}
	for _, entry := range extra {
		key, value, _ := strings.Cut(entry, "=")
		switch {
		case key == gitConfigCountVar || key == "GIT_CONFIG_PARAMETERS":
			continue
		case strings.HasPrefix(key, "GIT_CONFIG_KEY_"), strings.HasPrefix(key, "GIT_CONFIG_VALUE_"):
			if prefix, i, ok := configSlot(key, n); ok && i >= offset {
				env = append(env, prefix+strconv.Itoa(count+i-offset)+"="+value)
			}
		default:
			env = append(env, entry)
		}
	}
	if n > offset {
		env = append(env, gitConfigCountVar+"="+strconv.Itoa(count+n-offset))
	}
	return append(env, NonInteractiveEnv()...), nil
}

// ConfigEnv returns a standalone command-scope set starting at zero.
// NewCommand composes it with inherited settings before execution.
func ConfigEnv(extra ...[2]string) []string {
	entries := make([][2]string, 0, len(maintenancePins)+len(extra))
	entries = append(append(entries, maintenancePins...), extra...)
	env := make([]string, 0, 1+2*len(entries))
	env = append(env, gitConfigCountVar+"="+strconv.Itoa(len(entries)))
	for i, kv := range entries {
		env = append(env,
			"GIT_CONFIG_KEY_"+strconv.Itoa(i)+"="+kv[0],
			"GIT_CONFIG_VALUE_"+strconv.Itoa(i)+"="+kv[1])
	}
	return env
}

// AppendConfigEnv extends environ's inherited command-scope config set with
// maintenancePins at indices n, n+1 (n = the inherited GIT_CONFIG_COUNT), so
// an operator's own GIT_CONFIG_* entries are preserved and the pins land after
// them. When the pins are already the trailing entries of the inherited set
// (a process InstallProcessGitConfig already ran in) environ is returned
// unchanged rather than duplicating them. A non-decimal or negative inherited
// count is an error naming the variable: git itself refuses to run under it.
//
// The effective value of a variable is its LAST occurrence in environ, the
// rule os/exec applies when it de-duplicates cmd.Env.
func AppendConfigEnv(environ []string) ([]string, error) {
	set, err := maintenancePinEntries(environ)
	if err != nil {
		return nil, err
	}
	if len(set) == 0 {
		return environ, nil
	}
	replaced := make(map[string]bool, len(set))
	for _, kv := range set {
		name, _, _ := strings.Cut(kv, "=")
		replaced[name] = true
	}
	out := make([]string, 0, len(environ)+len(set))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !replaced[name] {
			out = append(out, kv)
		}
	}
	return append(out, set...), nil
}

// InstallProcessGitConfig appends maintenancePins to the runner PROCESS
// environment (after any inherited GIT_CONFIG_COUNT set), so every later git
// child built from os.Environ() inherits them. It is idempotent: a process
// whose effective trailing entries are already the pins is left unchanged —
// the same check AppendConfigEnv uses. A malformed inherited count is
// returned as an error and nothing is changed.
func InstallProcessGitConfig() error {
	set, err := maintenancePinEntries(os.Environ())
	if err != nil {
		return err
	}
	// The entries are ordered KEY/VALUE pairs first and GIT_CONFIG_COUNT
	// last, so a partially-applied install never advertises a count whose
	// entries are absent.
	for _, kv := range set {
		name, value, _ := strings.Cut(kv, "=")
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("gitops: install process git config %s: %w", name, err)
		}
	}
	return nil
}

// maintenancePinEntries returns the NAME=value entries that append
// maintenancePins to environ's inherited command-scope config set — the
// KEY/VALUE pairs at indices n.. followed by the new GIT_CONFIG_COUNT — or nil
// when the pins are already its trailing entries.
func maintenancePinEntries(environ []string) ([]string, error) {
	n, err := inheritedConfigCount(environ)
	if err != nil {
		return nil, err
	}
	if maintenancePinsTrailing(environ, n) {
		return nil, nil
	}
	set := make([]string, 0, 1+2*len(maintenancePins))
	for j, kv := range maintenancePins {
		i := strconv.Itoa(n + j)
		set = append(set, "GIT_CONFIG_KEY_"+i+"="+kv[0], "GIT_CONFIG_VALUE_"+i+"="+kv[1])
	}
	return append(set, gitConfigCountVar+"="+strconv.Itoa(n+len(maintenancePins))), nil
}

// inheritedConfigCount parses environ's effective GIT_CONFIG_COUNT. Absent or
// empty is 0 (git reads an empty count as zero entries); anything other than
// a non-negative decimal integer is an error.
func inheritedConfigCount(environ []string) (int, error) {
	raw, ok := lookupEnv(environ, gitConfigCountVar)
	if !ok || raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || strings.ContainsAny(raw, "+-") {
		return 0, fmt.Errorf("gitops: inherited %s=%q is not a non-negative decimal count (git refuses to run under it)", gitConfigCountVar, raw)
	}
	return n, nil
}

// maintenancePinsTrailing reports whether the last len(maintenancePins)
// entries of environ's count-n command-scope set are exactly the pins, in
// order.
func maintenancePinsTrailing(environ []string, n int) bool {
	base := n - len(maintenancePins)
	if base < 0 {
		return false
	}
	for j, kv := range maintenancePins {
		i := strconv.Itoa(base + j)
		key, okK := lookupEnv(environ, "GIT_CONFIG_KEY_"+i)
		value, okV := lookupEnv(environ, "GIT_CONFIG_VALUE_"+i)
		if !okK || !okV || key != kv[0] || value != kv[1] {
			return false
		}
	}
	return true
}

// lookupEnv returns the value of the LAST name=... entry in environ.
func lookupEnv(environ []string, name string) (string, bool) {
	prefix := name + "="
	for i := len(environ) - 1; i >= 0; i-- {
		if strings.HasPrefix(environ[i], prefix) {
			return environ[i][len(prefix):], true
		}
	}
	return "", false
}

// IdentityEnv returns the per-command author and committer identity for a git
// child. GIT_AUTHOR_*/GIT_COMMITTER_* override user.name/user.email
// (git-commit-tree(1) "Commit Information"), so a commit carries the run's
// identity without `git config user.*`, which in a linked worktree writes the
// SHARED $GIT_COMMON_DIR/config every sibling worktree and the operator read.
func IdentityEnv(name, email string) []string {
	return []string{"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email, "GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email}
}

// IsLockContention reports whether git output (stderr, or an error carrying
// it) is git's lockfile-contention message, `Unable to create '<path>.lock':
// File exists.` — for a ref wrapped as `cannot lock ref '<ref>': Unable to
// create ...`. It deliberately does NOT match a compare-and-swap mismatch
// (`cannot lock ref '<ref>': is at <sha> but expected <sha>`), a D/F conflict
// or any other failure: those are real outcomes a retry must not paper over.
// The message is English only under the C locale, so every op whose output is
// classified here must run with LockRetryLocaleEnv.
func IsLockContention(output string) bool {
	return strings.Contains(output, ".lock': File exists")
}

// LockRetryLocaleEnv is the locale pin every git invocation classified by
// IsLockContention carries, so the lockfile message is the untranslated
// English text the classifier matches regardless of the host's LANG.
func LockRetryLocaleEnv() []string {
	return []string{"LC_ALL=C", "LANG=C"}
}

// The RetryLockContention bound: at most LockRetryAttempts attempts, sleeping
// LockRetryInitialBackoff after the first and doubling up to
// LockRetryMaxBackoff — 50+100+200+400+800+1000+1000 ms, at most 3.55 s of
// added sleep per call on top of git's own per-attempt lock wait
// (core.filesRefLockTimeout, default 100 ms; core.packedRefsTimeout, default
// 1 s). git's native timeouts are deliberately not raised.
const (
	LockRetryAttempts       = 8
	LockRetryInitialBackoff = 50 * time.Millisecond
	LockRetryMaxBackoff     = time.Second
)

// RetryLockContention runs op, retrying ONLY while its failure is git lockfile
// contention (IsLockContention over op's output or error text) — a sibling
// worktree's git briefly holding a shared ref, packed-refs or worktree-registry
// lock. Any other error is returned immediately and unchanged, as is a
// success. Between attempts it sleeps with ctx-aware doubling backoff; ctx
// ending during a backoff returns promptly with the last error and ctx's.
// After LockRetryAttempts contended attempts the final error is wrapped naming
// the attempt count and `lock contention`. op must run git under
// LockRetryLocaleEnv.
func RetryLockContention(ctx context.Context, op func() ([]byte, error)) ([]byte, error) {
	backoff := LockRetryInitialBackoff
	for attempt := 1; ; attempt++ {
		out, err := op()
		if err == nil {
			return out, nil
		}
		if !IsLockContention(err.Error()) {
			if !IsLockContention(string(out)) {
				return out, err
			}
			// The lock message is only in the output (a bare exec error):
			// carry it in the error so a final wrap still names the lock.
			err = fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(string(out)))
		}
		if attempt >= LockRetryAttempts {
			return out, fmt.Errorf("gitops: lock contention persisted after %d attempts: %w", attempt, err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, fmt.Errorf("gitops: lock contention retry stopped after %d attempts: %w: %w", attempt, err, ctx.Err())
		case <-timer.C:
		}
		backoff = min(2*backoff, LockRetryMaxBackoff)
	}
}
