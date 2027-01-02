package httpclient

import (
	"context"
	"encoding/json"
	"net/http"
)

// Attention and Work read the largest available pages. Keep rows independent
// so a damaged entry need not hide its neighbors.
func (c *Client) Attention(ctx context.Context) (map[string]json.RawMessage, error) {
	var page map[string]json.RawMessage
	err := c.do(ctx, http.MethodGet, "/v0/attention?limit=500", nil, &page)
	return page, err
}

// Work reads unfinished work and the last 24 hours of merges.
func (c *Client) Work(ctx context.Context) (map[string]json.RawMessage, error) {
	var page map[string]json.RawMessage
	err := c.do(ctx, http.MethodGet, "/v0/work?limit=200", nil, &page)
	return page, err
}
