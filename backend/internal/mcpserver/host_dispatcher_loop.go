package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// host_dispatcher_loop.go is the tick loop of the ADR-104 host dispatcher
// (E88.2 / #4526) and its exported entry points. The tick is the ONLY caller
// of the per-run core (host_dispatcher.go), so every marker POST and spawn
// passes the same campaign, cap and pause checks. The loop owns:
//
//   - the persisted 0600 ledger in a 0700, owner-checked, flock-locked state dir
//     (daily spawn count, in-flight set, the once-per-marker-epoch stale
//     re-spawn counter);
//   - the caps (an optional dispatcher share, per tick, and an opt-in
//     per-UTC-day cap) and the pause file, checked by the hostDispatchGate the
//     core calls last before any POST;
//   - the host declaration (ADR-104 A3 item 2): a dispatcher that declares
//     FISHHAWK_HOST_CAPACITY or FISHHAWK_HOST_IMPLEMENT_LIMIT POSTs no marker
//     until one heartbeat acknowledgement retained the declaration;
//   - deterministic candidate order, cancel reaping and the status file.
//
// A 409 concurrency_slot_queued leaves a stage parked; the next tick re-POSTs
// it first. A re-POST within the server's QueueTTL keeps the queue row's
// enqueued_at (backend/internal/concurrency/README.md, the queue record
// ADR-094 as amended by ADR-100 and ADR-115), which is why the interval is
// capped at HostDispatchMaxInterval, half the QueueTTL (ADR-104 A3 item 3).
// The bound is on the interval, not on a tick's duration: a slow tick can
// still push a re-POST past the TTL. Re-POSTs that refresh this process's
// queued runs are not charged to the per-tick cap, which bounds only NEW
// candidates.
//
// A run's refresh standing (l.queued, hdQueueRecord) lasts while its last
// concurrency_slot_queued answer is younger than the QueueTTL. It is KEPT
// across a transient refusal (a share refusal, a marker 5xx, a lineage-lock
// probe flake), so the next tick still re-POSTs it first and uncharged, and
// it is dropped on a spawn or an episode-ending outcome
// (hostDispatchQueueEpisodeEnds). This is an ADR-104 A3 item 3 conformance
// fix (#5725) adjacent to the 11-29 lapses, which were the by-design
// MAX_IN_FLIGHT share (A3 item 1), not this defect. Every gate check (hold,
// pause, share, daily cap, campaign, budget, memory pressure) still applies
// to a retained refresh. A tick that cannot re-POST a queued stage within the
// QueueTTL still lets its row go stale: the server restarts it at the tail
// and the standing lapses here too. At the default 30s interval one skipped
// refresh already reaches the TTL, so the retention matters at the boundary
// only; shorter intervals gain fully.

// hostDispatchQueueTTL mirrors concurrency.QueueTTL: a copy, so the production
// MCP package gains no import edge onto the store package (as hostcapacity.go's
// constants are). TestQueueTTLParity pins it to the original.
const hostDispatchQueueTTL = 60 * time.Second

// HostDispatchMaxInterval is the largest tick interval a dispatcher accepts:
// half the server's queue TTL (ADR-104 A3 item 3), so a queued stage is
// normally re-POSTed twice per TTL. `fishhawk-mcp host-dispatch --interval`
// enforces the same bound.
const HostDispatchMaxInterval = hostDispatchQueueTTL / 2

// Loop defaults: this delivery's documented choices. There is no dispatcher
// share default: ADR-104 A3 item 1 made --max-in-flight optional, and a
// MaxInFlight of 0 means no separate bound (the server-sized host capacity
// bounds the host). There is no daily-cap default either: ADR-104 amendment A1
// removed it, and a DailyCap of 0 means no daily cap.
const (
	hostDispatchDefaultInterval = HostDispatchMaxInterval
	hostDispatchDefaultPerTick  = 4
	// hostDispatchStatusStaleTicks: HostDispatcherStatus.State (--status and
	// the stdio status overlay) reports a dispatcher stale when its last tick,
	// or a known last completed pass, is older than this many intervals (a
	// chosen default, not an ADR value).
	hostDispatchStatusStaleTicks = 3
	// hostDispatchStatusFutureSkew: a last_tick_at or last_complete_tick_at
	// more than this far ahead of the reader's clock is future-dated and reads
	// stale, so a planted or clock-skewed file cannot read live forever.
	hostDispatchStatusFutureSkew = 60 * time.Second
	// The reader clamps interval_seconds to [min, max] before computing the
	// staleness window, so a huge value cannot keep a dead file live. The
	// dispatcher's own interval is capped at HostDispatchMaxInterval.
	hostDispatchStatusMinIntervalSeconds = 1
	hostDispatchStatusMaxIntervalSeconds = 300
	hostDispatchListPageLimit            = 100
	hostDispatchListMaxPages             = 10
)

// State-dir entries.
const (
	hostDispatchLedgerFile = "ledger.json"
	hostDispatchStatusFile = "status.json"
	hostDispatchPauseFile  = "pause"
	hostDispatchLockFile   = "lock"
)

// hostDispatchStateDirEnv names a dispatcher state dir outside the default
// (#5402): `fishhawk-mcp host-dispatch` reads it as its --state-dir default,
// and the stdio server's status overlay reads it as its exclusive rung. The
// cmd package declares the same literal, and both sides have a test that sets
// exactly this name, so a rename on either side reddens one.
const hostDispatchStateDirEnv = "FISHHAWK_HOST_DISPATCH_STATE_DIR"

// hostDispatchTextMax bounds every file-sourced string the dispatcher writes
// into status.json's run_refusals and the overlay copies into tool output.
const hostDispatchTextMax = 300

// Loop refusal codes (the core's are in host_dispatcher.go).
const (
	hdRefusePaused          = "paused"
	hdRefusePauseCheck      = "pause_check_failed"
	hdRefuseCapInFlight     = "cap_reached:max_in_flight"
	hdRefuseCapDaily        = "cap_reached:daily"
	hdRefuseCapPerTick      = "cap_reached:per_tick"
	hdRefuseLedgerWrite     = "ledger_write_failed"
	hdRefuseLedgerRead      = "ledger_read_failed"
	hdRefuseListFailed      = "list_runs_failed"
	hdRefuseLockLost        = "state_dir_lock_lost"
	hdStateDirSymlink       = "state_dir_symlink"
	hdStateDirNotOwned      = "state_dir_not_owned"
	hdStateDirNotDir        = "state_dir_not_directory"
	hdStateDirLocked        = "state_dir_locked"
	hdStateDirEntrySymlink  = "state_dir_entry_symlink"
	hdStateDirUnconfigured  = "state_dir_unconfigured"
	hdStateDirCreateFailure = "state_dir_create_failed"
)

// hdRefuseDeclarationUnacked is the tick failure of a dispatcher whose host
// declaration no heartbeat acknowledgement has retained yet (ADR-104 A3 item
// 2): the tick POSTs no marker and lists no candidates.
const hdRefuseDeclarationUnacked = "declaration_unacknowledged"

// hostDispatchBenignRefusals are the per-candidate skips that are the normal
// shape of a tick (an unmarked run, a stage already running) and are not
// surfaced as the status file's last refusal.
var hostDispatchBenignRefusals = map[string]bool{
	hdRefuseNotLocal:            true,
	hdRefuseRunTerminal:         true,
	hdRefuseNotEligible:         true,
	hdRefuseNothingDispatchable: true,
	hdRefuseInFlight:            true,
}

// hostDispatchQueueEpisodeEnds are the outcomes that prove the run's stage is
// no longer queued-dispatchable (#5725): the run left the local auto-driven
// set or went terminal, it has no dispatchable stage, the stage is in flight
// or was taken by another dispatcher, or a spawn was attempted. Each drops the
// run's refresh standing (keepQueueRecord). Every other refusal is transient
// and keeps a live standing until its QueueTTL lapses.
var hostDispatchQueueEpisodeEnds = map[string]bool{
	hdRefuseRunTerminal:           true,
	hdRefuseNotLocal:              true,
	hdRefuseNotEligible:           true,
	hdRefuseNothingDispatchable:   true,
	hdRefuseInFlight:              true,
	hdRefuseStaleRunnerLive:       true,
	hdRefuseStaleRunnerUnknown:    true,
	hdRefuseStaleRespawnCap:       true,
	hdRefuseMarkerNotTransitioned: true,
	hdRefuseSpawnFailed:           true,
	hdRefuseSpawnCancelled:        true,
	hdRefuseAcceptanceShortCircut: true,
}

// hdQueueRecord is a run's live concurrency-queue episode as this process
// saw it (#5725): the queued stage, the episode start (Since, the tier-1
// oldest-first order) and the time of its last concurrency_slot_queued answer
// (LastQueued, which bounds the standing to the server's QueueTTL).
type hdQueueRecord struct {
	StageID    string
	Since      time.Time
	LastQueued time.Time
}

// HostDispatcherConfig configures RunHostDispatcher (`fishhawk-mcp
// host-dispatch`). The bearer should be a host-dispatcher/<host> token minted
// with `fishhawkd token issue --subject host-dispatcher/<host>`; it is never
// forwarded to a spawned runner.
type HostDispatcherConfig struct {
	BackendURL string
	APIToken   string
	// AllowedRoots confines every spawned run's working_dir. Empty is refused.
	AllowedRoots []string
	// StateDir holds the ledger, status, pause and lock files (mode 0700,
	// owned by the current user, never a symlink).
	StateDir string
	// Zero values take the defaults (30s, 4, drive_run's liveness threshold)
	// except MaxInFlight, where 0 means no dispatcher share (the server-sized
	// host capacity bounds the host, ADR-104 A3 item 1), and DailyCap, where 0
	// means no daily cap (ADR-104 A1). An Interval above
	// HostDispatchMaxInterval (half the server's QueueTTL) is refused.
	Interval    time.Duration
	MaxInFlight int
	PerTickCap  int
	DailyCap    int
	StaleAfter  time.Duration
	// RunnerBinary overrides the fishhawk-runner resolution (FISHHAWK_RUNNER_BIN,
	// then beside this binary, then PATH).
	RunnerBinary string
	// Log receives one line per spawn, refusal and tick error (nil: stderr).
	Log io.Writer
}

// hostDispatchRunRefusal is one run's latest non-benign refusal in
// status.json's run_refusals (#5402). FirstAt is when this code (for this
// stage) was first seen in an unbroken run of refusals; LastAt is the latest
// tick that refused it. A spawn or a benign outcome clears the entry, and a run
// that is no longer a candidate is pruned at the end of a completed pass.
type hostDispatchRunRefusal struct {
	RunID   string    `json:"run_id"`
	StageID string    `json:"stage_id,omitempty"`
	Code    string    `json:"code"`
	Detail  string    `json:"detail,omitempty"`
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
}

// hostDispatchTickFailure is the failing early return of the latest tick
// (state_dir_lock_lost, ledger_read_failed, ledger_write_failed,
// declaration_unacknowledged or list_runs_failed). Every tick start resets it, so it names the CURRENT tick.
type hostDispatchTickFailure struct {
	Code string    `json:"code"`
	At   time.Time `json:"at"`
}

// Only the local status file and doctor carry these observations. The
// dispatcher heartbeat is a separate projection with no environment data.
type acceptanceProvisionObservation struct {
	RunnerSwitchOn      *bool                         `json:"runner_switch_on"`
	DeprecatedVariables acceptanceDeprecatedVariables `json:"deprecated_variables"`
}

type acceptanceDeprecatedVariables struct {
	Preview     acceptanceVariableFamily `json:"preview"`
	Provisioner acceptanceVariableFamily `json:"provisioner"`
}

type acceptanceVariableFamily struct {
	Names   []string `json:"names" jsonschema:"up to 16 distinct, sorted variable names, never their values"`
	Omitted int      `json:"omitted" jsonschema:"distinct unsafe or excess names omitted from this family"`
}

const (
	acceptancePreviewPrefix = "FISHHAWK_ACCEPTANCE_PREVIEW_"
	acceptanceFamilyLimit   = 16
	acceptanceKeyLimit      = 128
)

var acceptanceKeySuffix = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func safeAcceptanceKey(key, prefix string) bool {
	suffix, ok := strings.CutPrefix(key, prefix)
	return ok && len(key) <= acceptanceKeyLimit && acceptanceKeySuffix.MatchString(suffix)
}

func scanAcceptanceProvisioning(env []string) acceptanceProvisionObservation {
	obs := acceptanceProvisionObservation{RunnerSwitchOn: new(specProvisionSupply(env) == "on")}
	scan := func(prefix string) acceptanceVariableFamily {
		family := acceptanceVariableFamily{Names: []string{}}
		seen := make(map[string]bool)
		for _, kv := range env {
			key, _, assigned := strings.Cut(kv, "=")
			if !assigned || !strings.HasPrefix(key, prefix) || key == prefix || seen[key] {
				continue
			}
			seen[key] = true
			if !safeAcceptanceKey(key, prefix) {
				family.Omitted++
				continue
			}
			// Detach the key so the snapshot never retains the assignment.
			family.Names = append(family.Names, strings.Clone(key))
		}
		sort.Strings(family.Names)
		if n := len(family.Names); n > acceptanceFamilyLimit {
			family.Omitted += n - acceptanceFamilyLimit
			family.Names = family.Names[:acceptanceFamilyLimit]
		}
		return family
	}
	obs.DeprecatedVariables.Preview = scan(acceptancePreviewPrefix)
	obs.DeprecatedVariables.Provisioner = scan(acceptanceProvisionerVarPrefix)
	return obs
}

func validateAcceptanceObservation(obs *acceptanceProvisionObservation) bool {
	valid := func(f acceptanceVariableFamily, prefix string) bool {
		if f.Names == nil || len(f.Names) > acceptanceFamilyLimit || f.Omitted < 0 {
			return false
		}
		for i, name := range f.Names {
			if !safeAcceptanceKey(name, prefix) || (i > 0 && name <= f.Names[i-1]) {
				return false
			}
		}
		return true
	}
	return obs != nil && obs.RunnerSwitchOn != nil &&
		valid(obs.DeprecatedVariables.Preview, acceptancePreviewPrefix) &&
		valid(obs.DeprecatedVariables.Provisioner, acceptanceProvisionerVarPrefix)
}

// HostDispatcherStatus is the status file a dispatcher rewrites every tick
// (<state-dir>/status.json, mode 0600).
type HostDispatcherStatus struct {
	PID                int       `json:"pid"`
	Host               string    `json:"host"`
	StartedAt          time.Time `json:"started_at"`
	LastTickAt         time.Time `json:"last_tick_at"`
	IntervalSeconds    float64   `json:"interval_seconds"`
	Paused             bool      `json:"paused"`
	LastRefusalCode    string    `json:"last_refusal_code,omitempty"`
	LastRefusalRunID   string    `json:"last_refusal_run_id,omitempty"`
	LastRefusalStageID string    `json:"last_refusal_stage_id,omitempty"`
	LastRefusalAt      time.Time `json:"last_refusal_at,omitzero"`
	SpawnsToday        int       `json:"spawns_today"`
	SpawnsDay          string    `json:"spawns_day"`
	// DailyCap is the opt-in daily spawn limit (--daily-cap); absent when none
	// is set (ADR-104 A1).
	DailyCap int `json:"daily_cap,omitempty"`
	InFlight int `json:"in_flight"`
	// LastCompleteTickAt is the last tick that finished its candidate pass
	// (#5402). Zero (absent) is UNKNOWN: a pre-#5402 dispatcher never writes
	// it, so State then judges on last_tick_at alone.
	LastCompleteTickAt time.Time `json:"last_complete_tick_at,omitzero"`
	// LastTickFailure is the latest tick's failing early return; absent when
	// the latest tick did not fail (a paused tick records none).
	LastTickFailure *hostDispatchTickFailure `json:"last_tick_failure,omitempty"`
	// RunRefusals holds each candidate run's latest non-benign refusal, keyed
	// by run id. cap_reached:per_tick is global-only (last_refusal_code) and
	// never an entry here.
	RunRefusals map[string]hostDispatchRunRefusal `json:"run_refusals,omitempty"`
	// LastCapacityWarning is the latest marker capacity_warning (#5615,
	// ADR-094 A5), cleared only by a capacity-evaluated answer without one.
	LastCapacityWarning *hostDispatchCapacityWarning `json:"last_capacity_warning,omitempty"`
	// AcceptanceProvisioning describes this tick, independently of spawns.
	AcceptanceProvisioning *acceptanceProvisionObservation `json:"acceptance_provisioning,omitempty"`
}

// interval is the staleness unit: interval_seconds clamped to
// [hostDispatchStatusMinIntervalSeconds, hostDispatchStatusMaxIntervalSeconds],
// or hostDispatchDefaultInterval when it is absent or not positive. The clamp
// runs on the float, before the Duration conversion.
func (s HostDispatcherStatus) interval() time.Duration {
	secs := s.IntervalSeconds
	if !(secs > 0) {
		return hostDispatchDefaultInterval
	}
	secs = min(max(secs, hostDispatchStatusMinIntervalSeconds), hostDispatchStatusMaxIntervalSeconds)
	return time.Duration(secs * float64(time.Second))
}

// FutureDated reports whether last_tick_at or last_complete_tick_at is more
// than hostDispatchStatusFutureSkew ahead of now. No live writer stamps one,
// and such a file would otherwise never age out.
func (s HostDispatcherStatus) FutureDated(now time.Time) bool {
	limit := now.Add(hostDispatchStatusFutureSkew)
	return s.LastTickAt.After(limit) || s.LastCompleteTickAt.After(limit)
}

// Stale reports whether the status is older than hostDispatchStatusStaleTicks
// intervals at now (the process stopped ticking: liveness), or future-dated.
func (s HostDispatcherStatus) Stale(now time.Time) bool {
	return s.LastTickAt.IsZero() || s.FutureDated(now) || now.Sub(s.LastTickAt) > hostDispatchStatusStaleTicks*s.interval()
}

// TickFailed reports whether the latest tick failed: a recorded failure not
// older than the last completed pass. A failure with no completed pass at all
// is current, so a dispatcher whose every tick fails reads failing.
func (s HostDispatcherStatus) TickFailed() bool {
	return s.LastTickFailure != nil && !s.LastTickFailure.At.Before(s.LastCompleteTickAt)
}

// CompletedStale reports whether a KNOWN last completed pass is older than
// hostDispatchStatusStaleTicks intervals at now (health, as opposed to Stale's
// liveness). A zero LastCompleteTickAt is unknown, not stale (S3).
func (s HostDispatcherStatus) CompletedStale(now time.Time) bool {
	if s.LastCompleteTickAt.IsZero() {
		return false // unknown: a pre-#5402 writer; liveness alone decides (S3)
	}
	return now.Sub(s.LastCompleteTickAt) > hostDispatchStatusStaleTicks*s.interval()
}

// State is the dispatcher's health at now, shared by `--status` and the stdio
// status overlay: "stale" (not ticking, judged on last_tick_at, or a
// future-dated last_tick_at or last_complete_tick_at), "paused" (a
// deliberate pause skips the pass, so it is exempt from the completed-pass
// test), "failing" (the latest tick failed), "stale" (ticking, but a known
// last completed pass is too old), else "live". A status file written before
// #5402 carries none of the new keys and reads exactly as it did before.
func (s HostDispatcherStatus) State(now time.Time) string {
	if s.Stale(now) {
		return "stale"
	}
	if s.Paused {
		return "paused"
	}
	if s.TickFailed() {
		return "failing"
	}
	if s.CompletedStale(now) {
		return "stale"
	}
	return "live"
}

// boundHostDispatchText is the one bound for file-sourced text that reaches
// status.json or tool output: invalid UTF-8 and every control rune (C0, DEL,
// C1) are dropped, and the result is cut at the last rune boundary at or under
// hostDispatchTextMax bytes. The writer applies it to run_refusals detail and
// the overlay re-applies it on read, so both share one limit.
func boundHostDispatchText(s string) string {
	return boundHostDispatchTextTo(s, hostDispatchTextMax)
}

// boundHostDispatchTextTo is boundHostDispatchText cut at max bytes.
func boundHostDispatchTextTo(s string, max int) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(s, "") {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) <= max {
		return out
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

// BudgetRefusals returns the run_refusals entries refused budget_blocked
// (ADR-030 Amendment A1 / #5473), sorted by run id: the runs a blocking
// periodic budget is holding. A method, so the export surface is unchanged.
func (s HostDispatcherStatus) BudgetRefusals() []hostDispatchRunRefusal {
	var out []hostDispatchRunRefusal
	for _, ref := range s.RunRefusals {
		if ref.Code == hdRefuseBudgetBlocked {
			out = append(out, ref)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RunID < out[j].RunID })
	return out
}

// ReadHostDispatcherStatus reads <stateDir>/status.json. A missing file
// answers an error wrapping os.ErrNotExist.
func ReadHostDispatcherStatus(stateDir string) (HostDispatcherStatus, error) {
	var st HostDispatcherStatus
	path := filepath.Join(stateDir, hostDispatchStatusFile)
	fi, err := os.Lstat(path)
	if err != nil {
		return st, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return st, fmt.Errorf("%s: %s is a symlink", hdStateDirEntrySymlink, path)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // path is the operator's own state dir
	if err != nil {
		return st, err
	}
	// Shadow just this optional member. A type error in it must not hide
	// budget refusals or the dispatcher label from older consumers.
	wire := struct {
		*HostDispatcherStatus
		Observation json.RawMessage `json:"acceptance_provisioning"`
	}{HostDispatcherStatus: &st}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return st, fmt.Errorf("decode %s: %w", path, err)
	}
	// Missing and null counts must remain distinguishable from zero.
	var obs acceptanceProvisionObservation
	obs.DeprecatedVariables.Preview.Omitted = -1
	obs.DeprecatedVariables.Provisioner.Omitted = -1
	if json.Unmarshal(wire.Observation, &obs) == nil && validateAcceptanceObservation(&obs) {
		st.AcceptanceProvisioning = &obs
	}
	return st, nil
}

// SetHostDispatcherPaused creates (paused) or removes (resumed) the
// <stateDir>/pause file. A running dispatcher checks it at the start of every
// tick and again immediately before every marker POST; ANY entry under that
// name, even a symlink, counts as paused.
func SetHostDispatcherPaused(stateDir string, paused bool) error {
	if err := prepareHostDispatchStateDir(stateDir, fileOwnerUID); err != nil {
		return err
	}
	path := filepath.Join(stateDir, hostDispatchPauseFile)
	if !paused {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // operator state dir
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	return f.Close()
}

// RunHostDispatcher runs the dispatcher until ctx is cancelled. It ticks once
// immediately and then every Interval; a cancel finishes the in-flight tick
// before returning. It returns an error when the configuration, an invalid
// FISHHAWK_HOST_CAPACITY (#4241), FISHHAWK_HOST_IMPLEMENT_LIMIT (ADR-104
// A3) or FISHHAWK_HOST_GROUP_LIMITS (ADR-104 A4) or the state dir is refused
// at start, when another dispatcher holds the state-dir lock, or when the
// lock file is replaced underneath it. The declaration check runs before the
// state dir is touched, so a refused start creates and locks nothing.
func RunHostDispatcher(ctx context.Context, cfg HostDispatcherConfig) error {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return err
	}
	decl, err := resolveHostDeclaration(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("host-dispatch refused to start: %w", err)
	}
	if err := prepareHostDispatchStateDir(cfg.StateDir, fileOwnerUID); err != nil {
		return err
	}
	lock, err := acquireHostDispatchLock(cfg.StateDir)
	if err != nil {
		return err
	}
	defer lock.unlock()

	r := &runResolver{
		api:          newAPIClient(config{backendURL: cfg.BackendURL, apiToken: cfg.APIToken, hostLabel: processHostLabel, hostCapacity: processHostCapacity}),
		getenv:       os.Getenv,
		allowedRoots: cfg.AllowedRoots,
	}
	binary, err := r.resolveRunnerBinary(cfg.RunnerBinary)
	if err != nil {
		return err
	}
	l := newHostDispatchLoop(cfg, r, binary)
	// The declaration is the startup gate's one source (#5616 C1):
	// declarationAcked starts false, and declarationGateClosed derives the
	// gate from the pair, so this assignment alone arms it.
	l.declaration = decl
	l.lockHeld = lock.held
	return l.run(ctx)
}

func (cfg HostDispatcherConfig) withDefaults() (HostDispatcherConfig, error) {
	if len(cfg.AllowedRoots) == 0 {
		return cfg, errors.New("host-dispatch needs at least one allowed root (--allowed-roots or FISHHAWK_MCP_ALLOWED_ROOTS)")
	}
	if cfg.StateDir == "" {
		return cfg, fmt.Errorf("%s: no state dir configured", hdStateDirUnconfigured)
	}
	if cfg.Interval == 0 {
		cfg.Interval = hostDispatchDefaultInterval
	}
	if cfg.Interval < 0 || cfg.Interval > HostDispatchMaxInterval {
		return cfg, fmt.Errorf("interval %s is outside (0, %s]: at most half the server's %s queue TTL, so a queued stage is re-POSTed in time", cfg.Interval, HostDispatchMaxInterval, hostDispatchQueueTTL)
	}
	// MaxInFlight 0 stays 0: no dispatcher share (ADR-104 A3 item 1).
	if cfg.PerTickCap == 0 {
		cfg.PerTickCap = hostDispatchDefaultPerTick
	}
	if cfg.MaxInFlight < 0 || cfg.PerTickCap < 0 || cfg.DailyCap < 0 || cfg.StaleAfter < 0 {
		return cfg, errors.New("caps and --stale-after must not be negative")
	}
	if cfg.StaleAfter == 0 {
		cfg.StaleAfter = defaultHostDispatchStaleAfter
	}
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	return cfg, nil
}

// --- state dir -------------------------------------------------------------

// fileOwnerUID reads the Uid field of fi.Sys() by reflection, so the package
// still builds where FileInfo carries no uid; ok is false there and the state
// dir is refused (fail closed).
func fileOwnerUID(fi os.FileInfo) (int, bool) {
	v := reflect.ValueOf(fi.Sys())
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return 0, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return 0, false
	}
	f := v.FieldByName("Uid")
	if !f.IsValid() {
		return 0, false
	}
	switch f.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int(f.Uint()), true //nolint:gosec // a uid fits an int
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int(f.Int()), true
	default:
		return 0, false
	}
}

// hostDispatchStateDirProblem is the state-dir trust check, shared by the
// dispatcher (prepareHostDispatchStateDir) and the stdio status overlay: it
// returns hdStateDirSymlink, hdStateDirNotDir or hdStateDirNotOwned, in that
// order, for an Lstat result that is not a real directory owned by
// os.Getuid(), or "" when the entry is trusted. An owner that cannot be read
// fails closed.
func hostDispatchStateDirProblem(fi os.FileInfo, owner func(os.FileInfo) (int, bool)) string {
	if fi.Mode()&os.ModeSymlink != 0 {
		return hdStateDirSymlink
	}
	if !fi.IsDir() {
		return hdStateDirNotDir
	}
	if uid, ok := owner(fi); !ok || uid != os.Getuid() {
		return hdStateDirNotOwned
	}
	return ""
}

// prepareHostDispatchStateDir creates dir 0700 when absent and refuses a
// symlink, a non-directory, or an entry not owned by os.Getuid()
// (hostDispatchStateDirProblem). An existing owned dir is tightened to 0700.
func prepareHostDispatchStateDir(dir string, owner func(os.FileInfo) (int, bool)) error {
	if dir == "" {
		return fmt.Errorf("%s: no state dir configured", hdStateDirUnconfigured)
	}
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if merr := os.MkdirAll(dir, 0o700); merr != nil {
			return fmt.Errorf("%s: %w", hdStateDirCreateFailure, merr)
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", hdStateDirCreateFailure, err)
	}
	switch hostDispatchStateDirProblem(fi, owner) {
	case hdStateDirSymlink:
		return fmt.Errorf("%s: state dir %s is a symlink; point --state-dir at a real directory", hdStateDirSymlink, dir)
	case hdStateDirNotDir:
		return fmt.Errorf("%s: state dir %s is not a directory", hdStateDirNotDir, dir)
	case hdStateDirNotOwned:
		return fmt.Errorf("%s: state dir %s is not owned by the current user (or its owner cannot be verified on this platform)", hdStateDirNotOwned, dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("%s: chmod 0700 %s: %w", hdStateDirCreateFailure, dir, err)
	}
	return nil
}

// writeHostDispatchFile writes data to dir/name with mode 0600 via a temp file
// and rename, so a reader never sees a torn file.
func writeHostDispatchFile(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, name))
}

// hostDispatchLock is the state dir's exclusive lock (F7e): an flock(2) on
// <dir>/lock, held for the dispatcher's whole lifetime, so every tick's ledger
// work runs under it. The kernel releases it when the holder's file closes,
// however the process ends, so a crashed dispatcher's lock is free at once and
// no contender ever reads, judges or removes another's lock (the pid-file
// takeover race). The file itself is never removed: removing it would let a
// contender lock a fresh inode while the holder still holds the old one.
type hostDispatchLock struct {
	f    *os.File
	path string
}

// acquireHostDispatchLock lives in host_dispatcher_lock_unix.go (flock(2)); the
// Windows stub in host_dispatcher_lock_windows.go fails closed.

// held reports whether <dir>/lock still names the inode this process holds
// the flock on. Every tick checks it first, so a dispatcher whose lock file
// was removed or replaced (another dispatcher could then lock the new file)
// stops before any request.
func (l *hostDispatchLock) held() bool {
	fi, err := l.f.Stat()
	if err != nil {
		return false
	}
	pi, err := os.Lstat(l.path)
	return err == nil && os.SameFile(fi, pi)
}

// unlock releases the flock. It leaves the file in place.
func (l *hostDispatchLock) unlock() { _ = l.f.Close() }

// finishHostDispatchLock runs once the flock is held on f (shared by the
// platform acquire files). It refuses, closing f, when path no longer names
// the locked inode, then pins mode 0600 and records the pid.
func finishHostDispatchLock(f *os.File, path string) (*hostDispatchLock, error) {
	l := &hostDispatchLock{f: f, path: path}
	if !l.held() {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %s was replaced while it was being locked; retry", hdStateDirLocked, path)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: chmod 0600 %s: %w", hdStateDirLocked, path, err)
	}
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	}
	return l, nil
}

func readHostDispatchLock(path string) (int, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // operator state dir
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(raw)))
}

// --- ledger ----------------------------------------------------------------

type hdLedgerEntry struct {
	RunID     string    `json:"run_id"`
	StageID   string    `json:"stage_id"`
	SpawnedAt time.Time `json:"spawned_at"`
}

// hdLedger is the persisted dispatcher state. Day is the UTC day the spawn
// count belongs to (it rolls over at 00:00:00Z). Respawns holds the stale
// re-spawn keys already used (stage id @ marker epoch).
type hdLedger struct {
	Day         string                   `json:"day"`
	SpawnsToday int                      `json:"spawns_today"`
	InFlight    map[string]hdLedgerEntry `json:"in_flight"`
	Respawns    map[string]bool          `json:"respawns"`
}

func respawnKey(stageID string, epoch time.Time) string {
	return stageID + "@" + epoch.UTC().Format(time.RFC3339Nano)
}

func loadHostDispatchLedger(dir string) (*hdLedger, error) {
	l := &hdLedger{InFlight: map[string]hdLedgerEntry{}, Respawns: map[string]bool{}}
	path := filepath.Join(dir, hostDispatchLedgerFile)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %s is a symlink", hdStateDirEntrySymlink, path)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // operator state dir
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, l); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if l.InFlight == nil {
		l.InFlight = map[string]hdLedgerEntry{}
	}
	if l.Respawns == nil {
		l.Respawns = map[string]bool{}
	}
	return l, nil
}

// --- loop ------------------------------------------------------------------

type hostDispatchLoop struct {
	cfg  HostDispatcherConfig
	core *hostDispatcher
	api  *apiClient
	now  func() time.Time
	// terminate reaps this process's detached runners for a run (default
	// detachedRunners.terminateRunners).
	terminate func(runID string) int
	// lockHeld re-checks the state-dir lock each tick (hostDispatchLock.held;
	// false until RunHostDispatcher wires the lock it took: fail closed).
	lockHeld func() bool
	// writeFile is the ledger/status write seam (fault injection).
	writeFile func(dir, name string, data []byte) error

	mu     sync.Mutex
	ledger *hdLedger
	status HostDispatcherStatus

	// queued maps run id -> its queue record (hdQueueRecord). Only a LIVE
	// record (queueRecordLive) gives the run its uncharged tier-1 refresh
	// standing; expired records are pruned once per completed pass.
	queued map[string]hdQueueRecord
	// deprioritised holds the runs whose latest evaluation was refused for
	// campaign state (CampaignRefused) or after the gate admitted it (Held):
	// moved to the last tier (tier 5, headOfLineTierFor) until a fresh
	// evaluation stops refusing. Tier-5 runs rotate least-recently-evaluated
	// first, so neither older held runs nor same-tier peers can spend every
	// tick's budget. Of N deprioritised runs, each is re-evaluated within
	// ceil(N / PerTickCap) ticks that COMPLETE the candidate pass without a
	// host_memory_pressure stop and while tiers 1 to 4 leave budget.
	deprioritised map[string]bool
	// refusedPass records, per merge-candidate pass key (stage_id plus
	// trigger_sequence, #5683), the run whose deprioritisation record() logged
	// while the run's list row carried that pass. A pass is CURRENTLY REFUSED
	// while its run is deprioritised and its key maps to the run: it sorts in
	// tier 5, a live head's included (operator decision), until a later
	// evaluation is not refused. That covers every CampaignRefused or Held
	// outcome, transient pre-marker refusals such as lineage_lock_held,
	// budget_check_failed and campaign-link read errors included. A run
	// deprioritised BEFORE its pass appeared has no entry under the pass's key,
	// so the pass sorts in tier 2 or 3. Pruned with deprioritised.
	refusedPass map[headOfLineTierPassKey]string
	// evalTick counts the ticks that reached the candidate pass; lastEvaluated
	// maps run id -> the evalTick of the last tick that evaluated it. It is
	// pruned to the deprioritised set at the end of each completed pass.
	evalTick      uint64
	lastEvaluated map[string]uint64
	// ownRuns holds the runs this process spawned a runner for.
	ownRuns map[string]bool
	// gateCalls counts Admit calls (the per-tick budget reads it).
	gateCalls int
	// outcomes holds the current tick's per-candidate outcomes.
	outcomes []hostDispatchOutcome
	// runRefusals is each candidate run's latest non-benign refusal, keyed by
	// run id; writeStatus copies it into status.json's run_refusals.
	runRefusals map[string]hostDispatchRunRefusal

	// The server heartbeat (#5489). heartbeats is a one-slot latest-wins
	// mailbox: offerHeartbeat replaces a snapshot the publisher has not taken
	// yet, so a slow or stalled POST never delays a tick. publishHeartbeat is
	// the publish seam (default postHeartbeat); heartbeatTimeout bounds one
	// POST (hostDispatchHeartbeatTimeout). heartbeatDelivered is a test-only
	// hook run after each publish attempt (nil in production).
	// heartbeatLastErr is the dedupe key (heartbeatErrKey) of the last logged
	// publish error and heartbeatLastDropped the last logged dropped_refusals
	// count, both owned by the publisher goroutine. hostLabel is the resolved
	// label this process's markers send (fixed at construction), and
	// heartbeatLabelWarned the (token label, resolved label) pairs already
	// warned about (ADR-094 A5 label match), also publisher-owned.
	heartbeats           chan hostdispatcher.Heartbeat
	publishHeartbeat     func(ctx context.Context, hb hostdispatcher.Heartbeat) (hostdispatcher.HeartbeatResponse, int, error)
	heartbeatTimeout     time.Duration
	heartbeatDelivered   func(hb hostdispatcher.Heartbeat, err error)
	heartbeatLastErr     string
	heartbeatLastDropped int
	hostLabel            string
	heartbeatLabelWarned map[string]bool
	// heartbeatLastDroppedDeclaration is the last logged dropped_declaration
	// (bounded), publisher-owned like heartbeatLastErr. pubMu serialises
	// publishOnce, which both the publisher goroutine and the tick's startup
	// gate call, and guards every publisher-owned field. Lock order is l.mu,
	// then pubMu; the publisher never takes l.mu.
	heartbeatLastDroppedDeclaration string
	pubMu                           sync.Mutex

	// declaration is the host declaration the heartbeat sends (ADR-104 A3
	// item 2), fixed at construction. declarationAcked latches true on the
	// first heartbeat acknowledgement that retained it and never resets.
	// declarationGateClosed is the ONLY reading of the pair.
	// declarationHeldLogged makes the held-markers line log once per episode
	// (tick-owned, under l.mu).
	declaration           hostDeclaration
	declarationAcked      atomic.Bool
	declarationHeldLogged bool
	// logMu serialises logf: the tick and the heartbeat publisher both log.
	logMu sync.Mutex
}

// hostDispatchHeartbeatTimeout bounds one heartbeat POST (#5489).
const hostDispatchHeartbeatTimeout = 5 * time.Second

// newHostDispatchLoop builds the loop with a zero (unconfigured) host
// declaration, so it has no startup gate (ADR-094 A2 item 1);
// RunHostDispatcher assigns the resolved declaration, and tests set it
// directly.
func newHostDispatchLoop(cfg HostDispatcherConfig, r *runResolver, binary string) *hostDispatchLoop {
	l := &hostDispatchLoop{
		cfg:           cfg,
		api:           r.api,
		now:           time.Now,
		terminate:     func(runID string) int { n, _ := detachedRunners.terminateRunners(runID, nil); return n },
		writeFile:     writeHostDispatchFile,
		queued:        map[string]hdQueueRecord{},
		deprioritised: map[string]bool{},
		refusedPass:   map[headOfLineTierPassKey]string{},
		lastEvaluated: map[string]uint64{},
		ownRuns:       map[string]bool{},
		runRefusals:   map[string]hostDispatchRunRefusal{},

		heartbeats:       make(chan hostdispatcher.Heartbeat, 1),
		heartbeatTimeout: hostDispatchHeartbeatTimeout,
	}
	l.publishHeartbeat = l.postHeartbeat
	l.lockHeld = func() bool { return false }
	l.core = newHostDispatcher(r, binary, l, l)
	l.core.staleAfter = cfg.StaleAfter
	l.core.now = func() time.Time { return l.now() }
	l.hostLabel = r.api.hostLabelResolution().Label
	l.heartbeatLabelWarned = map[string]bool{}
	l.status = HostDispatcherStatus{
		PID:             os.Getpid(),
		Host:            l.hostLabel,
		IntervalSeconds: cfg.Interval.Seconds(),
		DailyCap:        cfg.DailyCap,
	}
	return l
}

func (l *hostDispatchLoop) logf(format string, args ...any) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	_, _ = fmt.Fprintf(l.cfg.Log, "fishhawk-mcp host-dispatch: "+format+"\n", args...)
}

func (l *hostDispatchLoop) run(ctx context.Context) error {
	l.status.StartedAt = l.now().UTC()
	// The heartbeat publisher runs on run's own cancellable context: a cancel
	// aborts an in-flight POST, and run returns only after the publisher
	// exits. Started before the first tick, so a pre-cancelled context starts
	// and stops it without a POST.
	pubCtx, stopPublisher := context.WithCancel(ctx)
	published := l.startHeartbeatPublisher(pubCtx)
	defer func() {
		stopPublisher()
		<-published
	}()
	ticker := time.NewTicker(l.cfg.Interval)
	defer ticker.Stop()
	for {
		// The tick runs on a context detached from the cancel, so SIGINT /
		// SIGTERM finishes the in-flight tick before the loop exits.
		if err := l.tick(context.WithoutCancel(ctx)); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (l *hostDispatchLoop) paused() (bool, error) {
	_, err := os.Lstat(filepath.Join(l.cfg.StateDir, hostDispatchPauseFile))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return true, err
}

func (l *hostDispatchLoop) noteRefusal(code, runID, stageID string) {
	l.status.LastRefusalCode = code
	l.status.LastRefusalRunID = runID
	l.status.LastRefusalStageID = stageID
	l.status.LastRefusalAt = l.now().UTC()
}

// noteTickFailure records a failing early return of this tick: the status
// file's last_tick_failure and its global last refusal.
func (l *hostDispatchLoop) noteTickFailure(code string) {
	l.status.LastTickFailure = &hostDispatchTickFailure{Code: code, At: l.now().UTC()}
	l.noteRefusal(code, "", "")
}

// hostDispatchRefusalRepeated reports whether o repeats the run's recorded
// refusal (same code, same stage): a repeat keeps first_at and is not logged
// again.
func hostDispatchRefusalRepeated(prev hostDispatchRunRefusal, seen bool, o hostDispatchOutcome) bool {
	return seen && prev.Code == o.Refusal && prev.StageID == o.StageID
}

// pruneRunRefusals drops the entries of runs that are not in this tick's
// candidate list (terminal, no longer local, gone).
func (l *hostDispatchLoop) pruneRunRefusals(candidates []Run) {
	live := make(map[string]bool, len(candidates))
	for _, r := range candidates {
		live[r.ID] = true
	}
	for id := range l.runRefusals {
		if !live[id] {
			delete(l.runRefusals, id)
		}
	}
}

func (l *hostDispatchLoop) persistLedger() error {
	raw, err := json.Marshal(l.ledger)
	if err != nil {
		return err
	}
	return l.writeFile(l.cfg.StateDir, hostDispatchLedgerFile, raw)
}

func (l *hostDispatchLoop) writeStatus() {
	l.status.AcceptanceProvisioning = new(scanAcceptanceProvisioning(l.core.runnerEnv()))
	if l.ledger != nil {
		l.status.SpawnsToday = l.ledger.SpawnsToday
		l.status.SpawnsDay = l.ledger.Day
		l.status.InFlight = len(l.ledger.InFlight)
	}
	l.status.RunRefusals = nil
	if len(l.runRefusals) > 0 {
		l.status.RunRefusals = make(map[string]hostDispatchRunRefusal, len(l.runRefusals))
		for id, ref := range l.runRefusals {
			l.status.RunRefusals[id] = ref
		}
	}
	raw, err := json.Marshal(l.status)
	if err == nil {
		err = l.writeFile(l.cfg.StateDir, hostDispatchStatusFile, raw)
	}
	if err != nil {
		l.logf("status write failed: %v", err)
	}
}

func (l *hostDispatchLoop) rollDay() {
	day := l.now().UTC().Format(time.DateOnly)
	if l.ledger.Day != day {
		l.ledger.Day = day
		l.ledger.SpawnsToday = 0
	}
}

// heartbeatSnapshot builds the server heartbeat (#5489) from l.status,
// l.runRefusals and the host declaration: memory only, no I/O. The caller holds l.mu. run_refusals are
// sorted newest last_at first, then by run id, and capped at
// hostdispatcher.MaxRunRefusals. Each entry carries
// hostDispatchRefusalDisposition's disposition and, on a budget_blocked
// entry, the closed-set budget_source its detail names. The body names no
// host and no account: the server takes both from the token.
func (l *hostDispatchLoop) heartbeatSnapshot() hostdispatcher.Heartbeat {
	st := l.status
	interval := st.IntervalSeconds
	if !(interval > 0) {
		interval = hostDispatchDefaultInterval.Seconds()
	}
	started := st.StartedAt
	if started.IsZero() {
		// tick() driven without run() (tests): the heartbeat requires one.
		started = st.LastTickAt
	}
	hb := hostdispatcher.Heartbeat{
		IntervalSeconds:    interval,
		StartedAt:          started,
		LastTickAt:         st.LastTickAt,
		LastCompleteTickAt: st.LastCompleteTickAt,
		Paused:             st.Paused,
		DailyCap:           st.DailyCap,
		SpawnsToday:        st.SpawnsToday,
		SpawnsDay:          st.SpawnsDay,
		InFlight:           st.InFlight,
		RunRefusals:        make([]hostdispatcher.RunRefusal, 0, min(len(l.runRefusals), hostdispatcher.MaxRunRefusals)),
	}
	if st.LastTickFailure != nil {
		hb.TickFailureCode = st.LastTickFailure.Code
	}
	// The declaration (ADR-104 A3 item 2, A4): capacity, implement limit and
	// group limits are each a fresh copy, absent on the wire when unset, and
	// sent independently of the others.
	if c := l.declaration.Capacity; c != nil {
		n := *c
		hb.HostCapacity = &n
	}
	if il := l.declaration.ImplementLimit; il != nil {
		n := *il
		hb.HostImplementLimit = &n
	}
	if g := l.declaration.GroupLimits; len(g) > 0 {
		hb.HostGroupLimits = maps.Clone(g)
	}
	refs := make([]hostDispatchRunRefusal, 0, len(l.runRefusals))
	for _, ref := range l.runRefusals {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool {
		if !refs[i].LastAt.Equal(refs[j].LastAt) {
			return refs[i].LastAt.After(refs[j].LastAt)
		}
		return refs[i].RunID < refs[j].RunID
	})
	if len(refs) > hostdispatcher.MaxRunRefusals {
		refs = refs[:hostdispatcher.MaxRunRefusals]
	}
	now := l.now()
	for _, ref := range refs {
		disp := hostDispatchRefusalDisposition(ref.Code, ref.FirstAt, now)
		out := hostdispatcher.RunRefusal{
			RunID: ref.RunID, StageID: ref.StageID, Code: ref.Code, Detail: ref.Detail,
			Disposition: disp, FirstAt: ref.FirstAt, LastAt: ref.LastAt,
		}
		if disp == hostdispatcher.DispositionBudgetBlocked {
			out.BudgetSource = hostDispatchBudgetSourceOf(ref.Detail)
		}
		hb.RunRefusals = append(hb.RunRefusals, out)
	}
	return hb
}

// offerHeartbeat hands this tick's snapshot to the publisher without blocking
// (#5489): when the one-slot mailbox is full, the pending snapshot is drained
// and replaced, so the latest wins. The caller holds l.mu, so this is the only
// sender.
func (l *hostDispatchLoop) offerHeartbeat() {
	hb := l.heartbeatSnapshot()
	for {
		select {
		case l.heartbeats <- hb:
			return
		default:
		}
		select {
		case <-l.heartbeats:
		default:
		}
	}
}

// startHeartbeatPublisher runs the one publisher goroutine until ctx is done
// and returns a channel closed when it exits. Each snapshot is POSTed under a
// hostDispatchHeartbeatTimeout deadline derived from ctx, so a cancel aborts an
// in-flight POST.
func (l *hostDispatchLoop) startHeartbeatPublisher(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case hb := <-l.heartbeats:
				l.publishOnce(ctx, hb)
			}
		}
	}()
	return done
}

// publishOnce POSTs one snapshot and reports whether the acknowledgement
// retained the snapshot's declaration (heartbeatRetainedDeclaration), latching
// declarationAcked when it did. A failure (transport, a 403 or 404 from an
// older server, a 5xx) never fails a tick: it is logged once per distinct
// heartbeatErrKey, and a success resets the dedupe. A success whose
// dropped_refusals is non-zero is logged once per distinct count: a dropped
// entry's run reads live on the server while this dispatcher refuses it. A
// success whose dropped_declaration is non-empty is logged once per distinct
// (bounded) value. A success whose host_label differs from this process's
// resolved label is warned about once per pair (warnTokenLabelMismatch).
// pubMu serialises calls from the publisher goroutine and the tick.
func (l *hostDispatchLoop) publishOnce(ctx context.Context, hb hostdispatcher.Heartbeat) bool {
	l.pubMu.Lock()
	defer l.pubMu.Unlock()
	pctx, cancel := context.WithTimeout(ctx, l.heartbeatTimeout)
	resp, status, err := l.publishHeartbeat(pctx, hb)
	cancel()
	dropped := resp.DroppedRefusals
	retained := heartbeatRetainedDeclaration(hb, resp, status, err)
	if retained {
		l.declarationAcked.Store(true)
	}
	if err != nil {
		if key := heartbeatErrKey(err); key != l.heartbeatLastErr {
			l.heartbeatLastErr = key
			l.logf("heartbeat publish failed (ticks continue; logged once per distinct error): %v", err)
		}
	} else {
		l.heartbeatLastErr = ""
		if dropped != l.heartbeatLastDropped {
			l.heartbeatLastDropped = dropped
			if dropped > 0 {
				l.logf("heartbeat stored with %d run_refusals entries dropped as off-grammar; the server reads those runs as live (check that the dispatcher and server versions match; logged once per distinct count)", dropped)
			}
		}
		if dd := hostdispatcher.BoundText(resp.DroppedDeclaration); dd != l.heartbeatLastDroppedDeclaration {
			l.heartbeatLastDroppedDeclaration = dd
			if dd != "" {
				l.logf("heartbeat stored but the server dropped this host's declaration (dropped_declaration=%s; fix %s and restart the dispatcher); markers stay held until a declaration is retained (logged once per distinct value)", dd, droppedDeclarationInput(dd))
			}
		}
		l.warnTokenLabelMismatch(resp.HostLabel)
	}
	if l.heartbeatDelivered != nil {
		l.heartbeatDelivered(hb, err)
	}
	return retained
}

// heartbeatRetainedDeclaration is the strict retained-acknowledgement rule
// (ADR-104 A3 item 2, #5616 condition C2): the snapshot carried a
// declaration (host_capacity, host_implement_limit or, since A4,
// host_group_limits), the POST answered HTTP 200 exactly with a decodable
// body (err nil), the server echoed a non-empty host_label (an A5 server
// always does; a pre-A5 server refuses the declaration fields with a 400, as
// a pre-A6 server does host_group_limits), and the server dropped no
// declaration field. Any other 2xx, an empty object or a missing echo is not
// an acknowledgement.
func heartbeatRetainedDeclaration(hb hostdispatcher.Heartbeat, resp hostdispatcher.HeartbeatResponse, status int, err error) bool {
	if hb.HostCapacity == nil && hb.HostImplementLimit == nil && len(hb.HostGroupLimits) == 0 {
		return false
	}
	return err == nil && status == http.StatusOK && resp.HostLabel != "" && resp.DroppedDeclaration == ""
}

// declarationGateClosed is the startup prerequisite (ADR-104 A3 item 2), in
// one place: a configured declaration no acknowledgement has retained yet.
// An unconfigured dispatcher is never gated.
func (l *hostDispatchLoop) declarationGateClosed() bool {
	return l.declaration.configured() && !l.declarationAcked.Load()
}

// heartbeatErrKey is publishOnce's dedupe key. An *apiError keys on status and
// code, never on Error(): that appends the error_ref every 5xx carries, which
// is the per-request id and so differs on every tick.
func heartbeatErrKey(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return fmt.Sprintf("http %d %s", ae.StatusCode, ae.Code)
	}
	return err.Error()
}

// warnTokenLabelMismatch compares the server-echoed host_label (the label
// the server stored this dispatcher's heartbeat under: its token subject's
// host-dispatcher/<host>) with the label this process's markers send. ADR-094
// A5 matches a declaration's label EXACTLY, so on a mismatch the dispatcher's
// declaration never governs this host's host:<label>:* groups. It is a
// warning, not a refusal, logged once per (token label, resolved label) pair.
// An empty echo (an older server) is silent. An empty resolved label reads as
// `unknown`, the host the server files label-less markers under, and the
// remedy is then FISHHAWK_HOST_LABEL: minting host-dispatcher/ with an empty
// label is impossible. Only the server echo is interpolated, never anything
// derived from the bearer.
func (l *hostDispatchLoop) warnTokenLabelMismatch(tokenLabel string) {
	if tokenLabel == "" {
		return
	}
	resolved := l.hostLabel
	if resolved == "" {
		resolved = unknownHostLabel
	}
	if tokenLabel == resolved {
		return
	}
	tokenLabel = hostdispatcher.BoundText(tokenLabel)
	key := tokenLabel + "\x00" + resolved
	if l.heartbeatLabelWarned[key] {
		return
	}
	if l.heartbeatLabelWarned == nil {
		l.heartbeatLabelWarned = map[string]bool{}
	}
	l.heartbeatLabelWarned[key] = true
	if l.hostLabel == "" {
		l.logf("warning: this dispatcher's token subject is host-dispatcher/%s, but its host label did not resolve, so its markers file under host %q; ADR-094 A5 matches a declaration's label exactly, so this dispatcher's declaration never governs the host:%s:* groups. Set %s=%s so the markers carry the token's label (logged once)",
			tokenLabel, unknownHostLabel, unknownHostLabel, hostLabelEnv, tokenLabel)
		return
	}
	l.logf("warning: this dispatcher's token subject is host-dispatcher/%s, but its markers send host label %q; ADR-094 A5 matches a declaration's label exactly, so this dispatcher's declaration never governs the host:%s:* groups. Re-mint the token with `fishhawkd token issue --subject host-dispatcher/%s`, or set %s=%s (logged once)",
		tokenLabel, resolved, resolved, resolved, hostLabelEnv, tokenLabel)
}

// postHeartbeat is the default publish seam: POST hostdispatcher.HeartbeatRoute
// under the dispatcher's own token, returning the decoded 2xx body and the
// HTTP status (heartbeatRetainedDeclaration accepts only a 200).
func (l *hostDispatchLoop) postHeartbeat(ctx context.Context, hb hostdispatcher.Heartbeat) (hostdispatcher.HeartbeatResponse, int, error) {
	body, err := json.Marshal(hb)
	if err != nil {
		return hostdispatcher.HeartbeatResponse{}, 0, err
	}
	var resp hostdispatcher.HeartbeatResponse
	status, err := l.api.doWithStatus(ctx, http.MethodPost, hostdispatcher.HeartbeatRoute, body, nil, &resp)
	if err != nil {
		return hostdispatcher.HeartbeatResponse{}, status, err
	}
	return resp, status, nil
}

// tick is one dispatcher round. A tick error is logged and never spawns; only
// a lost state-dir lock is returned (the loop must stop). Every non-paused
// early return records last_tick_failure; only a tick that finishes its
// candidate pass stamps last_complete_tick_at (#5402).
func (l *hostDispatchLoop) tick(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status.LastTickAt = l.now().UTC()
	l.status.LastTickFailure = nil
	// Deferred calls run last-in first-out: offerHeartbeat runs after
	// writeStatus, inside the deferred tail, so a paused or failing tick
	// publishes too (#5489).
	defer l.offerHeartbeat()
	defer l.writeStatus()

	if !l.lockHeld() {
		l.noteTickFailure(hdRefuseLockLost)
		return fmt.Errorf("%s: another dispatcher took %s", hdRefuseLockLost, filepath.Join(l.cfg.StateDir, hostDispatchLockFile))
	}
	if p, err := l.paused(); p {
		l.status.Paused = true
		if err != nil {
			l.noteRefusal(hdRefusePauseCheck, "", "")
			l.logf("pause check failed (treated as paused): %v", err)
		}
		return nil
	}
	l.status.Paused = false

	ledger, err := loadHostDispatchLedger(l.cfg.StateDir)
	if err != nil {
		l.noteTickFailure(hdRefuseLedgerRead)
		l.logf("ledger read failed; no spawns this tick: %v", err)
		return nil
	}
	l.ledger = ledger
	l.rollDay()

	l.reap(ctx)
	l.refreshInFlight(ctx)
	if err := l.persistLedger(); err != nil {
		l.noteTickFailure(hdRefuseLedgerWrite)
		l.logf("ledger write failed; no spawns this tick: %v", err)
		return nil
	}

	// The startup prerequisite (ADR-104 A3 item 2): a dispatcher that declares
	// its host publishes a heartbeat synchronously, bounded by heartbeatTimeout,
	// and lists no candidates and POSTs no marker until one acknowledgement
	// retained the declaration. run's first tick is immediate, so the first
	// heartbeat (and its token-label check) precedes the first candidate pass.
	// The deferred tail still writes status and offers a heartbeat, so the
	// next tick retries. Once acknowledged, the gate stays open: later
	// heartbeat failures follow ADR-094 A5's freshness and fallback rules.
	if l.declarationGateClosed() {
		l.publishOnce(ctx, l.heartbeatSnapshot())
		if l.declarationGateClosed() {
			l.noteTickFailure(hdRefuseDeclarationUnacked)
			if !l.declarationHeldLogged {
				l.declarationHeldLogged = true
				l.logf("markers held until the host declaration is acknowledged (%s): no heartbeat has yet answered 200 with this host's declaration retained; ticks keep retrying (logged once)", hdRefuseDeclarationUnacked)
			}
			return nil
		}
	}

	candidates, err := l.listCandidates(ctx)
	if err != nil {
		l.noteTickFailure(hdRefuseListFailed)
		l.logf("list local runs failed; no spawns this tick: %v", err)
		return nil
	}
	l.evalTick++
	l.order(candidates)

	// A campaign-state or held refusal deprioritises the run until a fresh
	// evaluation of it stops refusing; a run this tick does not reach keeps
	// its tier AND its older lastEvaluated, so it sorts ahead of the runs that
	// spent the budget next tick.
	refused := make(map[string]bool, len(l.deprioritised))
	for id := range l.deprioritised {
		refused[id] = true
	}
	// The per-tick cap charges NEW candidates only (ADR-104 A3 item 3): a run
	// whose last concurrency_slot_queued answer is younger than the QueueTTL
	// (a live l.queued record, kept across a transient refusal and dropped on
	// an episode-ending outcome, #5725) is a refresh, and its re-POST keeps
	// its queue row's FIFO position, so it never increments attempts. The
	// refresh set is read ONCE, right after order and BEFORE any evaluate,
	// because record mutates l.queued during the pass. order sorts every
	// refresh (tier 1) ahead of every new candidate, so attempts is still 0
	// when the refreshes are done and the cap's break can only ever be reached
	// on a new candidate: it never strands a refresh
	// (TestTick_QueuedRefreshesExemptFromPerTickCap). The memory-pressure stop
	// and every evaluate and Admit check (hold, pause, share, daily cap,
	// campaign, budget) still apply to refreshes. A restarted loop has an
	// empty l.queued, so every candidate is new for one tick.
	refreshes := make(map[string]bool, len(l.queued))
	for _, r := range candidates {
		if _, ok := l.queuedLive(r.ID); ok {
			refreshes[r.ID] = true
		}
	}
	attempts := 0
	l.outcomes = l.outcomes[:0]
	for i, run := range candidates {
		refresh := refreshes[run.ID]
		if attempts >= l.cfg.PerTickCap {
			// Global only: cap_reached:per_tick is never a run_refusals entry,
			// and the runs it leaves keep their entries for a later tick.
			l.noteRefusal(hdRefuseCapPerTick, run.ID, "")
			l.logf("%s: %d candidate(s) left for a later tick", hdRefuseCapPerTick, len(candidates)-i)
			break
		}
		id, perr := uuid.Parse(run.ID)
		if perr != nil {
			continue
		}
		before := l.gateCalls
		o := l.core.evaluate(ctx, id)
		l.lastEvaluated[run.ID] = l.evalTick
		if !refresh && (o.CampaignRefused || l.gateCalls != before) {
			attempts++
		}
		l.record(o, refused, run.MergeCandidatePass)
		if o.StopMarkers {
			l.logf("host memory pressure: no more markers this tick")
			break
		}
	}
	l.pruneRunRefusals(candidates)
	// Expired queue records are dropped once per pass, which bounds the map.
	for id, q := range l.queued {
		if !l.queueRecordLive(q) {
			delete(l.queued, id)
		}
	}
	// A per-tick-cap or memory-pressure break still counts as a completed pass.
	l.status.LastCompleteTickAt = l.now().UTC()
	// Like runRefusals, the deprioritised set keeps only runs still in this
	// tick's candidate list: a run that went terminal or left the list is never
	// evaluated again, so it would otherwise hold its entry until a restart.
	live := make(map[string]bool, len(candidates))
	for _, r := range candidates {
		live[r.ID] = true
	}
	for id := range refused {
		if !live[id] {
			delete(refused, id)
		}
	}
	l.deprioritised = refused
	for k, runID := range l.refusedPass {
		if !refused[runID] {
			delete(l.refusedPass, k)
		}
	}
	// The rotation state is bounded by the deprioritised set, and so by the live
	// candidates: a run that left tier 5 is re-stamped by the evaluation that
	// puts it back.
	for id := range l.lastEvaluated {
		if !refused[id] {
			delete(l.lastEvaluated, id)
		}
	}
	return nil
}

// record folds one evaluation into the loop state. pass is the run's list
// row's merge-candidate pass (nil without one): a deprioritisation logged
// while the row carries a pass marks that pass currently refused under its
// key (refusedPass), and any evaluation of the run first forgets the run's
// older keys.
func (l *hostDispatchLoop) record(o hostDispatchOutcome, refused map[string]bool, pass *runMergeCandidatePass) {
	l.noteCapacityWarning(o)
	l.outcomes = append(l.outcomes, o)
	switch {
	case o.QueueEpisode:
		// A new episode starts when there is no live record, or the live one
		// is for another stage; otherwise the answer refreshes LastQueued.
		if q, ok := l.queuedLive(o.RunID); ok && q.StageID == o.StageID {
			q.LastQueued = l.now()
			l.queued[o.RunID] = q
		} else {
			now := l.now()
			l.queued[o.RunID] = hdQueueRecord{StageID: o.StageID, Since: now, LastQueued: now}
		}
	case l.keepQueueRecord(o):
		// A transient refusal while the server row may still be live: the
		// standing is kept unchanged, bounded by its LastQueued (#5725).
	default:
		delete(l.queued, o.RunID)
	}
	l.headOfLineTierForgetRun(o.RunID)
	if o.CampaignRefused || o.Held {
		refused[o.RunID] = true
		if pass != nil {
			l.refusedPass[headOfLineTierKeyOf(pass)] = o.RunID
		}
	} else {
		delete(refused, o.RunID)
	}
	if o.Spawned {
		delete(l.runRefusals, o.RunID)
		l.ownRuns[o.RunID] = true
		l.logf("spawned run=%s stage=%s (%s) respawn=%v log=%s", o.RunID, o.StageID, o.StageType, o.Respawn, o.LogPath)
		return
	}
	if o.Refusal == "" || hostDispatchBenignRefusals[o.Refusal] {
		delete(l.runRefusals, o.RunID)
		return
	}
	l.noteRefusal(o.Refusal, o.RunID, o.StageID)
	prev, seen := l.runRefusals[o.RunID]
	repeated := hostDispatchRefusalRepeated(prev, seen, o)
	now := l.now().UTC()
	first := now
	if repeated {
		first = prev.FirstAt
	}
	l.runRefusals[o.RunID] = hostDispatchRunRefusal{
		RunID:   o.RunID,
		StageID: o.StageID,
		Code:    o.Refusal,
		FirstAt: first,
		LastAt:  now,

		// The writer bound (S4): control characters dropped, 300 bytes.
		Detail: boundHostDispatchText(o.Detail),
	}
	if !repeated {
		l.logf("refused run=%s stage=%s: %s %s", o.RunID, o.StageID, o.Refusal, o.Detail)
	}
}

// queueRecordLive reports whether q's last concurrency_slot_queued answer is
// younger than the server's QueueTTL, so the server row may still be live.
func (l *hostDispatchLoop) queueRecordLive(q hdQueueRecord) bool {
	return l.now().Sub(q.LastQueued) < hostDispatchQueueTTL
}

// queuedLive returns runID's queue record when it is present AND live.
func (l *hostDispatchLoop) queuedLive(runID string) (hdQueueRecord, bool) {
	q, ok := l.queued[runID]
	if !ok || !l.queueRecordLive(q) {
		return hdQueueRecord{}, false
	}
	return q, true
}

// keepQueueRecord reports whether a non-queued outcome keeps the run's refresh
// standing (#5725, ADR-104 A3 item 3): only a transient refusal of the SAME
// stage while its record is still live. A spawn or an episode-ending outcome
// (hostDispatchQueueEpisodeEnds) drops it.
func (l *hostDispatchLoop) keepQueueRecord(o hostDispatchOutcome) bool {
	if o.Spawned || hostDispatchQueueEpisodeEnds[o.Refusal] {
		return false
	}
	q, ok := l.queuedLive(o.RunID)
	if !ok {
		return false
	}
	return o.StageID == "" || o.StageID == q.StageID
}

// reap terminates this process's own runners for a run that is now cancelled,
// or whose linked campaign is cancelled. A read error keeps the run (retried
// next tick).
func (l *hostDispatchLoop) reap(ctx context.Context) {
	ids := make([]string, 0, len(l.ownRuns))
	for id := range l.ownRuns {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		var run Run
		if err := l.api.do(ctx, http.MethodGet, "/v0/runs/"+id+"?include=campaign_link", nil, &run); err != nil {
			l.logf("reap read run=%s failed: %v", id, err)
			continue
		}
		campaignCancelled := false
		if run.CampaignLink != nil && run.CampaignLink.Status == campaignLinkStatusLinked {
			for _, c := range run.CampaignLink.Campaigns {
				if c.State == "cancelled" {
					campaignCancelled = true
				}
			}
		}
		switch {
		case run.State == "cancelled" || campaignCancelled:
			n := l.terminate(id)
			l.logf("reaped %d runner(s) for run=%s (run %s, campaign cancelled=%v)", n, id, run.State, campaignCancelled)
			delete(l.ownRuns, id)
			for sid, e := range l.ledger.InFlight {
				if e.RunID == id {
					delete(l.ledger.InFlight, sid)
				}
			}
		case runStateIsTerminal(run.State):
			delete(l.ownRuns, id)
		}
	}
}

// refreshInFlight keeps the ledger entries whose stage the server still
// reports dispatched or running (one stage list per run). A read error keeps
// the entry, so it still counts toward max in-flight (fail closed).
func (l *hostDispatchLoop) refreshInFlight(ctx context.Context) {
	byRun := map[string][]string{}
	for sid, e := range l.ledger.InFlight {
		byRun[e.RunID] = append(byRun[e.RunID], sid)
	}
	for runID, sids := range byRun {
		id, err := uuid.Parse(runID)
		if err != nil {
			continue
		}
		stages, err := l.api.ListRunStages(ctx, id)
		if err != nil {
			l.logf("in-flight read run=%s failed (kept): %v", runID, err)
			continue
		}
		live := map[string]bool{}
		for _, st := range stages {
			if st.State == "dispatched" || st.State == "running" {
				live[st.ID] = true
			}
		}
		for _, sid := range sids {
			if !live[sid] {
				delete(l.ledger.InFlight, sid)
			}
		}
	}
}

func (l *hostDispatchLoop) listCandidates(ctx context.Context) ([]Run, error) {
	seen := map[string]bool{}
	var out []Run
	for _, state := range []string{"pending", "running"} {
		cursor := ""
		for page := 0; page < hostDispatchListMaxPages; page++ {
			res, err := l.api.ListRuns(ctx, listRunsFilter{RunnerKind: driveRunnerKindLocal, State: state, Limit: hostDispatchListPageLimit, Cursor: cursor, Include: headOfLineTierListInclude})
			if err != nil {
				return nil, err
			}
			for _, r := range res.Items {
				if !seen[r.ID] {
					seen[r.ID] = true
					out = append(out, r)
				}
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	}
	return out, nil
}

// headOfLineTierListInclude is the list include listCandidates sends on both
// state lists (#5683): the server then carries a running row's live
// merge-candidate verify pass awaiting a runner as merge_candidate_pass.
const headOfLineTierListInclude = "merge_candidate_pass"

// The five candidate tiers order() ranks (#5683). The per-tick cap's meaning
// is unchanged (ADR-104 A3 item 3): it bounds NEW candidates only, so tier 1
// is never charged and tiers 2 to 5 are.
const (
	// headOfLineTierRefresh: a run this process recorded as queued whose last
	// queued answer is younger than the QueueTTL (a live hdQueueRecord, kept
	// across a transient refusal, #5725), re-POSTed uncharged. A concurrency-queued
	// merge-candidate pass is a refresh, so slot waiting is unaffected.
	headOfLineTierRefresh = 1
	// headOfLineTierLiveHeadPass: a live queue head's pass that is not
	// currently refused; charged, but first among charged candidates.
	headOfLineTierLiveHeadPass = 2
	// headOfLineTierOtherPass: any other pass that is not currently refused.
	headOfLineTierOtherPass = 3
	// headOfLineTierPlain: a plain new candidate.
	headOfLineTierPlain = 4
	// headOfLineTierDeprioritised: a deprioritised run, EVERY currently
	// refused pass included, a live head's too (operator decision: kept in
	// tier 2, a refused live head would spend the only charged unit at cap 1
	// every tick and starve every other candidate).
	headOfLineTierDeprioritised = 5
)

// headOfLineTierPassKey identifies one merge-candidate pass: the implement
// stage plus the live trigger row's chain sequence, so a later pass on the
// same stage is a new key.
type headOfLineTierPassKey struct {
	StageID         string
	TriggerSequence int64
}

func headOfLineTierKeyOf(p *runMergeCandidatePass) headOfLineTierPassKey {
	return headOfLineTierPassKey{StageID: p.StageID, TriggerSequence: p.TriggerSequence}
}

// headOfLineTierForgetRun drops every refusedPass entry of runID (a fresh
// evaluation replaces them).
func (l *hostDispatchLoop) headOfLineTierForgetRun(runID string) {
	for k, id := range l.refusedPass {
		if id == runID {
			delete(l.refusedPass, k)
		}
	}
}

// headOfLineTierPassRefused reports whether r's pass is currently refused:
// r is deprioritised AND record() logged that deprioritisation while r's row
// carried this same pass key.
func (l *hostDispatchLoop) headOfLineTierPassRefused(r Run) bool {
	if r.MergeCandidatePass == nil || !l.deprioritised[r.ID] {
		return false
	}
	return l.refusedPass[headOfLineTierKeyOf(r.MergeCandidatePass)] == r.ID
}

// headOfLineTierFor is r's candidate tier (headOfLineTierRefresh ..
// headOfLineTierDeprioritised).
func (l *hostDispatchLoop) headOfLineTierFor(r Run) int {
	if _, ok := l.queuedLive(r.ID); ok {
		return headOfLineTierRefresh
	}
	if p := r.MergeCandidatePass; p != nil && !l.headOfLineTierPassRefused(r) {
		if p.LiveHead {
			return headOfLineTierLiveHeadPass
		}
		return headOfLineTierOtherPass
	}
	if l.deprioritised[r.ID] {
		return headOfLineTierDeprioritised
	}
	return headOfLineTierPlain
}

// order sorts candidates into five tiers (headOfLineTierFor, #5683): queued
// refreshes (oldest episode first); a live queue head's merge-candidate pass
// that is not currently refused; other unrefused passes; plain new
// candidates; and deprioritised runs — refused for campaign state or after
// the gate admitted them, every currently refused pass included, a live
// head's too — moved last, never skipped without a fresh evaluation. Tiers 2
// to 4 order by created_at and id. The deprioritised tier is ordered
// least-recently-evaluated first, then created_at and id, so a run the
// per-tick cap left unreached sorts ahead of the runs that spent the budget.
func (l *hostDispatchLoop) order(runs []Run) {
	sort.SliceStable(runs, func(i, j int) bool {
		a, b := runs[i], runs[j]
		ra, rb := l.headOfLineTierFor(a), l.headOfLineTierFor(b)
		if ra != rb {
			return ra < rb
		}
		if ra == headOfLineTierRefresh {
			ea, eb := l.queued[a.ID].Since, l.queued[b.ID].Since
			if !ea.Equal(eb) {
				return ea.Before(eb)
			}
		}
		if ra == headOfLineTierDeprioritised {
			la, lb := l.lastEvaluated[a.ID], l.lastEvaluated[b.ID]
			if la != lb {
				return la < lb
			}
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}

// Admit is the hostDispatchGate: the pause file, then the caps (the optional
// dispatcher share, then the daily cap), then the ledger reservation (spawn
// count + in-flight entry), persisted BEFORE the core records the act or
// POSTs the marker. A ledger write failure refuses.
func (l *hostDispatchLoop) Admit(_ context.Context, c hostDispatchCandidate) (func(), string, error) {
	l.gateCalls++
	if p, err := l.paused(); p {
		if err != nil {
			return nil, hdRefusePauseCheck, nil
		}
		return nil, hdRefusePaused, nil
	}
	if l.ledger == nil {
		return nil, hdRefuseLedgerRead, nil
	}
	l.rollDay()
	_, already := l.ledger.InFlight[c.StageID]
	inFlight := len(l.ledger.InFlight)
	if already {
		inFlight--
	}
	// An explicit dispatcher share still refuses before any marker POST; 0 is
	// no share (ADR-104 A3 item 1).
	if l.cfg.MaxInFlight > 0 && inFlight >= l.cfg.MaxInFlight {
		return nil, hdRefuseCapInFlight, nil
	}
	if l.cfg.DailyCap > 0 && l.ledger.SpawnsToday >= l.cfg.DailyCap {
		return nil, hdRefuseCapDaily, nil
	}
	prevEntry := l.ledger.InFlight[c.StageID]
	l.ledger.SpawnsToday++
	l.ledger.InFlight[c.StageID] = hdLedgerEntry{RunID: c.RunID, StageID: c.StageID, SpawnedAt: l.now().UTC()}
	undo := func() {
		l.ledger.SpawnsToday--
		if already {
			l.ledger.InFlight[c.StageID] = prevEntry
		} else {
			delete(l.ledger.InFlight, c.StageID)
		}
	}
	if err := l.persistLedger(); err != nil {
		undo()
		l.logf("ledger write failed for run=%s stage=%s: %v", c.RunID, c.StageID, err)
		return nil, hdRefuseLedgerWrite, nil
	}
	released := false
	return func() {
		if released {
			return
		}
		released = true
		undo()
		if err := l.persistLedger(); err != nil {
			l.logf("ledger write failed releasing run=%s stage=%s: %v", c.RunID, c.StageID, err)
		}
	}, "", nil
}

// Allowed and Reserve are the persisted hostDispatchRespawnCounter: a used
// (stage, epoch) key survives a restart, so a restart never grants a second
// stale re-spawn for the same marker epoch (ADR-104 Q2).
func (l *hostDispatchLoop) Allowed(stageID string, epoch time.Time) bool {
	return l.ledger != nil && !l.ledger.Respawns[respawnKey(stageID, epoch)]
}

// Release returns a reservation whose attempt ended before a spawn. A persist
// failure keeps the key (the epoch stays consumed: fail safe).
func (l *hostDispatchLoop) Release(stageID string, epoch time.Time) error {
	if l.ledger == nil {
		return errors.New("no ledger loaded")
	}
	k := respawnKey(stageID, epoch)
	if !l.ledger.Respawns[k] {
		return nil
	}
	delete(l.ledger.Respawns, k)
	if err := l.persistLedger(); err != nil {
		l.ledger.Respawns[k] = true
		return err
	}
	return nil
}

func (l *hostDispatchLoop) Reserve(stageID string, epoch time.Time) (bool, error) {
	if l.ledger == nil {
		return false, errors.New("no ledger loaded")
	}
	k := respawnKey(stageID, epoch)
	if l.ledger.Respawns[k] {
		return false, nil
	}
	l.ledger.Respawns[k] = true
	if err := l.persistLedger(); err != nil {
		delete(l.ledger.Respawns, k)
		return false, err
	}
	return true, nil
}
