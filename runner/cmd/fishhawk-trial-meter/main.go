// Command fishhawk-trial-meter estimates cost from a fix-up trial's local
// Claude assistant-message usage snapshots. It has no control-plane access.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/kuhlman-labs/fishhawk/pricing"
)

type usage struct {
	Input         *int `json:"input_tokens"`
	Output        *int `json:"output_tokens"`
	Read          *int `json:"cache_read_input_tokens"`
	Write         *int `json:"cache_creation_input_tokens"`
	CacheCreation struct {
		Hour int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

type message struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	Usage usage  `json:"usage"`
}

type observation struct {
	Elapsed  int       `json:"elapsed_seconds"`
	Age      *int      `json:"usage_age_seconds"`
	Limit    *float64  `json:"limit_usd"`
	Messages []message `json:"messages"`
}

type feedback struct {
	Elapsed   int      `json:"elapsed_seconds"`
	Age       *int     `json:"usage_age_seconds"`
	Estimated *float64 `json:"estimated_usd"`
	Remaining *float64 `json:"estimated_remaining_usd"`
	Status    string   `json:"usage_status"`
}

func snapshot(o observation) (feedback, error) {
	f := feedback{Elapsed: o.Elapsed, Age: o.Age, Status: "unavailable"}
	if o.Elapsed < 0 || (o.Age != nil && (*o.Age < 0 || *o.Age > o.Elapsed)) || (o.Limit != nil && *o.Limit < 0) {
		return f, errors.New("invalid age, elapsed time or stage limit")
	}
	if o.Age == nil || len(o.Messages) == 0 {
		return f, nil
	}
	if *o.Age > 60 {
		f.Status = "stale"
		return f, nil
	}
	byID := make(map[string]float64)
	for _, m := range o.Messages {
		u := m.Usage
		if m.ID == "" || u.Input == nil || u.Output == nil || u.Read == nil || u.Write == nil ||
			*u.Input < 0 || *u.Output < 0 || *u.Read < 0 || *u.Write < 0 || u.CacheCreation.Hour != 0 {
			return f, nil
		}
		cost, ok := pricing.CostWithCache(m.Model, *u.Input, *u.Read, *u.Write, *u.Output)
		if !ok {
			return f, nil
		}
		// A stream may repeat a message ID across content blocks. Its latest
		// cumulative usage replaces the prior snapshot for the same request.
		byID[m.ID] = cost
	}
	var total float64
	// Preserve deterministic accumulation order even on repeated snapshots.
	for _, m := range o.Messages {
		total += byID[m.ID]
		delete(byID, m.ID)
	}
	f.Estimated = &total
	f.Status = "estimated"
	if o.Limit != nil {
		remaining := math.Max(0, *o.Limit-total)
		f.Remaining = &remaining
	}
	return f, nil
}

func run(in io.Reader, out io.Writer) error {
	var o observation
	if err := json.NewDecoder(in).Decode(&o); err != nil {
		return err
	}
	f, err := snapshot(o)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(f)
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
