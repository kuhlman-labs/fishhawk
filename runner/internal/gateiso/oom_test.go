package gateiso

import (
	"errors"
	"reflect"
	"testing"
)

// TestOOMKilledInspectArgv (#5807): the inspect is endpoint-bound like every
// runtime call and refuses any name that is neither a gate container nor a
// gate service, so a flag or a foreign container cannot ride in.
func TestOOMKilledInspectArgv(t *testing.T) {
	docker := Runtime{Kind: KindDocker, SocketPath: "/var/run/docker.sock"}
	podman := Runtime{Kind: KindPodman, SocketPath: "/run/user/501/podman/podman.sock"}
	ok := []struct {
		name string
		rt   Runtime
		cn   string
		want []string
	}{
		{"docker gate", docker, "fishhawk-gate-0a1b2c3d4e5f",
			[]string{"docker", "--host", "unix:///var/run/docker.sock", "container", "inspect", "--format", "{{.State.OOMKilled}}", "fishhawk-gate-0a1b2c3d4e5f"}},
		{"podman gate", podman, "fishhawk-gate-0a1b2c3d4e5f",
			[]string{"podman", "--url", "unix:///run/user/501/podman/podman.sock", "container", "inspect", "--format", "{{.State.OOMKilled}}", "fishhawk-gate-0a1b2c3d4e5f"}},
		{"docker service", docker, "fishhawk-gate-svc-0a1b2c3d4e5f",
			[]string{"docker", "--host", "unix:///var/run/docker.sock", "container", "inspect", "--format", "{{.State.OOMKilled}}", "fishhawk-gate-svc-0a1b2c3d4e5f"}},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			got, err := OOMKilledInspectArgv(tc.rt, tc.cn)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv = %q, want %q", got, tc.want)
			}
		})
	}
	for _, name := range []string{"--format", "foo", "fishhawk-gate-XYZ", "", "fishhawk-gate-0a1b2c3d4e5f0", "fishhawk-gate-svc-XYZ"} {
		t.Run("refused "+name, func(t *testing.T) {
			got, err := OOMKilledInspectArgv(docker, name)
			if !errors.Is(err, ErrContainerSpec) || got != nil {
				t.Fatalf("OOMKilledInspectArgv(%q) = %q, %v; want nil, ErrContainerSpec", name, got, err)
			}
		})
	}
	t.Run("unbound socket refused", func(t *testing.T) {
		if got, err := OOMKilledInspectArgv(Runtime{Kind: KindDocker}, "fishhawk-gate-0a1b2c3d4e5f"); !errors.Is(err, ErrContainerSpec) || got != nil {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}

// TestParseOOMKilled (#5807, ADR-102 A2.3): the LAST non-empty trimmed line
// is the answer and must be exactly true or false; a leading CLI warning is
// tolerated, everything else is an error (not attested).
func TestParseOOMKilled(t *testing.T) {
	rows := []struct {
		in      string
		want    bool
		wantErr bool
	}{
		{"true\n", true, false},
		{"false", false, false},
		{"  true  \r\n\n", true, false},
		{"WARNING: x\ntrue\n", true, false},
		{"WARNING: x\nfalse\n", false, false},
		{"true\nWARNING: x", false, true},
		{"", false, true},
		{"\n\n", false, true},
		{"<no value>", false, true},
		{"TRUE", false, true},
		{"true false", false, true},
		{"maybe", false, true},
	}
	for _, r := range rows {
		got, err := ParseOOMKilled(r.in)
		if (err != nil) != r.wantErr || got != r.want {
			t.Errorf("ParseOOMKilled(%q) = %v, %v; want %v, err=%v", r.in, got, err, r.want, r.wantErr)
		}
	}
}
