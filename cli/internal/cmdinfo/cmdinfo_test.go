package cmdinfo

import (
	"slices"
	"strings"
	"testing"
)

func TestCommandsWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range Commands() {
		if c.Key == "" {
			t.Errorf("command with empty key: %+v", c)
		}
		if seen[c.Key] {
			t.Errorf("duplicate command key %q", c.Key)
		}
		seen[c.Key] = true
		if c.Synopsis == "" {
			t.Errorf("command %q has empty synopsis", c.Key)
		}
		fseen := map[string]bool{}
		for _, f := range c.Flags {
			if f == "" || f[0] == '-' {
				t.Errorf("command %q flag %q must be a bare name (no leading dash)", c.Key, f)
			}
			if fseen[f] {
				t.Errorf("command %q lists flag %q twice", c.Key, f)
			}
			fseen[f] = true
		}
	}
}

// TestGroupsMatchCommandKeys asserts every group subcommand corresponds
// to a real command key, AND — the "vice versa" the doc comment claims but
// the forward direction alone did not enforce — that every grouped command
// key (one containing a space) is listed by exactly the group it names. A
// grouped command added to Commands() without a Groups() entry, or a Groups()
// subcommand with no command key, both redden.
func TestGroupsMatchCommandKeys(t *testing.T) {
	keys := map[string]bool{}
	for _, c := range Commands() {
		keys[c.Key] = true
	}
	grouped := map[string]bool{}
	for _, g := range Groups() {
		for _, sub := range g.Subcommands {
			key := g.Name + " " + sub
			if !keys[key] {
				t.Errorf("group %q lists subcommand %q with no matching command key %q", g.Name, sub, key)
			}
			grouped[key] = true
		}
	}
	// Reverse direction: every grouped command key is covered by a group.
	for _, c := range Commands() {
		if strings.Contains(c.Key, " ") && !grouped[c.Key] {
			t.Errorf("command %q is grouped (has a space) but no Group lists it", c.Key)
		}
	}
}

// TestTokenLoginListsBothLoginPaths pins the `token login` flag inventory:
// the device-flow flags AND the --oauth pair (E66.5 / #2393). The
// executable-surface test in package main binds this set to the live
// flag.FlagSet in both directions; this pin makes a dropped entry fail
// here, next to the table, with the missing name.
func TestTokenLoginListsBothLoginPaths(t *testing.T) {
	var flags []string
	for _, c := range Commands() {
		if c.Key == "token login" {
			flags = c.Flags
		}
	}
	if flags == nil {
		t.Fatal("no `token login` command")
	}
	have := map[string]bool{}
	for _, f := range flags {
		have[f] = true
	}
	for _, want := range []string{"provider", "client-id", "adr-ratify", "oauth", "oauth-client-id"} {
		if !have[want] {
			t.Errorf("token login omits flag %q (check cli/README.md, docs/configuration-ownership.md and regenerate the CLI reference)", want)
		}
	}
}

func TestInboxInventory(t *testing.T) {
	const sites = "check cli/README.md, docs/configuration-ownership.md and regenerate the CLI reference"
	want := map[string]Command{
		"inbox":         {Flags: []string{"backend-url", "token", "timeout", "repo", "state"}},
		"inbox answer":  {Args: "<ID> <choice>", Flags: []string{"backend-url", "token", "timeout", "repo", "text", "reason", "yes"}},
		"inbox dismiss": {Args: "<ID>", Flags: []string{"backend-url", "token", "timeout", "repo", "reason", "note", "yes"}},
	}
	for _, c := range Commands() {
		if w, ok := want[c.Key]; ok {
			if w.Args != c.Args || !slices.Equal(w.Flags, c.Flags) {
				t.Errorf("%s args=%q flags=%v, want %q %v (%s)", c.Key, c.Args, c.Flags, w.Args, w.Flags, sites)
			}
			delete(want, c.Key)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing inbox commands %v (%s)", want, sites)
	}
	for _, g := range Groups() {
		if g.Name == "inbox" && slices.Equal(g.Subcommands, []string{"answer", "dismiss"}) {
			return
		}
	}
	t.Errorf("missing inbox reply group (%s)", sites)
}

func TestRootInventory(t *testing.T) {
	root := Root()
	if root.Key != "" || root.Args != "" || root.Synopsis == "" || !slices.Equal(root.Flags, []string{"backend-url", "token", "timeout", "short", "json", "watch", "repo"}) {
		t.Fatalf("unexpected root command: %+v", root)
	}
	for _, cmd := range Commands() {
		if cmd.Key == root.Key {
			t.Error("root in named inventory")
		}
	}
}
