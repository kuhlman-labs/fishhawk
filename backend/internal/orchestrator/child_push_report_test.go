package orchestrator

import (
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
)

// Only the fixture container lives here. Use bundle.Line for the event
// envelope and inspect individual report keys without another wire type.
type childPRVectors struct {
	Run        uuid.UUID `json:"run_id"`
	Stage      uuid.UUID `json:"stage_id"`
	Body       string    `json:"body"`
	BodyBytes  int       `json:"body_bytes"`
	BodyHash   string    `json:"body_sha256"`
	BundleHash string    `json:"bundle_sha256"`
	Gzip       []byte    `json:"bundle_gzip"`
	Baseline   []byte    `json:"baseline_gzip"`
	Line       string    `json:"child_line"`
	Cut        string    `json:"cut_suffix"`
	Legacy     string    `json:"legacy_suffix"`
	Server     string    `json:"server_suffix"`
	Public     string    `json:"public_key_hex"`
	Signature  string    `json:"trace_signature"`
	Reports    map[string]struct{ JSON, Signature string }
}

func childPRFixture(t *testing.T) childPRVectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "child_pr_handoff.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw = regexp.MustCompile(`\{\{x:([0-9]+)\}\}`).ReplaceAllFunc(raw, func(m []byte) []byte {
		n, _ := strconv.Atoi(string(m[4 : len(m)-2]))
		return bytes.Repeat([]byte("x"), n)
	})
	var f childPRVectors
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f childPRVectors) verify(t *testing.T, b []byte, sig string) {
	t.Helper()
	pk, _ := hex.DecodeString(f.Public)
	s, _ := hex.DecodeString(sig)
	h := sha256.Sum256(b)
	if !ed25519.Verify(pk, h[:], s) {
		t.Fatal("signature mismatch")
	}
}

func TestChildPushReportMetadata(t *testing.T) {
	f := childPRFixture(t)
	for _, tc := range []struct {
		name, status, copy string
		count              int
		prior              string
	}{
		{"absent", "absent", "", 0, ""},
		{"withheld", "withheld", "", -1, ""},
		{"recorded", "recorded", "unavailable", len("## Notes\r\nCafé <&>  "), ""},
		{"truncated", "truncated", "matched", f.BodyBytes, ""},
		{"dropped_over_cap", "dropped_over_cap", "matched", f.BodyBytes, ""},
		{"omitted", "truncated", "unavailable", f.BodyBytes, ""},
		{"missing_comparison", "truncated", "unknown", f.BodyBytes, ""},
		{"checkpoint", "truncated", "matched", f.BodyBytes, ""},
		{"checkpoint_omitted", "truncated", "unavailable", f.BodyBytes, ""},
		{"aggressive_retry", "dropped_over_cap", "matched", f.BodyBytes, ""},
		{"resumed", "recorded", "unknown", 8192, "truncated"},
		{"resume_after_retry", "absent", "unknown", 0, "dropped_over_cap"},
		{"rearm", "recorded", "unknown", 8192, "truncated"},
		{"resume_after_rearm", "recorded", "unknown", 8192, "truncated"},
		{"legacy", "", "", -1, ""},
		{"legacy_retry", "", "", -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.Reports[tc.name]
			f.verify(t, []byte(r.JSON), r.Signature)
			var v map[string]json.RawMessage
			if err := json.Unmarshal([]byte(r.JSON), &v); err != nil {
				t.Fatal(err)
			}
			field := func(k string) string {
				var s string
				_ = json.Unmarshal(v[k], &s)
				return s
			}
			var count, prior *int
			_ = json.Unmarshal(v["pr_body_raw_bytes"], &count)
			_ = json.Unmarshal(v["pr_body_prior_bytes"], &prior)
			want := map[string]any{}
			if tc.status != "" {
				want["pr_body_status"] = tc.status
			}
			if tc.count >= 0 {
				want["pr_body_raw_bytes"] = tc.count
			}
			if tc.prior != "" {
				want["pr_body_prior_status"] = tc.prior
				want["pr_body_prior_bytes"] = f.BodyBytes
			}
			if tc.copy == "unavailable" {
				want["pr_body_trace_unavailable"] = true
			}
			got := ChildPRAuditMetadata(field("pr_body_status"), count, field("pr_body_prior_status"), prior, field("pr_body_copy"))
			if !reflect.DeepEqual(got, want) {
				t.Fatal("wrong audit status, byte count or public fields")
			}
			if field("pr_body_copy") != tc.copy || ValidChildPRCopy(tc.copy) != (tc.copy != "") {
				t.Fatal("wrong copy disposition")
			}
			if tc.copy == "matched" {
				if MatchChildPRBundle(f.Gzip, f.Run, f.Stage, field("pr_body_bundle_sha256"), field("pr_body_sha256")) != "verified" {
					t.Fatal("signed candidate did not verify")
				}
			} else if v["pr_body_bundle_sha256"] != nil || v["pr_body_sha256"] != nil || v["pr_body_trace_attempt"] != nil {
				t.Fatal("unconfirmed request carries comparison data")
			}
			if tc.status == "absent" || tc.status == "withheld" || tc.status == "dropped_over_cap" {
				if v["body"] != nil {
					t.Fatal("unexpected body on omission")
				}
			}
		})
	}
	negative, zero := -1, 0
	t.Run("invalid_current", func(t *testing.T) {
		got := ChildPRAuditMetadata("complete", &negative, "recorded", &zero, "verified")
		if !reflect.DeepEqual(got, map[string]any{"pr_body_prior_status": "recorded", "pr_body_prior_bytes": 0}) || ValidChildPRCopy("verified") {
			t.Fatal("invalid current fields admitted or valid prior fields lost")
		}
	})
	t.Run("invalid_prior", func(t *testing.T) {
		got := ChildPRAuditMetadata("absent", &zero, "cut", &negative, "unknown")
		if !reflect.DeepEqual(got, map[string]any{"pr_body_status": "absent", "pr_body_raw_bytes": 0}) {
			t.Fatal("invalid prior fields admitted or valid current fields lost")
		}
	})
	for name, suffix := range map[string]string{"current_cut": f.Cut, "legacy_cut": f.Legacy, "server_cut": f.Server} {
		t.Run(name, func(t *testing.T) {
			if s, cut := StripChildPRCut("text" + suffix + suffix); !cut || s != "text"+suffix {
				t.Fatal("terminal marker not removed exactly once")
			}
			if s, cut := StripChildPRCut("text" + suffix + " "); cut || s != "text"+suffix+" " {
				t.Fatal("nonterminal marker removed")
			}
		})
	}
}

func handoffHash(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func handoffGzip(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if _, err := io.WriteString(z, s); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestChildPRBundleMatch(t *testing.T) {
	f := childPRFixture(t)
	f.verify(t, f.Gzip, f.Signature)
	z, err := gzip.NewReader(bytes.NewReader(f.Gzip))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	_ = z.Close()
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	manifest, verify, gate, event := lines[0], lines[1], lines[2], lines[3]
	// Construct the trailer independently over the actual preceding bytes.
	// Negative arms get a new correct trailer and compressed identity.
	frame := func(events ...string) string {
		prefix := strings.Join(events, "\n") + "\n"
		return prefix + fmt.Sprintf(`{"seq":%d,"ts":"2026-11-27T12:00:00Z","kind":"trailer","data":{"event_count":%d,"content_hash":"%s"}}`+"\n", len(events)+1, len(events)-1, handoffHash([]byte(prefix)))
	}
	valid := frame(manifest, verify, gate, event)
	if valid != string(raw) || f.Line != event || handoffHash(f.Gzip) != f.BundleHash || handoffHash([]byte(f.Body)) != f.BodyHash || len(f.Body) != f.BodyBytes {
		t.Fatal("invalid shared framing or digest")
	}
	match := func(gz []byte, expected string) ChildPRRecovery {
		return MatchChildPRBundle(gz, f.Run, f.Stage, handoffHash(gz), expected)
	}
	t.Run("exact", func(t *testing.T) {
		if match(f.Gzip, f.BodyHash) != "verified" {
			t.Fatal("exact UTF-8 handoff refused")
		}
	})
	t.Run("original_frames", func(t *testing.T) {
		gz := handoffGzip(t, frame(manifest+" ", verify+"\r", gate, event))
		if match(gz, f.BodyHash) != "verified" {
			t.Fatal("original framed bytes not hashed")
		}
	})
	t.Run("compressed_cap", func(t *testing.T) {
		if childPRBundleDigest(f.Gzip, f.Run, f.Stage, len(f.Gzip)) != f.BodyHash || childPRBundleDigest(f.Gzip, f.Run, f.Stage, len(f.Gzip)-1) != "" {
			t.Fatal("compressed limit not exact")
		}
	})
	t.Run("replacement", func(t *testing.T) {
		gz := bytes.Clone(f.Gzip)
		gz[9] ^= 1 // OS byte only; identical decompressed stream.
		if match(gz, f.BodyHash) != "verified" || MatchChildPRBundle(gz, f.Run, f.Stage, f.BundleHash, f.BodyHash) != "unavailable" {
			t.Fatal("replacement incorrectly classified")
		}
	})
	for _, tc := range []struct {
		name        string
		run, stage  uuid.UUID
		outer, body string
	}{
		{"nil_run", uuid.Nil, f.Stage, f.BundleHash, f.BodyHash},
		{"nil_stage", f.Run, uuid.Nil, f.BundleHash, f.BodyHash},
		{"no_bundle", f.Run, f.Stage, "", f.BodyHash},
		{"no_digest", f.Run, f.Stage, f.BundleHash, ""},
		{"upper", f.Run, f.Stage, strings.ToUpper(f.BundleHash), f.BodyHash},
		{"short", f.Run, f.Stage, f.BundleHash, f.BodyHash[:63]},
		{"long", f.Run, f.Stage, f.BundleHash + "0", f.BodyHash},
		{"nonhex", f.Run, f.Stage, f.BundleHash, "z" + f.BodyHash[1:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if MatchChildPRBundle(f.Gzip, tc.run, tc.stage, tc.outer, tc.body) != "unknown" {
				t.Fatal("invalid expectations not unknown")
			}
		})
	}
	escaped, _ := json.Marshal(f.Body)
	for name, wrong := range map[string][]byte{"escaped": escaped, "normalized": []byte(strings.ReplaceAll(f.Body, "\r\n", "\n")), "prefix": []byte(f.Body[:8192]), "trimmed": []byte(strings.TrimSpace(f.Body))} {
		t.Run(name, func(t *testing.T) {
			if match(f.Gzip, handoffHash(wrong)) != "unavailable" {
				t.Fatal("nonexact body digest accepted")
			}
		})
	}
	t.Run("tail", func(t *testing.T) {
		gz := handoffGzip(t, frame(manifest, verify, gate, strings.Replace(event, "handoff-tail", "changed-tail", 1)))
		if match(gz, f.BodyHash) != "unavailable" {
			t.Fatal("same prefix authenticated a different tail")
		}
	})
	reject := func(t *testing.T, gz []byte, expected string) {
		t.Helper()
		if got := match(gz, expected); got != "unavailable" || ChildPRBundleDigest(gz, f.Run, f.Stage) != "" {
			t.Fatalf("invalid record exposed, recovery %s", got)
		}
	}
	t.Run("absent", func(t *testing.T) { reject(t, f.Baseline, f.BodyHash) })
	t.Run("short_gzip", func(t *testing.T) { reject(t, f.Gzip[:len(f.Gzip)-1], f.BodyHash) })
	t.Run("no_event_frame", func(t *testing.T) {
		gz := handoffGzip(t, frame(manifest))
		parsed, _ := bundle.ReadEvents(gz)
		if childPRFrames(gz, parsed) || match(gz, f.BodyHash) != "unavailable" || ChildPRBundleDigest(gz, f.Run, f.Stage) != "" {
			t.Fatal("empty event stream admitted")
		}
	})
	t.Run("gzip_header", func(t *testing.T) {
		parsed, _ := bundle.ReadEvents(f.Gzip)
		if childPRFrames([]byte("invalid"), parsed) {
			t.Fatal("bad gzip header admitted")
		}
	})
	for name, change := range map[string]string{
		"run":          strings.Replace(manifest, f.Run.String(), f.Stage.String(), 1),
		"stage":        strings.Replace(manifest, f.Stage.String(), f.Run.String(), 1),
		"schema":       strings.Replace(manifest, `"v1"`, `"v2"`, 1),
		"not_manifest": strings.Replace(manifest, `"manifest"`, `"other"`, 1),
		"agent":        strings.Replace(manifest, "claude-code", " ", 1),
		"generated":    strings.Replace(manifest, `"generated_at":"2026`, `"generated_at":"bad`, 1),
		"mode":         strings.Replace(manifest, `"push_to_shared_branch":true`, `"push_to_shared_branch":false`, 1),
		"opening":      strings.Replace(manifest, `"data":{`, `"data":{"push_and_open_pr":true,`, 1),
		"failed":       strings.Replace(manifest, `"data":{`, `"data":{"agent_failed":true,`, 1),
		"parked":       strings.Replace(manifest, `"data":{`, `"data":{"amendment_park_pending":true,`, 1),
		"fixup":        strings.Replace(manifest, `"data":{`, `"data":{"push_fixup":true,`, 1),
		"alias":        strings.Replace(manifest, `"data":{`, `"data":{"RUN_ID":"alias",`, 1),
	} {
		t.Run(name, func(t *testing.T) { reject(t, handoffGzip(t, frame(change, verify, gate, event)), f.BodyHash) })
	}
	withData := func(d string) string { return strings.SplitN(event, `"data":`, 2)[0] + `"data":` + d + "}" }
	for _, tc := range []struct{ name, data, decoded string }{
		{"non_string", `{"body":42}`, "42"},
		{"null", `{"body":null}`, ""},
		{"wrong_key", `{"Body":"text"}`, "text"},
		{"blank", `{"body":" \t"}`, " \t"},
		{"placeholder", "{\"body\":\"Opened by Fishhawk for run `example`\"}", "Opened by Fishhawk for run `example`"},
		{"extra_key", `{"body":"text","more":true}`, "text"},
		{"duplicate_field", `{"body":"draft","body":"text"}`, "text"},
		{"invalid_utf8", "{\"body\":\"a\xff\"}", "a�"},
		{"surrogate", `{"body":"a\ud800"}`, "a�"},
		{"data_shape", `["text"]`, "text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject(t, handoffGzip(t, frame(manifest, verify, gate, withData(tc.data))), handoffHash([]byte(tc.decoded)))
		})
	}
	elided := func(d string) string {
		return strings.Replace(strings.SplitN(gate, `"data":`, 2)[0], "gate_evidence", "event_elided", 1) + `"data":` + d + "}"
	}
	for name, broken := range map[string]string{
		"kind":             frame(manifest, verify, gate, strings.Replace(event, "child_pr_body", "other", 1)),
		"duplicate":        frame(manifest, verify, gate, event, strings.Replace(event, `"seq":4`, `"seq":5`, 1)),
		"second_manifest":  frame(manifest, verify, strings.Replace(gate, "gate_evidence", "manifest", 1), event),
		"early_trailer":    frame(manifest, verify, strings.Replace(gate, "gate_evidence", "trailer", 1), event),
		"elided":           frame(manifest, verify, elided(`{"elided_kind":"child_pr_body"}`), event),
		"bad_elision":      frame(manifest, verify, elided(`42`), event),
		"sequence":         frame(manifest, verify, gate, strings.Replace(event, `"seq":4`, `"seq":3`, 1)),
		"timestamp":        frame(manifest, verify, gate, strings.Replace(event, `"ts":"2026-11-27T12:00:00Z",`, "", 1)),
		"empty_kind":       frame(manifest, verify, strings.Replace(gate, "gate_evidence", "", 1), event),
		"duplicate_kind":   frame(manifest, verify, gate, strings.Replace(event, `"kind":`, `"kind":"draft","kind":`, 1)),
		"unknown_key":      frame(manifest, verify, gate, strings.Replace(event, `"kind":`, `"extra":1,"kind":`, 1)),
		"trailer_kind":     strings.Replace(valid, `"trailer"`, `"other"`, 1),
		"trailer_count":    strings.Replace(valid, `"event_count":3`, `"event_count":4`, 1),
		"trailer_fraction": strings.Replace(valid, `"event_count":3`, `"event_count":3.00000000000000001`, 1),
		"trailer_hash":     strings.Replace(valid, `"content_hash":"`, `"content_hash":"0`, 1),
		"trailer_extra":    strings.Replace(valid, `"event_count":`, `"other":1,"event_count":`, 1),
		"unterminated":     strings.TrimSuffix(valid, "\n"),
		"partial":          strings.Join(lines[:4], "\n") + "\n",
	} {
		t.Run(name, func(t *testing.T) { reject(t, handoffGzip(t, broken), f.BodyHash) })
	}
}

// Anchor the shared vector before any test can change the working directory.
var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(fmt.Sprintf("pkgSrcDir: os.Getwd: %v", err))
	}
	return dir
}
