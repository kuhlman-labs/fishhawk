package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestOverviewHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, uri string
		read      func(*Client, context.Context) (map[string]json.RawMessage, error)
	}{
		{"attention", "/v0/attention?limit=500", (*Client).Attention},
		{"work", "/v0/work?limit=200", (*Client).Work},
	} {
		for _, status := range []int{200, 401, 403, 503} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				c := inboxServer(t, inboxExchange{"GET", tc.uri, "", status, `{"items":[null,{}]}`})
				page, err := tc.read(c, t.Context())
				if status == 200 {
					if err != nil || string(page["items"]) != "[null,{}]" {
						t.Fatalf("page=%s err=%v", page, err)
					}
				} else if api, ok := errors.AsType[*APIError](err); !ok || api.StatusCode != status {
					t.Fatalf("expected typed %d, got %v", status, err)
				}
			})
		}
		t.Run(tc.name+"/invalid", func(t *testing.T) {
			c := inboxServer(t, inboxExchange{"GET", tc.uri, "", 200, "{"})
			if _, err := tc.read(c, t.Context()); err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
}
