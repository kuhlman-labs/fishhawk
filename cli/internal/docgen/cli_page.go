package docgen

import (
	"regexp"
	"strings"

	"github.com/kuhlman-labs/fishhawk/cli/internal/cmdinfo"
)

// VocabularySubstitutions maps a BRAND_FOUNDATIONS §5 banned prefix to a
// site-safe replacement, applied at render time to any canonical
// description so the generated pages pass scripts/check-site-voice. It
// lives in production code — reviewable and tested, never an ad-hoc
// rewrite — exactly like DeliberateExclusions. The canonical sources are
// currently voice-clean, so this fires on nothing today; the mechanism
// exists so a future banned term in a schema description cannot red-line
// the site-voice gate through the generated region.
var VocabularySubstitutions = map[string]string{
	"revolutionary":    "new",
	"game-changing":    "significant",
	"next-generation":  "new",
	"industry-leading": "strong",
	"world-class":      "strong",
	"ai-powered":       "agent-driven",
	"frictionless":     "low-friction",
	"seamless":         "smooth",
	"effortless":       "straightforward",
	"empower":          "let",
}

// vocabRE matches a word beginning with any banned prefix (leading
// word-boundary anchored, case-insensitive), mirroring check-site-voice.
var vocabRE = func() *regexp.Regexp {
	keys := make([]string, 0, len(VocabularySubstitutions))
	for k := range VocabularySubstitutions {
		keys = append(keys, regexp.QuoteMeta(k))
	}
	return regexp.MustCompile(`(?i)\b(` + strings.Join(keys, "|") + `)[a-z-]*`)
}()

// applyVocabulary substitutes any banned prefix in s and returns the
// substituted text plus the list of banned prefixes it replaced.
func applyVocabulary(s string) (string, []string) {
	var fired []string
	out := vocabRE.ReplaceAllStringFunc(s, func(m string) string {
		lower := strings.ToLower(m)
		for prefix, repl := range VocabularySubstitutions {
			if strings.HasPrefix(lower, prefix) {
				fired = append(fired, prefix)
				return repl
			}
		}
		return m
	})
	return out, fired
}

// RenderCLI renders the CLI reference from the cmdinfo inventory.
func RenderCLI() string {
	var b strings.Builder
	root := cmdinfo.Root()
	b.WriteString("### Overview\n\n" + root.Synopsis + "\n\n")
	var flags []string
	for _, f := range root.Flags {
		flags = append(flags, codeSpan("--"+f))
	}
	b.WriteString("Flags: " + strings.Join(flags, ", ") + "\n\n")
	b.WriteString(overviewReference)
	b.WriteString("\n### Named commands\n\n")
	b.WriteString("| Command | Arguments | Synopsis |\n")
	b.WriteString("|---|---|---|\n")
	for _, c := range cmdinfo.Commands() {
		syn, _ := applyVocabulary(c.Synopsis)
		// The argument summary carries angle-bracket placeholders
		// (<run-id>, <stage-id>) which CommonMark/Starlight parse as raw
		// inline HTML tags and drop from the rendered cell, so render it as
		// a code span to keep the brackets literal. An empty summary stays
		// the bare em-dash (a code-spanned "—" reads worse than the glyph).
		args := "—"
		if c.Args != "" {
			args = codeSpan(c.Args)
		}
		b.WriteString("| " + codeSpan("fishhawk "+c.Key) + " | " + args + " | " +
			proseCell(syn) + " |\n")
	}
	b.WriteString("\n### Flags per command\n\n")
	for _, c := range cmdinfo.Commands() {
		b.WriteString("#### `fishhawk " + c.Key + "`\n\n")
		if len(c.Flags) == 0 {
			b.WriteString("Flags: none.\n\n")
			continue
		}
		coded := make([]string, 0, len(c.Flags))
		for _, f := range c.Flags {
			coded = append(coded, codeSpan("--"+f))
		}
		b.WriteString("Flags: " + strings.Join(coded, ", ") + "\n\n")
	}
	return b.String()
}

func generateCLIPage() (string, error) {
	var b strings.Builder
	b.WriteString(genPreamble())
	b.WriteString("\n")
	b.WriteString(crossLinkBlock())
	b.WriteString("\n")
	b.WriteString("## Commands\n\n")
	b.WriteString("Every command below is rendered from the `cli/internal/cmdinfo` inventory, " +
		"which `TestCLIFlagsMatchExecutableSurface` binds to the live `flag.FlagSet` of each " +
		"command in both directions — so a flag cannot appear here that the binary does not " +
		"register, nor a registered flag be omitted. `fishhawk <command> --help` prints the " +
		"same flags with their defaults.\n\n")
	b.WriteString(RenderCLI())
	return b.String(), nil
}

const overviewReference = "Bare `fishhawk` used to print usage on stderr and exit 2. It now reads the\n" +
	"network and writes an overview to stdout, which may include sensitive titles.\n" +
	"Use `fishhawk help` or `fishhawk --help` for offline help. The overview never\n" +
	"prompts. It uses the usual token flag, environment, stored sign-in or anonymous\n" +
	"development access.\n" +
	"\n" +
	"Each check reads decisions and work concurrently. The root `--timeout` defaults\n" +
	"to 10s. Named commands using the common flags default to 60s. A stored sign-in\n" +
	"refresh can take a separate 30s first, for up to about 40s of network wait by\n" +
	"default. A positive `--timeout` changes only the concurrent reads.\n" +
	"\n" +
	"`fishhawk --repo acme/app` filters both lists and recent merges by exact,\n" +
	"case-sensitive repository name. Without it you see all visible repositories,\n" +
	"regardless of Git origin. The server limits each read globally to 500 attention\n" +
	"entries and 200 work entries. Filtering happens afterward. A cut, damaged row,\n" +
	"missing source or escalation that cannot be assigned under the filter can\n" +
	"leave a partial answer even for an empty repository.\n" +
	"\n" +
	"The first line counts decisions, including crew escalations, separately from\n" +
	"work **to check**. Only an exact repository and run ID match removes work from\n" +
	"that second group. For split work, a child decision and a parent waiting for a\n" +
	"person can describe the same wait. Never add those counts. Failed, quiet and\n" +
	"unknown work each have a count. Moving includes starting. Waiting and work\n" +
	"that has yet to start are separate. Shipped counts merges in the past 24 hours.\n" +
	"\n" +
	"Captain requests show the kind, repository, ID, wait from `raised_at` and any\n" +
	"positive `open_blocks` count. Read the full request with `fishhawk inbox`.\n" +
	"Clarifications show the quoted run title and “the planner has questions”.\n" +
	"Request text, questions, suggested answers and crew prose stay out of every\n" +
	"format. A damaged request gets a placeholder and contributes no confirmed need.\n" +
	"\n" +
	"A partial answer keeps readable rows, marks counts as known so far and gives\n" +
	"a remedy on stdout. Check `FISHHAWK_BACKEND_URL` or start `fishhawkd` if\n" +
	"unreachable. Retry a timeout with a longer `--timeout`. For a rejected sign-in,\n" +
	"use `fishhawk token login`. A cut or unavailable inbox can be checked with\n" +
	"`fishhawk inbox`. An unreported captain inbox keeps returning 3 on every check\n" +
	"until visibility changes. Use a captain sign-in with `read:audit` or ask an\n" +
	"administrator to enable the inbox.\n" +
	"\n" +
	"`fishhawk --short` prints one line, for example\n" +
	"`Nothing needs you. Seven pieces of work are moving. Checked 14:05.`\n" +
	"Text times use local HH:MM with the date on other days.\n" +
	"`fishhawk --json` prints one object per line. Choose one of these formats\n" +
	"or omit both for the full text.\n" +
	"\n" +
	"| JSON field | Meaning |\n" +
	"|---|---|\n" +
	"| `complete`, `summary` | Boolean result and the short line as a string. |\n" +
	"| `checked_at`, `last_complete_at` | RFC3339 observation time and last complete check in this process, or null before success. |\n" +
	"| `repo`, `next` | Repository filter and suggested read command, each a string or null. |\n" +
	"| `gaps` | Array of objects with `source`, `reason` and `remedy` strings, for example `captain_inbox` with `not_reported`. |\n" +
	"| `needs_you`, `to_check`, `not_moving` | Ordered arrays of known rows with labels, available identifiers and times. Empty arrays can accompany gaps. A request can have `\"label\":\"DECISION\"`, `\"repo\":\"acme/app\"`, `\"id\":\"D7\"`, RFC3339 `since`, a positive integer `open_blocks` and `\"pointer\":\"fishhawk inbox\"`. Crew ages use integer `age_seconds`. |\n" +
	"| Row `title` | External issue and run titles are not checked by Fishhawk. This string removes controls, format characters and line and paragraph separators. Text quotes it on one line and escapes quotes and backslashes. Titles never supply command arguments. |\n" +
	"| `moving`, `waiting` | Objects or null when unread. Moving has integer `total`, `starting` and a `steps` map of counts. Waiting counts `waiting` and `not_started`. |\n" +
	"| `shipped_24h` | Integer count or null when unread. |\n" +
	"\n" +
	"`fishhawk --watch` checks immediately and waits 30s after each result, including\n" +
	"partial answers. It appends blocks separated by a blank line, or one short or\n" +
	"JSON line per check. It resolves credentials each time and never replays old\n" +
	"rows. SIGINT or SIGTERM during reads or the wait returns the last emitted\n" +
	"status, initially 3. Normal signal handling applies during refresh and output.\n" +
	"Ctrl-C there usually gives shell status 130. A closed pipe can end with SIGPIPE.\n" +
	"\n" +
	"Root exit codes\n" +
	"\n" +
	"- `0` complete, even with decisions or stalled work\n" +
	"- `1` output failure\n" +
	"- `2` usage error\n" +
	"- `3` incomplete answer\n" +
	"\n" +
	"For `fishhawk run watch` only, `3` means `amendment_pending` and `4` means timeout.\n"
