package mcpserver

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watch_docs_test.go pins the two operator-facing descriptions of the
// officer-of-the-watch seat (ADR-151, E116.10 / #5719) to the code that
// enforces them, so neither can drift silently:
//
//   - backend/internal/mcpserver/README.md § "The watch seat's tools and their
//     refusals": one row per tool a watch token can try, its status for a
//     watch token and the refusal codes it gets;
//   - docs/OPERATING_MODEL.md § 1 (the "officer of the watch" role row) and
//     § 11 "The officer of the watch".
//
// A failure names the prose site to update. When a watch verb goes live (an
// E116 item flips a watchseat.Tools() entry), update the README row's status
// cell and the OPERATING_MODEL § 11 built-vs-pending table together.
//
// go test runs each test binary in its package's source directory, so the
// paths below are relative to backend/internal/mcpserver.

const (
	watchToolsReadme        = "README.md"
	watchToolsHeadingPrefix = "### The watch seat's tools"
	operatingModelPath      = "../../../docs/OPERATING_MODEL.md"
	operatingModelS1Heading = "## 1. Bridge-crew pattern"
	operatingModelS11       = "## 11. The officer of the watch"
	operatingModelHumanSub  = "### What stays human"
	operatingModelGrantSub  = "### The grant"
	watchStatusOffTable     = "off-table"
	watchRefusalAuditCat    = "watch_action_refused"
)

// watchToolsExtraRows are the tools the README table must carry besides every
// watchseat.Tools() entry: the watch's own D3 reads and the crew-message
// lane, which a watch session reaches for first.
var watchToolsExtraRows = []string{
	"fishhawk_get_watch_status",
	"fishhawk_await_watch_events",
	"fishhawk_send_crew_message",
	"fishhawk_read_crew_messages",
}

// watchToolsHeader is the README table's exact header.
var watchToolsHeader = []string{"Tool", "Route it dials", "Grant", "Status for a watch token", "Refusals"}

// operatingModelMayNotCodes are the refusal codes the § 1 May-not cell must
// name (approval condition C6 of the #5719 plan).
var operatingModelMayNotCodes = []string{
	"watch_route_forbidden",
	"watch_tool_forbidden",
	"watch_type_not_permitted",
	"watch_repository_mismatch",
}

var (
	backtickedToken = regexp.MustCompile("`([^`]+)`")
	snakeCaseCode   = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)+$`)
	// refusalWriterCode matches the code argument of a refusal-writer call:
	// the quoted literal that follows the http.Status* argument of
	// writeError, refuseWatch or writeWatchCrewRefusal. Only these call sites
	// serve a code, so an audit category, a config label or a JSON tag that
	// merely appears as a quoted literal does not count.
	refusalWriterCode = regexp.MustCompile(`\b(?:writeError|refuseWatch|writeWatchCrewRefusal)\((?:[^()"]|\([^()]*\))*?http\.Status[A-Za-z]+,\s*"([a-z][a-z0-9_]*)"`)
)

// watchDocsServedCodes returns every code a refusal writer serves in corpus
// (see refusalWriterCode).
func watchDocsServedCodes(corpus string) map[string]bool {
	codes := map[string]bool{}
	for _, m := range refusalWriterCode.FindAllStringSubmatch(corpus, -1) {
		codes[m[1]] = true
	}
	return codes
}

// watchRefusalCodes returns the refusal codes a doc cell names: every
// backticked snake_case token except a tool name (fishhawk_*), a watch grant
// name and the audit category watch_action_refused, none of which is a code a
// caller is refused with.
func watchRefusalCodes(cell string) []string {
	nonCodes := map[string]bool{watchRefusalAuditCat: true}
	for _, g := range watchseat.GrantNames() {
		nonCodes[g] = true
	}
	var codes []string
	for _, m := range backtickedToken.FindAllStringSubmatch(cell, -1) {
		tok := m[1]
		if !snakeCaseCode.MatchString(tok) || strings.HasPrefix(tok, "fishhawk_") || nonCodes[tok] {
			continue
		}
		codes = append(codes, tok)
	}
	return codes
}

// backtickedTools returns every backticked fishhawk_* token in text.
func backtickedTools(text string) []string {
	var tools []string
	for _, m := range backtickedToken.FindAllStringSubmatch(text, -1) {
		if strings.HasPrefix(m[1], "fishhawk_") {
			tools = append(tools, m[1])
		}
	}
	return tools
}

// firstBacktickedToken returns the first backticked token of cell, or "".
func firstBacktickedToken(cell string) string {
	if m := backtickedToken.FindStringSubmatch(cell); m != nil {
		return m[1]
	}
	return ""
}

// goSourceCorpus concatenates every non-test .go file in dirs.
func goSourceCorpus(t *testing.T, dirs ...string) string {
	t.Helper()
	var b strings.Builder
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("read %s: %v", filepath.Join(dir, name), err)
			}
			b.Write(src)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// hasQuotedLiteral reports whether corpus carries s as a Go string literal.
func hasQuotedLiteral(corpus, s string) bool {
	return strings.Contains(corpus, `"`+s+`"`)
}

// markdownSection returns the lines from the heading line that starts with
// prefix up to (not including) the next heading of the same or a higher
// level, skipping fenced code. ok is false when no such heading exists.
func markdownSection(md, prefix string) (string, bool) {
	lines := strings.Split(md, "\n")
	level := strings.IndexFunc(prefix, func(r rune) bool { return r != '#' })
	start := -1
	fenced := false
	for i, line := range lines {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if start < 0 {
			if strings.HasPrefix(line, prefix) {
				start = i
			}
			continue
		}
		if n := strings.IndexFunc(line, func(r rune) bool { return r != '#' }); n > 0 && n <= level && strings.HasPrefix(line[n:], " ") {
			return strings.Join(lines[start:i], "\n"), true
		}
	}
	if start < 0 {
		return "", false
	}
	return strings.Join(lines[start:], "\n"), true
}

// tableCells splits one markdown table line into its trimmed cells.
func tableCells(line string) []string {
	inner := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "|"), "|")
	cells := strings.Split(inner, "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

// TestWatchToolsReadme_EveryVerbHasRefusal pins the README's watch-seat tool
// table: every watchseat.Tools() entry and every watchToolsExtraRows tool has
// a row; every row names at least one refusal code, and every code it names is
// served by a refusal-writer call (writeError, refuseWatch or
// writeWatchCrewRefusal) in non-test Go of the server, this package or
// watchseat, so neither an invented code nor a non-code identifier (an audit
// category, a config label, a JSON tag) satisfies it; every fishhawk_* name in the table is a tool this
// package registers; and each row's status cell is pinned to
// watchseat.Tools(): `live` or `pending` exactly as the tool table says, or
// `off-table` for a tool the table does not list. A verb that goes live, or
// joins the tool table, without a doc update fails here.
//
// COUNTERFACTUALS (run by hand with -count=1, observed RED and restored, the
// #5719 slice-1 record): emptying the fishhawk_hold_dispatch Refusals cell →
// "names no refusal code"; renaming one code to watch_not_a_real_code →
// "names no code the server defines"; renaming one code to the audit category
// watch_seat_attached (a quoted literal, but no refusal writer serves it) →
// "names no code the server defines"; deleting the
// fishhawk_promote_merge_queue_entry row → "has no row"; renaming a tool to
// fishhawk_not_a_tool → "registers no such tool"; the hold_dispatch status
// `pending` → `live` → "status cell". Since #5845 fishhawk_get_watch_status is
// `live` on the tool table, so its status-cell vehicle is `live` →
// `off-table` → "status cell" (the #5845 slice-1 record).
func TestWatchToolsReadme_EveryVerbHasRefusal(t *testing.T) {
	raw, err := os.ReadFile(watchToolsReadme)
	if err != nil {
		t.Fatalf("read %s: %v", watchToolsReadme, err)
	}
	sec, ok := markdownSection(string(raw), watchToolsHeadingPrefix)
	if !ok {
		t.Fatalf("backend/internal/mcpserver/README.md has no %q section (ADR-151, #5719)", watchToolsHeadingPrefix)
	}
	var rows [][]string
	headerSeen := false
	for _, line := range strings.Split(sec, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			continue
		}
		cells := tableCells(line)
		if !headerSeen {
			if !slices.Equal(cells, watchToolsHeader) {
				t.Fatalf("README § %q: table header = %q, want %q", watchToolsHeadingPrefix, cells, watchToolsHeader)
			}
			headerSeen = true
			continue
		}
		if strings.HasPrefix(cells[0], "---") {
			continue
		}
		rows = append(rows, cells)
	}
	if len(rows) == 0 {
		t.Fatalf("README § %q has no table rows", watchToolsHeadingPrefix)
	}

	servedCodes := watchDocsServedCodes(goSourceCorpus(t, "../server", ".", "../watchseat"))
	toolCorpus := goSourceCorpus(t, ".")
	covered := map[string]bool{}
	for _, cells := range rows {
		if len(cells) != len(watchToolsHeader) {
			t.Errorf("README § %q: row %q has %d cells, want %d", watchToolsHeadingPrefix, cells, len(cells), len(watchToolsHeader))
			continue
		}
		rowTools := backtickedTools(cells[0])
		if len(rowTools) == 0 {
			t.Errorf("README § %q: row %q names no fishhawk_* tool in its Tool cell", watchToolsHeadingPrefix, cells[0])
			continue
		}
		for _, tool := range backtickedTools(strings.Join(cells, " | ")) {
			if !hasQuotedLiteral(toolCorpus, tool) {
				t.Errorf("README § %q names `%s`, but this package registers no such tool (no quoted literal in its non-test sources)", watchToolsHeadingPrefix, tool)
			}
		}
		codes := watchRefusalCodes(cells[4])
		if len(codes) == 0 {
			t.Errorf("README § %q: row %v names no refusal code in its Refusals cell; name the code each transport answers", watchToolsHeadingPrefix, rowTools)
		}
		for _, code := range codes {
			if !servedCodes[code] {
				t.Errorf("README § %q: row %v names `%s`, which names no code the server defines (no writeError, refuseWatch or writeWatchCrewRefusal call serves it in non-test Go of backend/internal/server, mcpserver or watchseat)", watchToolsHeadingPrefix, rowTools, code)
			}
		}
		status := firstBacktickedToken(cells[3])
		for _, tool := range rowTools {
			covered[tool] = true
			want := watchStatusOffTable
			if entry, onTable := watchseat.MatchTool(tool); onTable {
				want = string(entry.Status)
			}
			if status != want {
				t.Errorf("README § %q: `%s` status cell starts with %q, want `%s` (watchseat.Tools() is the source of truth; update the row and docs/OPERATING_MODEL.md § 11 together)", watchToolsHeadingPrefix, tool, status, want)
			}
		}
	}
	required := slices.Clone(watchToolsExtraRows)
	for _, tool := range watchseat.Tools() {
		required = append(required, tool.Name)
	}
	for _, tool := range required {
		if !covered[tool] {
			t.Errorf("README § %q has no row for `%s`; every watchseat.Tools() entry and the watch's own reads need one", watchToolsHeadingPrefix, tool)
		}
	}
}

// TestWatchRefusalCodes_ExcludesNonCodes pins the classifier the README and
// OPERATING_MODEL checks share: a grant name, the audit category
// watch_action_refused and a tool name are never counted as refusal codes,
// so a cell naming only those does not satisfy "names a refusal code".
// COUNTERFACTUAL: dropping the grant/audit exclusion turns this RED.
func TestWatchRefusalCodes_ExcludesNonCodes(t *testing.T) {
	cell := "403 `watch_grant_not_held` when `hold_dispatch` or `maintenance_window` is not granted; one `watch_action_refused` row; `fishhawk_dispatch_stage`; `off-table`; `write:messages`"
	if got, want := watchRefusalCodes(cell), []string{"watch_grant_not_held"}; !slices.Equal(got, want) {
		t.Fatalf("watchRefusalCodes(%q) = %q, want %q", cell, got, want)
	}
}

// TestOperatingModel_WatchRow pins docs/OPERATING_MODEL.md: § 1's role table
// carries an "officer of the watch" row with four non-empty cells whose
// May-not cell names the real refusal codes (and only codes a refusal writer
// serves), and § 11 "The officer of the watch" exists, its "The grant" table
// has a row whose first cell is each of the five ADR-151 D2 grants, and it
// keeps the restart and credentials in its "What stays human" list.
//
// COUNTERFACTUALS (run by hand with -count=1, observed RED and restored, the
// #5719 slice-1 record and its fix-up): deleting the § 1 officer-of-the-watch
// row; removing `watch_type_not_permitted` from its May-not cell; renaming a
// May-not code to watch_not_a_real_code; deleting the § 11 heading; deleting
// the `maintenance_window` row from § 11's "The grant" table (the grant names
// also appear elsewhere in § 11, so only the row check catches it); deleting
// the restart line from "What stays human".
func TestOperatingModel_WatchRow(t *testing.T) {
	raw, err := os.ReadFile(operatingModelPath)
	if err != nil {
		t.Fatalf("read %s: %v", operatingModelPath, err)
	}
	md := string(raw)

	s1, ok := markdownSection(md, operatingModelS1Heading)
	if !ok {
		t.Fatalf("docs/OPERATING_MODEL.md has no %q section", operatingModelS1Heading)
	}
	var row []string
	for _, line := range strings.Split(s1, "\n") {
		if cells := tableCells(line); strings.HasPrefix(strings.TrimSpace(line), "|") && cells[0] == "officer of the watch" {
			row = cells
			break
		}
	}
	if row == nil {
		t.Fatalf("docs/OPERATING_MODEL.md § 1: the role table has no row whose first cell is %q (ADR-151, #5719)", "officer of the watch")
	}
	if len(row) != 4 {
		t.Fatalf("docs/OPERATING_MODEL.md § 1: the officer-of-the-watch row has %d cells, want 4 (Role, Who, May, May not)", len(row))
	}
	for i, c := range row {
		if c == "" {
			t.Errorf("docs/OPERATING_MODEL.md § 1: the officer-of-the-watch row's cell %d is empty", i)
		}
	}
	mayNot := row[3]
	for _, code := range operatingModelMayNotCodes {
		if !strings.Contains(mayNot, "`"+code+"`") {
			t.Errorf("docs/OPERATING_MODEL.md § 1: the officer-of-the-watch May-not cell does not name `%s`", code)
		}
	}
	servedCodes := watchDocsServedCodes(goSourceCorpus(t, "../server", ".", "../watchseat"))
	for _, code := range watchRefusalCodes(mayNot) {
		if !servedCodes[code] {
			t.Errorf("docs/OPERATING_MODEL.md § 1: the officer-of-the-watch May-not cell names `%s`, which names no code the server defines", code)
		}
	}

	s11, ok := markdownSection(md, operatingModelS11)
	if !ok {
		t.Fatalf("docs/OPERATING_MODEL.md has no %q heading (ADR-151, #5719)", operatingModelS11)
	}
	grantSec, ok := markdownSection(s11, operatingModelGrantSub)
	if !ok {
		t.Fatalf("docs/OPERATING_MODEL.md § 11 has no %q subsection", operatingModelGrantSub)
	}
	grantRows := map[string]bool{}
	for _, line := range strings.Split(grantSec, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "|") {
			grantRows[tableCells(line)[0]] = true
		}
	}
	for _, g := range watchseat.GrantNames() {
		if !grantRows["`"+g+"`"] {
			t.Errorf("docs/OPERATING_MODEL.md § 11 %q has no table row whose first cell is `%s` (watchseat.GrantNames())", operatingModelGrantSub, g)
		}
	}
	human, ok := markdownSection(s11, operatingModelHumanSub)
	if !ok {
		t.Fatalf("docs/OPERATING_MODEL.md § 11 has no %q subsection", operatingModelHumanSub)
	}
	lower := strings.ToLower(human)
	for _, anchor := range []string{"the restart", "credentials"} {
		if !strings.Contains(lower, anchor) {
			t.Errorf("docs/OPERATING_MODEL.md § 11 %q no longer keeps %q human", operatingModelHumanSub, anchor)
		}
	}
}

// TestWatchDocsServedCodes_OnlyRefusalWriterArguments pins the served-code
// classifier: the code argument of each refusal writer counts, a multi-line
// call included, and a quoted literal anywhere else (an audit category, a
// config label, a JSON tag) does not.
// COUNTERFACTUAL: matching every quoted literal turns this RED.
func TestWatchDocsServedCodes_OnlyRefusalWriterArguments(t *testing.T) {
	corpus := "const auditWatchSeatAttached = \"watch_seat_attached\"\n" +
		"var label = \"watch_seat_repo\"\n" +
		"type x struct{ RunID string `json:\"run_id\"` }\n" +
		"s.writeError(w, r, http.StatusForbidden, \"real_forbidden\", \"a message\")\n" +
		"s.refuseWatch(w, r, id, &seat, http.StatusUnauthorized,\n\t\"real_unauthorized\", fmt.Sprintf(\"x %s\", y))\n" +
		"s.writeWatchCrewRefusal(w, r, &seat, http.StatusNotFound, \"real_not_found\", \"m\")\n"
	got := watchDocsServedCodes(corpus)
	want := map[string]bool{"real_forbidden": true, "real_unauthorized": true, "real_not_found": true}
	if len(got) != len(want) {
		t.Fatalf("watchDocsServedCodes = %v, want exactly %v", got, want)
	}
	for code := range want {
		if !got[code] {
			t.Fatalf("watchDocsServedCodes = %v, want it to carry %q", got, code)
		}
	}
}
