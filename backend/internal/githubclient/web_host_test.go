package githubclient

import (
	"context"
	"errors"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

func TestWebHost(t *testing.T) {
	resolve := func(base string, err error) func(context.Context, string) (string, error) {
		return func(context.Context, string) (string, error) { return base, err }
	}
	inst := forge.FromGitHubInstallationID(42)
	cases := []struct {
		name    string
		client  Client
		scope   forge.CredentialScope
		want    string
		wantErr bool
	}{
		{name: "public default", scope: inst, want: "github.com"},
		{name: "zero scope reads the deployment default", want: "github.com"},
		{name: "enterprise server api path", client: Client{BaseURL: "https://GHES.acme.example/api/v3"}, scope: inst, want: "ghes.acme.example"},
		{name: "explicit port is kept", client: Client{BaseURL: "https://ghes.acme.example:8443/api/v3"}, scope: inst, want: "ghes.acme.example:8443"},
		{name: "default port is dropped", client: Client{BaseURL: "https://ghes.acme.example:443/api/v3"}, scope: inst, want: "ghes.acme.example"},
		{name: "residency api host", client: Client{BaseURL: "https://api.acme.ghe.com"}, scope: inst, want: "acme.ghe.com"},
		{name: "web base", client: Client{BaseURL: "http://stub.invalid", WebBaseURL: "https://github.com"}, scope: inst, want: "github.com"},
		{name: "installation base wins over the web base", client: Client{WebBaseURL: "https://github.com", ResolveBaseURL: resolve("https://acme.ghe.com", nil)}, scope: inst, want: "acme.ghe.com"},
		{name: "empty installation base keeps the default", client: Client{ResolveBaseURL: resolve("", nil)}, scope: inst, want: "github.com"},
		{name: "resolver error", client: Client{ResolveBaseURL: resolve("", errors.New("db down"))}, scope: inst, wantErr: true},
		{name: "another forge's scope", scope: forge.FromRef("gitlab:5"), wantErr: true},
		{name: "unusable base", client: Client{BaseURL: "nohost"}, scope: inst, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.client.WebHost(context.Background(), tc.scope)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("WebHost = %q, %v; want %q, error %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
