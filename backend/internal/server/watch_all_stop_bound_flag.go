package server

// The fishhawkd setting that bounds an officer-of-the-watch all-stop engage's
// expires_at (ADR-151 D5, #6185): --watch-all-stop-max-expiry /
// FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY. serve.go calls exactly these three,
// in order: RegisterWatchAllStopMaxExpiry before flag parsing, Resolve right
// after it (before any database dial) and Apply on the server.Config it
// builds. The seam lives here, not in package main, so a server test drives
// the same register/resolve/apply chain into New and observes the HTTP
// answer change (approval condition 11).

import (
	"flag"
	"fmt"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
)

const (
	// WatchAllStopMaxExpiryFlag is the fishhawkd flag name.
	WatchAllStopMaxExpiryFlag = "watch-all-stop-max-expiry"
	// WatchAllStopMaxExpiryEnv is the flag's environment twin. An explicitly
	// empty value is treated as unset (the envOr convention): the default
	// applies.
	WatchAllStopMaxExpiryEnv = "FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY"
)

// WatchAllStopMaxExpirySetting is the registered flag. Resolve validates its
// value; Apply assigns only a value Resolve accepted.
type WatchAllStopMaxExpirySetting struct {
	raw      *string
	resolved time.Duration
}

// RegisterWatchAllStopMaxExpiry registers --watch-all-stop-max-expiry on fs.
// Its default is getenv(FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY) when that is
// non-empty, else allstop.DefaultWatchMaxExpiry; a flag on the command line
// beats the environment.
func RegisterWatchAllStopMaxExpiry(fs *flag.FlagSet, getenv func(string) string) *WatchAllStopMaxExpirySetting {
	def := allstop.DefaultWatchMaxExpiry.String()
	if v := getenv(WatchAllStopMaxExpiryEnv); v != "" {
		def = v
	}
	return &WatchAllStopMaxExpirySetting{raw: fs.String(WatchAllStopMaxExpiryFlag, def,
		"ADR-151 D5 officer-of-the-watch all-stop expiry bound (#6185): how far ahead a watch seat's "+
			"repository all-stop engage may set expires_at. A request beyond it is REFUSED 400 "+
			"watch_all_stop_expiry_too_far, never clamped. A Go duration; default 24h. An empty "+
			"FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY is unset. A non-positive or unparseable value fails "+
			"startup. Contract: backend/cmd/fishhawkd/README.md.")}
}

// Resolve validates the parsed value: it must be a positive Go duration. An
// unparseable or non-positive value is an error naming the flag, the env var
// and the value (startup fails; there is no fallback to the default).
func (s *WatchAllStopMaxExpirySetting) Resolve() (time.Duration, error) {
	raw := *s.raw
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("--%s / %s: %q is not a Go duration: %w", WatchAllStopMaxExpiryFlag, WatchAllStopMaxExpiryEnv, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--%s / %s: %q must be a positive duration", WatchAllStopMaxExpiryFlag, WatchAllStopMaxExpiryEnv, raw)
	}
	s.resolved = d
	return d, nil
}

// Apply assigns the resolved bound to cfg.WatchAllStopMaxExpiry. Before a
// successful Resolve it leaves cfg untouched.
func (s *WatchAllStopMaxExpirySetting) Apply(cfg *Config) {
	if s.resolved > 0 {
		cfg.WatchAllStopMaxExpiry = s.resolved
	}
}
