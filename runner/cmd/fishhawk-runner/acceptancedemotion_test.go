package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/runner/internal/scenario"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

func TestDemoteOnTargetLoss(t *testing.T) {
	loss := &acceptanceTargetLoss{phase: "periodic", outcome: probeStale}
	ids := []string{"a", "b", "c", "d", "scenario:issue-7/crit-c"}
	const pass = `{"verdict":"passed","criteria":[{"id":"a","result":"passed"}]}`
	const withdrawn = `"result":"undecidable","undecidable_reason":"Runner-confirmed target loss (periodic, stale). Restore preview and revalidate."`
	t.Run("noLoss", func(t *testing.T) {
		const original = `{ "Criteria": [ {"RESULT":"passed", "id":"a"} ], "verdict": "passed" }`
		input := []byte(original)
		normalized, err := validateAcceptanceVerdict(input, ids, nil)
		if err != nil || !bytes.Equal(input, normalized) {
			t.Fatalf("noncanonical fixture changed: %s, %v", normalized, err)
		}
		got, count, err := demoteOnTargetLoss(normalized, ids, nil)
		if err != nil || count != 0 || string(got) != original {
			t.Fatalf("healthy verdict changed: %s count=%d err=%v", got, count, err)
		}
	})

	for _, tc := range []struct {
		name, input, want string
		count             int
	}{
		{"passedEnvelope", pass, `{"verdict":"passed","criteria":[{"id":"a",` + withdrawn + `}]}`, 1},
		{"mixed", `{"verdict":"failed","failure_mode":"assertion_fail","criteria":[
			{"id":"b","result":"failed","observed":"wrong"},
			{"id":"a","result":"passed","observed":"ok","steps_taken":"read","expected":"yes","expectation_basis":"plan","repro_handle":"ref"},
			{"id":"d","result":"undecidable","undecidable_reason":"still unknown"},
			{"id":"scenario:issue-7/crit-c","result":"passed","observed":"replay"},
			{"id":"c","result":"skipped"}],"notes":"retain","target_url":"http://preview","evidence_hashes":["h2","h1"]}`,
			`{"verdict":"failed","failure_mode":"assertion_fail","criteria":[
			{"id":"b","result":"failed","observed":"wrong"},
			{"id":"a",` + withdrawn + `,"observed":"ok","steps_taken":"read","expected":"yes","expectation_basis":"plan","repro_handle":"ref"},
			{"id":"d","result":"undecidable","undecidable_reason":"still unknown"},
			{"id":"scenario:issue-7/crit-c",` + withdrawn + `,"observed":"replay"},
			{"id":"c","result":"skipped"}],"notes":"retain","target_url":"http://preview","evidence_hashes":["h2","h1"]}`, 2},
		{"errorEnvelope", `{"verdict":"failed","failure_mode":"error","criteria":[{"id":"b","result":"failed","observed":"refused"},{"id":"a","result":"passed"}]}`,
			`{"verdict":"failed","failure_mode":"error","criteria":[{"id":"b","result":"failed","observed":"refused"},{"id":"a",` + withdrawn + `}]}`, 1},
		{"keyed", `{"verdict":"passed","criteria":{"b":{"result":"skipped"},"a":{"result":"passed"}},"evidence_hashes":{"x":"h"},"target_url":"preview"}`,
			`{"verdict":"passed","criteria":[{"id":"a",` + withdrawn + `},{"id":"b","result":"skipped"}],"evidence_hashes":["h"],"target_url":"http://preview"}`, 1},
		{"noPass", `{"verdict":"passed","criteria":[{"id":"a","result":"skipped"},{"id":"b","result":"undecidable","undecidable_reason":"agent"}]}`, "", 0},
		{"absent", `{"verdict":"passed"}`, "", 0},
		{"null", `{"verdict":"passed","criteria":null,"evidence_hashes":null}`, "", 0},
		{"empty", `{"verdict":"passed","criteria":[]}`, "", 0},
		{"optionalFields", `{"verdict":"passed","failure_mode":"","notes":"","target_url":"","evidence_hashes":[],"criteria":[
			{"id":"a","result":"skipped","observed":"","expected":"","steps_taken":"","expectation_basis":"","repro_handle":""},
			{"id":"b","result":"skipped","observed":null}]}`, "", 0},
		{"aliases/zero", `{"verdict":"failed","VERDICT":"passed","criteria":[{"id":"d","result":"passed","expected":"discard"}],
			"Criteria":[{"id":"a","result":"passed","RESULT":"skipped"}]}`,
			`{"verdict":"passed","criteria":[{"id":"a","result":"skipped"}]}`, 0},
		{"aliases/pass", `{"VERDICT":"passed","verdict":"failed","failure_mode":"error","FAILURE_MODE":"assertion_fail",
			"CRITERIA":[{"id":"c","result":"passed"}],"criteria":[
			{"id":"d","ID":"a","result":"passed","RESULT":"failed","observed":"old","OBSERVED":"actual"},
			{"ID":"d","id":"b","RESULT":"failed","result":"passed"}]}`,
			`{"verdict":"failed","failure_mode":"assertion_fail","criteria":[
			{"id":"a","result":"failed","observed":"actual"},{"id":"b",` + withdrawn + `}]}`, 1},
		{"aliases/duplicates", `{"verdict":"failed","verdict":"passed","criteria":[],"criteria":[
			{"id":"a","result":"passed","result":"skipped"},
			{"id":"b","result":"undecidable","undecidable_reason":"first","UNDECIDABLE_REASON":"last"}]}`,
			`{"verdict":"passed","criteria":[{"id":"a","result":"skipped"},{"id":"b","result":"undecidable","undecidable_reason":"last"}]}`, 0},
		{"nullAfterString", `{"verdict":"passed","VERDICT":null,"target_url":"http://preview","target_url":null,
			"criteria":[{"ID":"a","id":null,"result":"passed","RESULT":null,"OBSERVED":"seen","OBSERVED":null},
			{"id":"b","RESULT":"skipped","result":null,"EXPECTED":null,"expected":"value"}]}`,
			`{"verdict":"passed","target_url":"http://preview","criteria":[{"id":"a",` + withdrawn + `,"observed":"seen"},{"id":"b","result":"skipped","expected":"value"}]}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == "" {
				want = tc.input
			}
			remarshal := strings.HasPrefix(tc.name, "aliases/") || tc.name == "nullAfterString"
			input := tc.input
			if remarshal {
				input = strings.TrimSuffix(input, "}") + `,"notes":"` + strings.Repeat("x", 4096) + `"}`
			}
			normalized, err := validateAcceptanceVerdict([]byte(input), ids, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, count, err := demoteOnTargetLoss(normalized, ids, loss)
			if err != nil {
				t.Fatal(err)
			}
			if count != tc.count {
				t.Errorf("demoted %d, want %d", count, tc.count)
			}
			checkDemotedBody(t, got, want, remarshal)
			if remarshal {
				checkDemotionAfterUploadTransforms(t, got, want)
			}
		})
	}

	t.Run("reason", func(t *testing.T) {
		body, count, err := demoteOnTargetLoss([]byte(pass), ids, loss)
		if err != nil || count != 1 {
			t.Fatalf("expected one reasoned demotion, got %d: %v", count, err)
		}
		checkDemotedBody(t, body, `{"verdict":"passed","criteria":[{"id":"a",`+withdrawn+`}]}`, false)
	})
	t.Run("reasonFloor", testDemotionReasonFloor)
	t.Run("rewriteError", func(t *testing.T) {
		// The typed decoder cannot supply invalid raw JSON. Inject it at
		// the encoder to exercise failure after a pass has been counted.
		body := map[string]any{"verdict": "passed", "criteria": json.RawMessage("[")}
		got, count, err := encodeDemotedVerdict(body, 1, ids)
		if err == nil || !strings.Contains(err.Error(), "rewrite verdict for target loss") || got != nil || count != 0 {
			t.Fatalf("want rewrite error and no output, got %s count=%d err=%v", got, count, err)
		}
	})
	for _, tc := range []struct{ name, input, message string }{
		{"decodeError/envelope", `{"verdict":"passed","extra":true}`, `unknown field "extra"`},
		{"decodeError/syntax", `{"verdict":`, "decode verdict"},
		{"decodeError/trailing", pass + `{}`, "read verdict fields"},
		{"decodeError/row", `{"verdict":"passed","criteria":[{"id":"a","result":"passed","extra":1}]}`, `unknown field "extra"`},
		{"decodeError/unnormalized", `{"verdict":"passed","criteria":{"a":{"result":"passed"}}}`, "read normalized criteria array"},
		{"wrongServedID", pass, `id "a" is not in the served`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := ids
			if tc.name == "wrongServedID" {
				served = []string{"b"}
			}
			got, count, err := demoteOnTargetLoss([]byte(tc.input), served, loss)
			if err == nil || !strings.Contains(err.Error(), tc.message) || got != nil || count != 0 {
				t.Fatalf("want %q and no output, got %s count=%d err=%v", tc.message, got, count, err)
			}
		})
	}
}

// Read keys before decoding into maps, which would hide exact duplicates.
// Comparing to the literal object also catches aliases, omissions and nulls.
func checkDemotedBody(t *testing.T, body []byte, want string, transformed bool) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	var objects []map[string]bool
	for {
		token, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch token {
		case json.Delim('{'):
			objects = append(objects, map[string]bool{})
		case json.Delim('}'):
			objects = objects[:len(objects)-1]
		}
		if len(objects) > 0 {
			// Only an object member name is immediately followed by a colon.
			if key, ok := token.(string); ok && bytes.HasPrefix(bytes.TrimSpace(body[dec.InputOffset():]), []byte(":")) {
				keys := objects[len(objects)-1]
				if keys[key] {
					t.Fatalf("duplicate key %q", key)
				}
				keys[key] = true
			}
		}
	}
	var got, expected map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if transformed {
		delete(got, "notes")
		delete(got, "replay")
		delete(got, "transcript")
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("rewritten fields = %v, want %v", got, expected)
	}
}

func checkDemotionAfterUploadTransforms(t *testing.T, body []byte, want string) {
	t.Helper()
	withReplay, err := upload.InjectReplay(body, scenario.ReplaySet{Cap: 25, Seed: "run"})
	if err != nil {
		t.Fatal(err)
	}
	checkDemotedBody(t, withReplay, want, true)
	withRef, err := upload.InjectTranscript(withReplay, upload.AcceptanceTranscriptRef{ArtifactID: "artifact", ContentHash: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	checkDemotedBody(t, withRef, want, true)
	bounded, report, err := upload.BoundAcceptanceVerdict(withRef, 1500)
	if err != nil || !report.Bounded || !report.Fits {
		t.Fatalf("expected bounded re-marshal: %+v, %v", report, err)
	}
	checkDemotedBody(t, bounded, want, true)
}

func testDemotionReasonFloor(t *testing.T) {
	if upload.MinAcceptanceEvidenceFieldBytes != 128 {
		t.Fatalf("upload evidence floor changed to %d bytes, review target-loss reasons", upload.MinAcceptanceEvidenceFieldBytes)
	}
	long := strings.Repeat("界", 1200)
	edge := strings.Repeat("é", 64)
	ids := []string{"a", "scenario:issue-7/crit-c", "agent", "skip", "edge", "over"}
	results := []string{"undecidable", "undecidable", "undecidable", "skipped", "undecidable", "undecidable"}
	input := mustJSON(t, map[string]any{
		"verdict": "passed", "notes": long,
		"criteria": []map[string]string{
			{"id": ids[0], "result": "passed", "observed": long},
			{"id": ids[1], "result": "passed", "observed": long},
			{"id": ids[2], "result": "undecidable", "undecidable_reason": long},
			{"id": ids[3], "result": "skipped"},
			{"id": ids[4], "result": "undecidable", "undecidable_reason": edge},
			{"id": ids[5], "result": "undecidable", "undecidable_reason": edge + "z"},
		},
	})
	for _, tc := range []struct {
		phase   string
		outcome probeOutcome
		want    string
	}{
		{"periodic", probeStale, "Runner-confirmed target loss (periodic, stale). Restore preview and revalidate."},
		{"periodic", probeUnreachable, "Runner-confirmed target loss (periodic, unreachable). Restore preview and revalidate."},
		{"periodic", probeUnverifiable, "Runner-confirmed target loss (periodic, unverifiable). Restore preview and revalidate."},
		{"final", probeStale, "Runner-confirmed target loss (final, stale). Restore preview and revalidate."},
		{"final", probeUnreachable, "Runner-confirmed target loss (final, unreachable). Restore preview and revalidate."},
		{"final", probeUnverifiable, "Runner-confirmed target loss (final, unverifiable). Restore preview and revalidate."},
	} {
		t.Run(tc.phase+"-"+tc.outcome.String(), func(t *testing.T) {
			loss := &acceptanceTargetLoss{phase: tc.phase, outcome: tc.outcome}
			full, count, err := demoteOnTargetLoss(input, ids, loss)
			if err != nil || count != 2 {
				t.Fatalf("demoted %d, want 2: %v", count, err)
			}
			// Between this fixture's 256 and 128 byte steps, without dropping notes.
			wire, report, err := upload.BoundAcceptanceVerdict(full, 1650)
			if err != nil || !report.Bounded || !report.Fits || report.FieldCapBytes != 128 || report.NotesDropped {
				t.Fatalf("expected a fit at the 128-byte step: %+v err=%v", report, err)
			}
			for _, sample := range []struct {
				body    []byte
				bounded bool
			}{{full, false}, {wire, true}} {
				var v struct {
					Verdict  string
					Notes    string
					Criteria []map[string]string
				}
				if err := json.Unmarshal(sample.body, &v); err != nil || v.Verdict != "passed" || len(v.Criteria) != len(ids) {
					t.Fatalf("bad verdict %q, rows=%d err=%v", v.Verdict, len(v.Criteria), err)
				}
				for i, row := range v.Criteria {
					if row["id"] != ids[i] || row["result"] != results[i] {
						t.Errorf("bounded=%t row %d = %s/%s, want %s/%s", sample.bounded, i, row["id"], row["result"], ids[i], results[i])
					}
					reason, present := row["undecidable_reason"]
					switch i {
					case 0, 1:
						if len(reason) < 1 || len(reason) > 128 || !utf8.ValidString(reason) || reason != tc.want {
							t.Errorf("bounded=%t row %d generated reason (%d bytes) = %q, want %q", sample.bounded, i, len(reason), reason, tc.want)
						}
					case 3:
						if present {
							t.Error("skipped criterion acquired a reason")
						}
					case 4:
						if reason != edge {
							t.Errorf("128-byte reason changed: %q", reason)
						}
					}
				}
				for label, pair := range map[string][2]string{
					"notes":              {v.Notes, long},
					"observation":        {v.Criteria[0]["observed"], long},
					"replay observation": {v.Criteria[1]["observed"], long},
					"agent reason":       {v.Criteria[2]["undecidable_reason"], long},
					"129-byte reason":    {v.Criteria[5]["undecidable_reason"], edge + "z"},
				} {
					got, original := pair[0], pair[1]
					if !sample.bounded && got != original {
						t.Errorf("%s changed before bounding", label)
					}
					if sample.bounded && (len(got) > 128 || strings.TrimSpace(got) == "" || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) || !strings.Contains(got, "truncated")) {
						t.Errorf("invalid shortened %s (%d bytes): %.150q", label, len(got), got)
					}
				}
				if _, err := validateAcceptanceVerdict(sample.body, ids, nil); err != nil {
					t.Errorf("bounded=%t: %v", sample.bounded, err)
				}
			}
		})
	}
}

func TestAcceptanceTargetLossTrace(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 5, 123, time.UTC)
	loss := &acceptanceTargetLoss{time: when, phase: "final", outcome: probeUnreachable}
	t.Run("boundedIDs", func(t *testing.T) {
		id := strings.Repeat("界", 100)
		ev := composeAcceptanceTargetLoss(id, id, loss, 0)
		var data map[string]any
		if ev == nil || json.Unmarshal(ev.Payload, &data) != nil || data["run_id"] != id[:126] || data["stage_id"] != id[:126] {
			t.Fatalf("diagnostic IDs must fit 128 bytes on rune boundaries: %v", data)
		}
	})
	t.Run("noDetail", func(t *testing.T) {
		unexpected := &acceptanceTargetLoss{time: when, phase: strings.Repeat("probe-detail", 100), outcome: probeStale}
		ev := composeAcceptanceTargetLoss("run", "stage", unexpected, 1)
		if ev == nil || !bytes.Contains(ev.Payload, []byte(`"phase":"unknown"`)) || bytes.Contains(ev.Payload, []byte("probe-detail")) {
			t.Fatalf("unbounded phase in event: %v", ev)
		}
		body, _, err := demoteOnTargetLoss([]byte(`{"verdict":"passed","criteria":[{"id":"a","result":"passed"}]}`), nil, unexpected)
		if err != nil || !bytes.Contains(body, []byte("(unknown, stale)")) || bytes.Contains(body, []byte("probe-detail")) {
			t.Fatalf("unbounded phase in reason: %.200s, %v", body, err)
		}
	})
	wantEvent := func(t *testing.T, kind string, ts time.Time, raw json.RawMessage, count int) {
		t.Helper()
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"check": "acceptance_target_lost", "run_id": "run", "stage_id": "stage",
			"time": "2026-01-02T03:04:05.000000123Z", "phase": "final", "outcome": "unreachable", "demoted_count": float64(count),
		}
		if kind != "policy_event" || !ts.Equal(when) || len(raw) > 256 || !reflect.DeepEqual(data, want) {
			t.Errorf("want bounded non-violation policy_event at confirmation with %v, got %s at %v: %s", want, kind, ts, raw)
		}
	}

	pack := func(t *testing.T, variant string, events []agent.Event) []bundle.Line {
		t.Helper()
		in := bundle.PackInputs{RunID: "run", StageID: "stage", Agent: "claude-code", LogVariant: variant}
		data, _, err := bundle.PackBytes(in, events)
		if err != nil {
			t.Fatal(err)
		}
		_, lines, trailer, err := bundle.Open(bytes.NewReader(data))
		if err != nil || len(lines) != len(events) || trailer.EventCount != len(events) || len(trailer.ContentHash) != 64 {
			t.Fatalf("opened %d events, trailer=%+v err=%v", len(lines), trailer, err)
		}
		return lines
	}
	t.Run("healthy", func(t *testing.T) {
		var events []agent.Event
		if ev := composeAcceptanceTargetLoss("run", "stage", nil, 0); ev != nil {
			events = append(events, *ev)
		}
		if lines := pack(t, "raw", events); len(lines) != 0 {
			t.Fatalf("healthy pack contains spurious loss: %s", lines[0].Data)
		}
	})
	for _, count := range []int{0, 3} {
		t.Run(fmt.Sprintf("count%d", count), func(t *testing.T) {
			ev := composeAcceptanceTargetLoss("run", "stage", loss, count)
			if ev == nil {
				t.Fatal("missing loss event")
			}
			wantEvent(t, ev.Kind, ev.Timestamp, ev.Payload, count)
			folded := decodeEvidence(t, composeGateEvidence([]agent.Event{*ev}, 0))
			if len(folded.PolicyViolations) != 0 {
				t.Errorf("loss counted as a violation: %v", folded.PolicyViolations)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		notes  int
		elided bool
	}{
		{"retainedEvidence", 128, false},
		{"elidedEvidence", bundle.MaxLineBytes - 64, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Already redacted. Build directly at the pack boundary, independent
			// of the agent transports and their smaller capture limits.
			body := []byte(`{"verdict":"passed","criteria":[{"id":"a","result":"undecidable","undecidable_reason":"Runner-confirmed target loss (final, unreachable). Restore preview and revalidate."}],"notes":"` + strings.Repeat("x", tc.notes) + `"}`)
			evidence := composeAcceptanceEvidence(body)
			event := composeAcceptanceTargetLoss("run", "stage", loss, 1)
			if event == nil {
				t.Fatal("missing loss event")
			}
			line := mustJSON(t, bundle.Line{Seq: 2, Timestamp: evidence.Timestamp, Kind: "acceptance_evidence", Data: body})
			if (len(line) > bundle.MaxLineBytes) != tc.elided || len(line) > bundle.MaxLineBytes+512 {
				t.Fatalf("wrong fixture line size: %d", len(line))
			}
			digest := fmt.Sprintf("%x", sha256.Sum256(line))
			for _, variant := range []string{"raw", "redacted"} {
				t.Run(variant, func(t *testing.T) {
					lines := pack(t, variant, []agent.Event{evidence, *event})
					first, second := lines[0], lines[1]
					if first.Seq != 2 || !first.Timestamp.Equal(evidence.Timestamp) || second.Seq != 3 {
						t.Errorf("unexpected event coordinates: %d %v, %d", first.Seq, first.Timestamp, second.Seq)
					}
					wantEvent(t, second.Kind, second.Timestamp, second.Data, 1)
					if !tc.elided {
						if first.Kind != "acceptance_evidence" || !bytes.Equal(first.Data, body) {
							t.Errorf("small evidence changed: %s %s", first.Kind, first.Data)
						}
						return
					}
					var info bundle.ElidedEventData
					if err := json.Unmarshal(first.Data, &info); err != nil {
						t.Fatal(err)
					}
					if first.Kind != "event_elided" || info.ElidedKind != "acceptance_evidence" || info.Bound != "line" ||
						info.MaxLineBytes != bundle.MaxLineBytes || info.OriginalBytes != len(line) || info.SHA256 != digest {
						t.Errorf("bad elision: %s %s %s bytes=%d digest=%s", first.Kind, info.ElidedKind, info.Bound, info.OriginalBytes, info.SHA256)
					}
				})
			}
		})
	}
}
