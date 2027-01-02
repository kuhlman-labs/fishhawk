package docgen

import (
	"regexp"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/cli/internal/cmdinfo"
)

// bannedPrefixes mirrors scripts/check-site-voice's BANNED_TERMS (minus
// "trust", which is a human-review item there and here).
var bannedPrefixes = []string{
	"revolutionary", "game-changing", "next-generation", "industry-leading",
	"world-class", "ai-powered", "frictionless", "seamless", "effortless", "empower",
}

// TestCLIPageRendersEveryCommand asserts the CLI reference renders every
// cmdinfo command and every flag it declares UNDER THAT COMMAND — the render
// side of the cmdinfo binding.
//
// A whole-document search for "--flag" would be vacuous for the per-command
// claim: common flags (--backend-url, --output, -o) and aliases recur across
// commands, so omitting a flag from one command's block still finds it under
// another and passes. Each flag assertion is therefore scoped to its owning
// command's "Flags per command" section (cliFlagsSection), so an omission
// from one command reddens even when the same flag renders elsewhere.
func TestCLIPageRendersEveryCommand(t *testing.T) {
	md := RenderCLI()
	_, rest, found := strings.Cut(md, "### Overview\n")
	root, end, ok := strings.Cut(rest, "### Named commands\n")
	if !found || !ok || end == "" {
		t.Fatal("missing separate root overview")
	}
	for _, f := range cmdinfo.Root().Flags {
		if !strings.Contains(root, codeSpan("--"+f)) {
			t.Errorf("root missing flag %q", f)
		}
	}
	for _, term := range []string{cmdinfo.Root().Synopsis, "stderr", "exit 2", "stdout", "fishhawk help", "10s", "60s", "30s", "40s", "500", "200", "split work", "Never add", "unreported captain inbox", "every check", "read:audit", "fishhawk inbox", "the planner has questions", "raised_at", "open_blocks", "last_complete_at", "not checked by Fishhawk", "SIGINT", "SIGTERM", "SIGPIPE", "Root exit codes", "amendment_pending"} {
		if !strings.Contains(root, term) {
			t.Errorf("overview missing %q", term)
		}
	}
	if strings.Count(root, "fishhawk run watch") != 1 || strings.Contains(root, "fishhawk run start") {
		t.Error("keep exit guidance local to the root and run watch contrast")
	}
	for _, c := range cmdinfo.Commands() {
		if !strings.Contains(md, "fishhawk "+c.Key) {
			t.Errorf("CLI page missing command %q", c.Key)
		}
		section := cliFlagsSection(t, md, c.Key)
		for _, f := range c.Flags {
			if !strings.Contains(section, "--"+f) {
				t.Errorf("CLI page missing flag --%s under command %q's own section:\n%s", f, c.Key, section)
			}
		}
	}
}

// cliFlagsSection returns the body of the "#### `fishhawk <key>`" per-command
// flags block, from that header to the next "#### " header (or end). The
// trailing backtick in the header anchor keeps "run start" from matching a
// "run status" header. It fails loudly when a command has no section, so a
// dropped block cannot pass as a vacuously-empty search.
func cliFlagsSection(t *testing.T, md, key string) string {
	t.Helper()
	header := "#### `fishhawk " + key + "`"
	i := strings.Index(md, header)
	if i < 0 {
		t.Fatalf("CLI page missing per-command flags section for %q", key)
	}
	rest := md[i+len(header):]
	if j := strings.Index(rest, "\n#### "); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// TestVocabularySubstitutionsAreTabled asserts the substitution table is
// well-formed (every key is a §5 banned prefix), that applyVocabulary
// actually substitutes and reports what it fired, and that no banned
// prefix survives in any generated reference page.
func TestVocabularySubstitutionsAreTabled(t *testing.T) {
	// Table keys are all banned prefixes.
	bannedSet := map[string]bool{}
	for _, b := range bannedPrefixes {
		bannedSet[b] = true
	}
	for k := range VocabularySubstitutions {
		if !bannedSet[k] {
			t.Errorf("VocabularySubstitutions key %q is not a BRAND_FOUNDATIONS §5 banned prefix", k)
		}
	}

	// applyVocabulary substitutes and reports.
	out, fired := applyVocabulary("a seamless and empowering flow")
	if strings.Contains(strings.ToLower(out), "seamless") || strings.Contains(strings.ToLower(out), "empower") {
		t.Errorf("applyVocabulary left a banned term in %q", out)
	}
	if len(fired) == 0 {
		t.Errorf("applyVocabulary reported no substitutions on banned input")
	}

	// No banned prefix survives in any generated page.
	root := testRepoRoot(t)
	re := regexp.MustCompile(`(?i)\b(` + strings.Join(bannedPrefixes, "|") + `)`)
	for _, id := range PageIDs {
		gen, err := GeneratePageContent(root, id)
		if err != nil {
			t.Fatalf("%s: generate: %v", id, err)
		}
		if m := re.FindString(gen); m != "" {
			t.Errorf("%s: banned vocabulary %q survives in the generated region", id, m)
		}
	}
}
