package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

const captainRequestPath = "/v0/captain-requests"

// Keep the schema mirror private. The production MCP dependency boundary
// excludes the Desk and its campaign dependencies (ADR-064).
type captainRequestInput struct {
	Action     string `json:"action"`
	Repository string `json:"repository,omitempty" jsonschema:"explicit repository path, optional only for list"`
	ID         string `json:"id,omitempty" jsonschema:"read, await and withdraw require the request ID, e.g. D7 or A3"`
	Kind       string `json:"kind,omitempty" jsonschema:"decision or action, required on raise and optional on list"`
	Question   string `json:"question,omitempty"`
	Options    []struct {
		Label       string `json:"label"`
		Recommended bool   `json:"recommended,omitempty"`
	} `json:"options,omitempty"`
	Step    string `json:"step,omitempty"`
	Command string `json:"command,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Blocks  []struct {
		Kind string `json:"kind"`
		Ref  string `json:"ref"`
	} `json:"blocks,omitempty"`
	RetireWhen []struct {
		Predicate string `json:"predicate"`
		Ref       string `json:"ref,omitempty"`
		At        string `json:"at,omitempty"`
	} `json:"retire_when,omitempty"`
	Topic      string `json:"topic,omitempty"`
	Supersedes string `json:"supersedes,omitempty"`
	SeatLabel  string `json:"seat_label,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Note       string `json:"note,omitempty"`
	Wait       int    `json:"wait,omitempty" jsonschema:"await seconds, default 30, zero checks immediately, capped at 60"`
	State      string `json:"state,omitempty" jsonschema:"list open (default), closed, all or a terminal state"`
	RaisedBy   string `json:"raised_by,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
}

// args is the exact schema-checked object minus action. Re-encoding the
// reflection DTO would lose absent vs explicit zero, false and empty arrays.
type captainRequestCall struct {
	Action, Repository, ID string
	args                   map[string]any
}

func (c *apiClient) captainRequest(ctx context.Context, in captainRequestCall, budget responseBudget) (map[string]any, error) {
	query := url.Values{"repository": {in.Repository}}
	method, path, send := http.MethodGet, captainRequestPath+"/"+in.ID, c.do
	var body []byte
	switch in.Action {
	case "list":
		q := url.Values{}
		for k, v := range in.args {
			switch value := v.(type) {
			case float64: // limit is the only numeric filter
				q.Set(k, strconv.FormatFloat(value, 'f', 0, 64))
			case string:
				q.Set(k, value)
			}
		}
		return c.captainRequestList(ctx, q, budget)
	case "raise":
		method, path = http.MethodPost, captainRequestPath
		body, _ = json.Marshal(in.args)
	case "withdraw":
		method = http.MethodPost
		path += "/withdraw" + "?" + query.Encode()
		body, _ = json.Marshal(map[string]any{"reason": in.args["reason"], "note": in.args["note"]})
	case "read", "await":
		if in.Action == "await" {
			wait, ok := in.args["wait"].(float64)
			if !ok {
				wait = 30
			}
			query.Set("wait", strconv.Itoa(int(min(wait, 60))))
			if wait > 0 {
				send = c.doLong
			}
		}
		path += "?" + query.Encode()
	default:
		return nil, errCaptainInput
	}

	var wire captainObject
	if err := send(ctx, method, path, body, &wire); err != nil {
		return nil, err
	}
	out, err := captainRecord(wire)
	if err != nil {
		return nil, err
	}
	if in.Action == "await" {
		record, _ := out["request"].(map[string]any)
		switch record["state"] {
		case "open":
			out["await_status"] = "timeout"
		case "answered", "done", "declined", "withdrawn", "dismissed", "retired":
			out["await_status"] = "terminal"
		default:
			return nil, errCaptainResponse
		}
	}
	return out, boundCaptainRequest(out, budget, 0)
}

// Preserve int64 escalation sequences and exact key spelling (including
// null discriminators). Struct decoding would case-fold undeclared keys.
type captainObject map[string]any

func (o *captainObject) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return d.Decode((*map[string]any)(o))
}

func (c *apiClient) captainRequestList(ctx context.Context, q url.Values, budget responseBudget) (map[string]any, error) {
	get := func() (map[string]any, []int, error) {
		path := captainRequestPath
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		var wire captainObject
		if err := c.do(ctx, http.MethodGet, path, nil, &wire); err != nil {
			return nil, nil, err
		}
		return captainPage(wire)
	}
	page, positions, err := get()
	if err != nil {
		return nil, err
	}
	if len(positions) > 1 && !captainFits(page, budget) {
		// Only the server can issue the continuation for a smaller page.
		// No shared snapshot: replace even the metadata and skipped count.
		q.Set("limit", strconv.Itoa(captainPrefix(page, positions, budget)))
		page, _, err = get()
		if err != nil {
			return nil, err
		}
	}
	return page, boundCaptainRequest(page, budget, 0)
}
