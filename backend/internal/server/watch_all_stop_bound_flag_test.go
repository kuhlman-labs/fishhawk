package server

import (
	"flag"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
)

// watchAllStopBoundServer builds the watch all-stop fixture's server through
// the REAL fishhawkd seam serve.go calls: RegisterWatchAllStopMaxExpiry on a
// fresh FlagSet reading the process environment (os.Getenv, as serve.go
// does), the flag parse, Resolve and Apply onto the Config handed to New.
func watchAllStopBoundServer(t *testing.T, args ...string) *watchAllStopFixture {
	t.Helper()
	f := newWatchAllStopFixture(t)
	fs := flag.NewFlagSet("fishhawkd serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	setting := RegisterWatchAllStopMaxExpiry(fs, os.Getenv)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	if _, err := setting.Resolve(); err != nil {
		t.Fatalf("resolve %v: %v", args, err)
	}
	cfg := Config{Addr: "127.0.0.1:0", AllStopStore: f.store, AuditRepo: f.aud, WatchSeatRepo: f.seats}
	setting.Apply(&cfg)
	f.s = New(cfg)
	return f
}

// TestWatchAllStopBound_FlagOrEnvChangesHTTPAnswer (approval condition 11):
// the SAME watch engage (expires_at 30h ahead) is answered differently by a
// server whose bound came through the real register/resolve/apply seam with a
// non-default env value or flag. The default (and an explicitly empty env
// value, which is unset) refuses it 400 watch_all_stop_expiry_too_far; env
// 48h and flag 48h admit it (200); the flag beats the env in both
// directions. MECHANISM: an Apply that does not assign leaves Config at zero
// (the 24h default), so every 48h arm goes 400.
func TestWatchAllStopBound_FlagOrEnvChangesHTTPAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      string
		args     []string
		wantCode int
		wantErr  string
	}{
		{name: "default", wantCode: http.StatusBadRequest, wantErr: "watch_all_stop_expiry_too_far"},
		{name: "empty env is unset", env: "", wantCode: http.StatusBadRequest, wantErr: "watch_all_stop_expiry_too_far"},
		{name: "env 48h", env: "48h", wantCode: http.StatusOK},
		{name: "flag 48h", args: []string{"--watch-all-stop-max-expiry=48h"}, wantCode: http.StatusOK},
		{name: "flag 48h beats env 12h", env: "12h", args: []string{"--watch-all-stop-max-expiry=48h"}, wantCode: http.StatusOK},
		{name: "flag 12h beats env 48h", env: "48h", args: []string{"--watch-all-stop-max-expiry=12h"}, wantCode: http.StatusBadRequest, wantErr: "watch_all_stop_expiry_too_far"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(WatchAllStopMaxExpiryEnv, tc.env)
			f := watchAllStopBoundServer(t, tc.args...)
			w := f.serve(t, http.MethodPost, "/v0/all-stop/engage", watchEngageBody(allStopVerbRepo, inHours(30)), false)
			if w.Code != tc.wantCode {
				t.Fatalf("30h watch engage = %d %s; want %d", w.Code, w.Body.String(), tc.wantCode)
			}
			if tc.wantErr != "" {
				if got := allStopErrCode(t, w); got != tc.wantErr {
					t.Fatalf("code = %q; want %q", got, tc.wantErr)
				}
				if got := f.refusalRows(t); len(got) != 1 || got[0] != tc.wantErr {
					t.Fatalf("refusal rows = %v; want exactly [%s]", got, tc.wantErr)
				}
				return
			}
			if got := f.refusalRows(t); len(got) != 0 {
				t.Fatalf("an admitted engage wrote refusal rows %v", got)
			}
		})
	}
}

// TestWatchAllStopBound_ResolveRefusals: an unparseable or non-positive value,
// through the env var or the flag, fails Resolve naming the flag, the env var
// and the value, and Apply then leaves the Config untouched (no silent
// fallback). An explicitly empty env value is unset: the default resolves.
func TestWatchAllStopBound_ResolveRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, env, flagVal, value string
	}{
		{name: "env abc", env: "abc", value: "abc"},
		{name: "env 0s", env: "0s", value: "0s"},
		{name: "env -1h", env: "-1h", value: "-1h"},
		{name: "flag abc", flagVal: "abc", value: "abc"},
		{name: "flag 0s", flagVal: "0s", value: "0s"},
		{name: "flag empty", flagVal: "", value: `""`},
		{name: "flag -1h beats env 48h", env: "48h", flagVal: "-1h", value: "-1h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(WatchAllStopMaxExpiryEnv, tc.env)
			fs := flag.NewFlagSet("fishhawkd serve", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			setting := RegisterWatchAllStopMaxExpiry(fs, os.Getenv)
			var args []string
			if strings.HasPrefix(tc.name, "flag") {
				args = []string{"--watch-all-stop-max-expiry=" + tc.flagVal}
			}
			if err := fs.Parse(args); err != nil {
				t.Fatalf("parse: %v", err)
			}
			d, err := setting.Resolve()
			if err == nil {
				t.Fatalf("resolved to %s; want a refusal", d)
			}
			for _, want := range []string{"--watch-all-stop-max-expiry", WatchAllStopMaxExpiryEnv, strings.Trim(tc.value, `"`)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			cfg := Config{WatchAllStopMaxExpiry: 7 * time.Minute}
			setting.Apply(&cfg)
			if cfg.WatchAllStopMaxExpiry != 7*time.Minute {
				t.Fatalf("a refused value changed the Config to %s", cfg.WatchAllStopMaxExpiry)
			}
		})
	}
	t.Run("empty env is unset", func(t *testing.T) {
		t.Setenv(WatchAllStopMaxExpiryEnv, "")
		fs := flag.NewFlagSet("fishhawkd serve", flag.ContinueOnError)
		setting := RegisterWatchAllStopMaxExpiry(fs, os.Getenv)
		if err := fs.Parse(nil); err != nil {
			t.Fatal(err)
		}
		d, err := setting.Resolve()
		if err != nil || d != allstop.DefaultWatchMaxExpiry {
			t.Fatalf("empty env = %s, %v; want the default %s", d, err, allstop.DefaultWatchMaxExpiry)
		}
		var cfg Config
		setting.Apply(&cfg)
		if cfg.WatchAllStopMaxExpiry != allstop.DefaultWatchMaxExpiry {
			t.Fatalf("Config = %s; want %s", cfg.WatchAllStopMaxExpiry, allstop.DefaultWatchMaxExpiry)
		}
	})
}
