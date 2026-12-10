package main

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestFeedback(t *testing.T) {
	const event = `{"id":"m1","model":"claude-sonnet-5-5","usage":{"input_tokens":1000,"output_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":10}}`
	for _, tt := range []struct{ name, age, messages, want string }{
		{"deduplicate", "5", event + "," + event, "estimated"},
		{"no telemetry", "null", "", "unavailable"},
		{"stale", "61", event, "stale"},
		{"unknown model", "0", strings.Replace(event, "claude-sonnet-5-5", "unknown", 1), "unavailable"},
		{"missing cache", "2", strings.Replace(event, `"cache_read_input_tokens":100,`, "", 1), "unavailable"},
		{"empty id", "2", strings.Replace(event, `"id":"m1"`, `"id":""`, 1), "unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := `{"elapsed_seconds":70,"limit_usd":1,"usage_age_seconds":` + tt.age + `,"messages":[` + tt.messages + `]}`
			var buf bytes.Buffer
			if err := run(strings.NewReader(input), &buf); err != nil {
				t.Fatal(err)
			}
			var f feedback
			if err := json.Unmarshal(buf.Bytes(), &f); err != nil {
				t.Fatal(err)
			}
			if f.Status != tt.want {
				t.Fatal(f)
			}
			if tt.want == "estimated" {
				if f.Estimated == nil || math.Abs(*f.Estimated-0.002145) > 1e-12 || f.Remaining == nil || *f.Remaining != 1-*f.Estimated {
					t.Fatal(f)
				}
			} else if f.Estimated != nil || f.Remaining != nil {
				t.Fatal(f)
			}
		})
	}
}

func TestInvalid(t *testing.T) {
	for _, input := range []string{"{", `{"elapsed_seconds":-1}`, `{"elapsed_seconds":2,"usage_age_seconds":3}`, `{"limit_usd":-1}`} {
		if err := run(strings.NewReader(input), new(bytes.Buffer)); err == nil {
			t.Fatal(input)
		}
	}
}
