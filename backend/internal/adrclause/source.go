package adrclause

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

// MetadataState distinguishes silence from lost or uncertain body evidence.
type MetadataState string

// Body classifications in order of increasing ambiguity after readable absence.
const (
	Unavailable     MetadataState = "unavailable"
	Legacy          MetadataState = "legacy"
	Strict          MetadataState = "strict"
	Noncanonical    MetadataState = "noncanonical"
	InvalidMetadata MetadataState = "malformed"
	Multiple        MetadataState = "multiple"
)

// MetadataEntry retains each structured body candidate, including duplicates.
type MetadataEntry struct {
	Span   Span
	Raw    string
	Class  MetadataState
	Fields map[string]MetadataField
}

// MetadataField keeps original order. Unknown allows additional, unreadable
// members. Uncertain also covers bounded ambiguity (e.g. repeated keys).
type MetadataField struct {
	Values                       []string
	Unknown, Uncertain, Conflict bool
}

var (
	filenameRE = regexp.MustCompile(`^([0-9]{3,})-[a-z0-9]+(-[a-z0-9]+)*\.md$`)
	bareToken  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#-]*$`)
	issuePath  = regexp.MustCompile(`^(/[^/\s?#]+)+/issues/[1-9][0-9]*$`)
)

func (r *Record) invalid(field, detail string) {
	r.Valid = false
	r.Source.State, r.Source.Detail = Malformed, detail
	r.Findings = append(r.Findings, Finding{RecordID: r.Index.ID, Field: field, Detail: detail,
		Markers: Markers{Incomplete: ReasonSet{{"invalid_source", r.Index.ID}: {}}}})
}

func (r *Record) readSource() []section {
	if r.Source.State != Available {
		r.Valid = false
		r.Findings = append(r.Findings, fileFinding(r.Index.ID, "source", r.Source))
		return nil
	}
	if !utf8.Valid(r.Source.Raw) {
		r.invalid("source", "invalid UTF-8")
		return nil
	}
	m := filenameRE.FindStringSubmatch(path.Base(r.Source.Path))
	if m == nil || "ADR-"+m[1] != r.Index.ID {
		r.invalid("path", "filename does not match "+r.Index.ID)
	}
	lines := bytes.SplitAfter(r.Source.Raw, []byte("\n"))
	line := func(i int) string { return string(bytes.TrimRight(lines[i], "\r\n")) }
	if line(0) != "---" {
		r.invalid("front", "missing opening delimiter")
		return nil
	}
	fields := map[string]string{}
	i := 1
	for ; i < len(lines) && line(i) != "---"; i++ {
		if strings.TrimSpace(line(i)) == "" {
			continue
		}
		key, value, ok := strings.Cut(line(i), ": ")
		if _, duplicate := fields[key]; duplicate || !ok || strings.TrimSpace(value) != value {
			r.invalid(key, "duplicate or malformed front matter: "+line(i))
			continue
		}
		fields[key] = value
	}
	if i == len(lines) {
		r.invalid("front", "missing closing delimiter")
		return nil
	}
	r.readFront(fields)
	// Known labels can disagree even when the body cannot be located.
	defer r.confirmStatus()
	if i+3 >= len(lines) || line(i+1) != "" || line(i+2) != "# "+r.Index.ID+": "+r.Index.Title {
		r.invalid("h1", "expected record H1 after front matter")
		return nil
	}
	if line(i+3) != "" || i+4 >= len(lines) || len(lines[i+4]) == 0 {
		r.invalid("separator", "expected blank line after H1")
		return nil
	}
	r.Region = r.Source.Raw
	for _, header := range lines[:i+4] {
		r.Region = r.Region[len(header):]
	}
	body := bytes.TrimRightFunc(r.Region, unicode.IsSpace)
	if len(body) == 0 {
		r.invalid("separator", "empty record body")
		return nil
	}
	normalized := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	r.RegionSHA256 = fmt.Sprintf("%x", sha256.Sum256(append(normalized, '\n')))
	return r.scanRegion(i+5, len(body))
}

func (r *Record) readFront(fields map[string]string) {
	for _, key := range []string{"id", "title", "status", "issue", "supersedes", "superseded_by", "applies_to"} {
		if _, ok := fields[key]; !ok {
			r.invalid(key, "missing required field "+key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		v := fields[key]
		if target := listField(&r.Front, key); target != nil {
			values, ok := parseList(key, []byte(v))
			if !ok {
				r.invalid(key, "invalid list "+v)
			}
			*target = values
			continue
		}
		if strings.HasPrefix(v, `"`) {
			if err := json.Unmarshal([]byte(v), &v); err != nil {
				r.invalid(key, err.Error())
				continue
			}
		} else if !bareToken.MatchString(v) {
			r.invalid(key, "invalid scalar "+v)
			continue
		}
		switch key {
		case "id":
			r.Front.ID = v
		case "title":
			r.Front.Title = v
			digits := strings.TrimLeft(strings.TrimPrefix(r.Index.ID, "ADR-"), "0")
			if (len(digits) > 3 || len(digits) == 3 && digits >= "119") && utf8.RuneCountInString(v) > decisionrecord.MaxRenderedTitleChars {
				r.invalid(key, "record title exceeds the ADR-119 limit")
			}
		case "status":
			r.Front.Status = decisionrecord.Status(v)
		case "date":
			if _, err := time.Parse(time.DateOnly, v); err != nil {
				r.invalid(key, err.Error())
			}
		case "issue":
			u, err := url.Parse(v)
			switch {
			case err != nil:
				r.invalid(key, "invalid source issue URL "+v)
			case u.Scheme != "https":
				r.invalid(key, "invalid source issue scheme "+v)
			case u.Hostname() == "":
				r.invalid(key, "invalid source issue host "+v)
			case u.User != nil:
				r.invalid(key, "invalid source issue user info "+v)
			case !issuePath.MatchString(strings.TrimPrefix(v, "https://"+u.Host)):
				r.invalid(key, "invalid source issue path "+v)
			default:
				r.Issue = v
			}
		default:
			r.invalid(key, "unknown field "+key)
		}
	}
	for _, p := range []struct{ key, got, want string }{
		{"id", r.Front.ID, r.Index.ID},
		{"title", r.Front.Title, r.Index.Title},
		{"status", string(r.Front.Status), string(r.Index.Status)},
	} {
		if p.got != p.want {
			r.invalid(p.key, fmt.Sprintf("front matter %q differs from index %q", p.got, p.want))
			r.Findings[len(r.Findings)-1].Conflict = ReasonSet{{"identity_mismatch", r.Index.ID}: {}}
		}
	}
	for _, key := range []string{"amends", "amended_by", "supersedes", "superseded_by", "applies_to"} {
		r.compare(key, *listField(&r.Front, key), *listField(&r.Index, key), "front vs index")
	}
}

func parseList(key string, raw []byte) ([]string, bool) {
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, false
	}
	var good []string
	for _, v := range values {
		valid := recordIDPattern.MatchString(v)
		if key == "applies_to" {
			valid = validateGlobs(key, []string{v}) == nil
		}
		if valid {
			good = append(good, v)
		}
	}
	return good, len(good) == len(values)
}

func listField(c *decisionrecord.Record, key string) *[]string {
	switch key {
	case "amends":
		return &c.Amends
	case "amended_by":
		return &c.AmendedBy
	case "supersedes":
		return &c.Supersedes
	case "superseded_by":
		return &c.SupersededBy
	case "applies_to":
		return &c.AppliesTo
	default:
		return nil
	}
}

func (r *Record) compare(field string, a, b []string, origin string) {
	if slices.Equal(a, b) {
		return
	}
	f := Finding{RecordID: r.Index.ID, Field: field, Detail: fmt.Sprintf("%s: %q vs %q", origin, a, b)}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	if slices.Equal(x, y) {
		f.Detail = "order drift: " + f.Detail
	} else {
		f.Conflict = ReasonSet{{"copy_mismatch", r.Index.ID}: {}}
	}
	r.Findings = append(r.Findings, f)
}

// Observation locates an explicit disposition or unsupported statement
// (StatusUnknown). Form keeps the original markup and joins soft wraps.
type Observation struct {
	Path        string
	HeadingPath []string
	Span        Span
	Form        string
	Disposition decisionrecord.Status
	Target      string
}

type decisionRegion struct {
	record                        *Record
	headings                      []string
	addendum, numbered, unscoped  bool
	pending                       []int
	direct, slot                  bool
	positive                      *bool
	choice, preference, paragraph bool
}

var (
	ticksRE         = regexp.MustCompile("\x60+")
	quoteRE         = regexp.MustCompile(`"[^"]*"|“[^”]*”|‘[^’]*’|(?:^|[ \t\n(])'[^']*'`)
	wordRE          = regexp.MustCompile(`[\pL\pM\pN_/-]+(?:[.'’][\pL\pM\pN_/-]+)*`)
	exampleRE       = regexp.MustCompile(`(?i)^(?:examples?[.:]|sample[.:]|for example,)`)
	explicitStart   = regexp.MustCompile(`(?i)^(?:accepted|approved|adopted|ratified|decided|recorded|adopt option|proposed|rejected|superseded|withdrawn|vetoed)\b`)
	boldLabelRE     = regexp.MustCompile(`(?i)\s\*\*` + outcomeLabel + `\*\*(?:\s|$)`)
	trailingLabelRE = regexp.MustCompile(`(?i), ` + outcomeLabel + `$`)
	newLabelRE      = regexp.MustCompile(`(?i)(?:^| )` + outcomeLabel + `: .`)
	preferenceRE    = regexp.MustCompile(`(?i)\bprefer .+ over\b`)
)

func words(text string) []string {
	return wordRE.FindAllString(strings.ToLower(text), -1)
}

// Multiword alerts use adjacent whole tokens. No token distance, subject,
// actor or negation can promote one of them to a disposition.
func marker(w []string, id string) bool {
	for i, t := range w {
		if strings.EqualFold(t, id) {
			return true
		}
		switch t {
		case "vote", "voting", "voted", "verdict", "ballot", "outcome", "ratification", "acceptance", "approval":
			return true
		case "this", "the", "our", "that":
			if i+1 < len(w) {
				switch w[i+1] {
				case "adr", "record", "decision", "choice", "proposal":
					return true
				}
			}
		}
	}
	return false
}

func reversal(w []string) bool {
	for i, t := range w {
		switch t {
		case "reject", "rejects", "rejected", "rejecting", "rejection", "veto", "vetoes", "vetoed", "vetoing",
			"withdraw", "withdraws", "withdrew", "withdrawn", "withdrawing", "withdrawal", "rescind", "rescinds", "rescinded",
			"revoke", "revokes", "revoked", "revocation", "reverse", "reverses", "reversed", "reversal", "retract", "retracts", "retracted",
			"overturn", "overturns", "overturned", "overruled", "voided", "annulled", "abandoned", "defeated", "declined", "superseded", "replaced":
			return true
		case "voted":
			if i+1 < len(w) && (w[i+1] == "down" || w[i+1] == "against") {
				return true
			}
		case "not", "never":
			if i+1 < len(w) {
				switch w[i+1] {
				case "accepted", "adopted", "approved", "ratified":
					return true
				}
			}
		case "no":
			if i+2 < len(w) && w[i+1] == "longer" {
				switch w[i+2] {
				case "valid", "accepted", "approved", "ratified":
					return true
				case "in":
					if i+3 < len(w) && w[i+3] == "force" {
						return true
					}
				}
			}
		}
	}
	return false
}

func qualified(w []string) bool {
	for i, t := range w {
		switch t {
		case "if", "unless", "whether", "provided", "assuming", "pending", "conditionally", "hypothetically", "provisionally", "reportedly", "possibly", "but", "except":
			return true
		case "subject", "contingent", "only":
			if i+1 < len(w) && (t == "subject" && w[i+1] == "to" || t == "contingent" && w[i+1] == "on" || t == "only" && w[i+1] == "when") {
				return true
			}
		case "not":
			if i+2 < len(w) && w[i+1] == "yet" && (w[i+2] == "accepted" || w[i+2] == "approved") {
				return true
			}
		}
	}
	return false
}

const (
	day       = `[0-9]{4}-[0-9]{2}-[0-9]{2}`
	past      = `(?:accepted|approved(?: as drafted)?|ratified|decided|adopted)`
	designEnd = `(?:$|:| — )`
)

var (
	datedCommaRE   = regexp.MustCompile(`^(?:` + past + `|recorded|proposed)(?: (?:\(date not stated\)|` + day + `|\(` + day + `(?:, [^()]+)?\))(?: \([^()]+\))?)?,`)
	recordedStart  = regexp.MustCompile(`^recorded ` + day + `(?:$|[ ,:])`)
	pastRE         = regexp.MustCompile(`^` + past + `(?: (?:(` + day + `)|\((` + day + `)(?:, [^()]+)?\)|\(date not stated\)))?(?: by .+)?` + designEnd)
	datedNoteRE    = regexp.MustCompile(`^` + past + ` (?:\((` + day + `)\)|(` + day + `))(?: \([^()]+\)|, ratified .+)` + designEnd)
	recordedRE     = regexp.MustCompile(`^recorded (` + day + `)(?: after .+)?` + designEnd)
	adoptRE        = regexp.MustCompile(`^adopt option [a-z0-9]+(?: \([^()]+\))?(?:,? with .+)?` + designEnd)
	pathRE         = regexp.MustCompile(`^accepted for [a-z0-9._-]+(?:/[a-z0-9._-]+)*` + designEnd)
	rejectionRE    = regexp.MustCompile(`^rejected(?: (?:on )?(` + day + `))?$`)
	reasonRE       = regexp.MustCompile(`^rejected(?:: | [—–-] | because )\S`)
	supersededRE   = regexp.MustCompile(`^superseded(?: by (adr-[0-9]{3,}))?(?:$| \([^)]+\)(?:$|:))`)
	optionCommaRE  = regexp.MustCompile(`^adopt option [a-z0-9]+(?: \([^()]+\))?,`)
	leadingAlertRE = regexp.MustCompile(`^(?:(?:rejected|vetoed|withdrawn|rescinded|revoked|reversed|superseded|overturned|retracted)(?:$|[ ,:(—])|deferred$|withdrawal$)`)
)

func datedForm(re *regexp.Regexp, text string) bool {
	m := re.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	for _, date := range m[1:] {
		if date != "" {
			_, err := time.Parse(time.DateOnly, date)
			return err == nil
		}
	}
	return true
}

type disposition struct {
	status decisionrecord.Status
	target string
}

func explicit(text, id string, reason, allowA bool) disposition {
	var v disposition
	passive := text
	head, tail, _ := strings.Cut(text, " ")
	if strings.HasPrefix(text, "this adr ") {
		tail = strings.TrimPrefix(text, "this adr ")
	} else if !strings.EqualFold(head, id) {
		tail = ""
	}
	if verb, rest, ok := strings.Cut(tail, " "); ok && (verb == "is" || verb == "was") {
		passive = rest
	}
	switch {
	case text == "proposed":
		v.status = decisionrecord.StatusProposed
	case datedForm(rejectionRE, text) || reason && reasonRE.MatchString(text):
		v.status = decisionrecord.StatusRejected
	case passive == "superseded" || strings.HasPrefix(passive, "superseded "):
		m := supersededRE.FindStringSubmatch(passive)
		if m != nil && !strings.EqualFold(m[1], id) {
			v.status, v.target = decisionrecord.StatusSuperseded, strings.ToUpper(m[1])
		} else {
			v.status = decisionrecord.StatusUnknown
		}
	case allowA && (datedForm(pastRE, text) || datedForm(datedNoteRE, text) || datedForm(recordedRE, text) || adoptRE.MatchString(text) || pathRE.MatchString(text)):
		v.status = decisionrecord.StatusAccepted
	}
	return v
}

// An option must be locally identifiable by its shape. Ambiguous candidates
// are held before the more general rejection-with-reason rule is tried.
var (
	listedOptionRE = regexp.MustCompile(`(?i)^\*\*rejected(?: \([a-z0-9]+\):|: option [a-z0-9]+)\*\*(?: |$)`)
	pairRE         = regexp.MustCompile(`(?i)^an? ([*\w-]+(?: [*\w-]+)*) \([^()]+\),? and (an?|no) ([*\w-]+(?: [*\w-]+)*) \([^()]+\)$`)
	singleRE       = regexp.MustCompile(`^an? [\w-]+ [\w-]+$`)
	artifactRE     = regexp.MustCompile(`^reusing the \x01(?: [\w-]+){0,2}$`)
	dashRE         = regexp.MustCompile(`^rejected [—–-] \S`)
)

func (d *decisionRegion) alternative(raw, text, detail string, listed, slot bool) (candidate, isolated bool) {
	if listedOptionRE.MatchString(raw) {
		return true, listed && !slot
	}
	// Generic discussion and rationale sections do not name a local choice.
	local := !d.direct && *d.positive && !slot && !d.unscoped
	if detail != "" && dashRE.MatchString(text) {
		return true, local && d.preference && listed && len(words(detail)) >= 2 && !reasonNameRE.MatchString(detail)
	}
	rest, ok := strings.CutPrefix(text, "rejected: ")
	if !ok {
		return false, false
	}
	if strings.HasPrefix(rest, "reusing ") {
		return true, local && artifactRE.MatchString(rest) && strings.Contains(raw, "`") && !reversal(words(rest))
	}
	if !d.direct && !d.slot && singleRE.MatchString(rest) {
		return true, local && d.preference && !reasonNameRE.MatchString(rest)
	}
	if strings.HasPrefix(rest, "option ") || strings.Contains(rest, "(") && strings.Contains(rest, " and ") {
		// Keep emphasis on both names for an explicitly stated preference.
		marked := strings.ReplaceAll(strings.ToLower(raw), "**rejected:**", "rejected:")
		marked = strings.TrimPrefix(marked, "rejected: ")
		m := pairRE.FindStringSubmatch(marked)
		if m == nil || !local {
			return true, false
		}
		bold := func(s string) bool { return strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**") }
		if strings.Contains(m[1]+m[3], "*") {
			return true, d.preference && bold(m[1]) && bold(m[3])
		}
		named := m[2] == "no" || strings.Contains(m[1], " ") && strings.Contains(m[3], " ")
		return true, named && !reasonNameRE.MatchString(m[1]) && !reasonNameRE.MatchString(m[3])
	}
	return false, false
}

// Keep byte offsets stable while masking punctuation. Distinct opaque
// sentinels prevent words on opposite sides from forming a new token.
func masked(text string) string {
	b := []byte(text)
	// Index the next run of each width once. Unmatched runs stay literal,
	// and shorter or longer backticks inside a pair are part of its code.
	runs := ticksRE.FindAllStringIndex(text, -1)
	next := make(map[int]int)
	for i := len(runs) - 1; i >= 0; i-- {
		run := runs[i]
		width := run[1] - run[0]
		run[1], next[width] = next[width], run[1]
	}
	for _, run := range runs {
		if run[1] != 0 && b[run[0]] == '`' {
			hide(b[run[0]:run[1]], 1)
		}
	}
	for _, m := range quoteRE.FindAllIndex(b, -1) {
		span := b[m[0]:m[1]]
		if span[0] == ' ' || span[0] == '\n' || span[0] == '\t' || span[0] == '(' {
			span = span[1:]
		}
		hide(span, 2)
	}
	return string(b)
}

func hide(span []byte, kind byte) {
	for i := range span {
		span[i] = ' '
	}
	span[0] = kind
}

func stripLabels(s string) (string, bool) {
	rest := s
	for {
		label := labelRE.FindString(rest)
		if label == "" {
			return rest, rest != s
		}
		rest = rest[len(label):]
	}
}

type statement struct {
	raw, text, detail             string
	span                          Span
	labelled, question, boldLabel bool
}

// Partition once at top-level hard ends. An initial styled subject stays
// attached even when its label ends in a period.
func statements(text string, line int) []statement {
	clean := masked(text)
	// Only paired emphasis can expose an otherwise hidden disposition.
	if strings.Count(clean, "**")%2 != 0 {
		i := strings.LastIndex(clean, "**")
		clean = clean[:i] + "~~" + clean[i+2:]
	}
	var result []statement
	for len(clean) > 0 {
		rest, labelled := stripLabels(clean)
		start := len(clean) - len(rest)
		detail := ""
		if m := detailRE.FindStringSubmatch(rest); m != nil && !explicitStart.MatchString(m[1]) && !leadingAlertRE.MatchString(strings.ToLower(m[1])) && !strings.ContainsAny(m[1], ".;()!?") && !reversal(words(m[1])) {
			detail = m[1]
			start += len(m[0])
		}
		if label := exampleRE.FindString(rest); label != "" {
			start += len(label)
		}
		end, next := len(clean), len(clean)
		depth := 0
		question := false
		for i := start; i < len(clean); i++ {
			switch clean[i] {
			case '(':
				depth++
			case ')':
				if depth > 0 {
					depth--
				}
			case '.', '!', ';', '?':
				if depth != 0 {
					continue
				}
				j := i + 1
				if strings.HasPrefix(clean[j:], "**") {
					j += 2
				}
				if j < len(clean) && clean[j] != ' ' && clean[j] != '\t' && clean[j] != '\n' {
					continue
				}
				end, next, question = i, j, clean[i] == '?'
			}
			if next != len(clean) || end != len(clean) {
				break
			}
		}
		form := text[:next]
		statementEnd := line + strings.Count(form, "\n")
		payload := clean[min(start, end):end]
		boldLabel := boldLabelRE.MatchString(payload)
		payload = strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(payload, "**", "")), " "))
		result = append(result, statement{raw: strings.TrimSpace(strings.ReplaceAll(form, "\n", " ")), text: payload, detail: detail, span: Span{line, statementEnd}, labelled: labelled, question: question, boldLabel: boldLabel})
		for next < len(clean) && (clean[next] == ' ' || clean[next] == '\t' || clean[next] == '\n') {
			next++
		}
		line = statementEnd + strings.Count(text[len(form):next], "\n")
		clean, text = clean[next:], text[next:]
	}
	return result
}

func (s statement) example() bool {
	rest, _ := stripLabels(s.raw)
	return exampleRE.MatchString(strings.TrimPrefix(rest, "**")) || exampleRE.MatchString(s.detail+".") || exampleRE.MatchString(s.text)
}

// Preserve the outer delimiters of each note for the anchored vote forms.
// A comma between notes must remain outside both, even with nested text.
func flattenNotes(text string) string {
	if strings.Count(text, "(") < 2 {
		return text
	}
	depth := 0
	return strings.Map(func(c rune) rune {
		switch c {
		case '(':
			depth++
			if depth > 1 {
				return '['
			}
		case ')':
			depth = max(0, depth-1)
			if depth > 0 {
				return ']'
			}
		}
		return c
	}, text)
}

func (d *decisionRegion) classify(s statement, u voteUnit, slot bool) disposition {
	text := s.text
	hold := disposition{status: decisionrecord.StatusUnknown}
	none := disposition{}
	if s.example() {
		return none
	}
	if u.paired && !u.labelled {
		if d.choice && !slot && u.complete && d.addendum {
			return none
		}
		return hold
	}
	if strings.Trim(text, " \x01\x02") == "" && s.detail == "" {
		return none
	}
	w := words(text)
	id := d.record.Index.ID
	detailWords := words(s.detail)
	current := marker(w, id) || marker(detailWords, id)
	if candidate, ok := d.alternative(strings.TrimSuffix(s.raw, "."), text, s.detail, u.listed, slot); candidate {
		if s.question || qualified(w) || qualified(detailWords) {
			return hold
		}
		// The option label itself contains "Rejected". Check the
		// description separately so a reference alone is harmless.
		if ok && (!current || listedOptionRE.MatchString(s.raw) && !reversal(w[1:])) {
			return none
		}
		return hold
	}
	if s.detail != "" {
		if slot || leadingAlertRE.MatchString(text) && text != "deferred" && text != "withdrawal" || (current || d.paragraph) && reversal(w) {
			return hold
		}
		return none
	}
	text = flattenNotes(text)
	v := explicit(text, id, d.direct || slot, !u.listed || s.labelled || u.labelled)
	apparent := explicitStart.MatchString(text) && !strings.HasPrefix(text, "recorded")
	if v.status != "" || apparent || recordedStart.MatchString(text) {
		if s.question || s.boldLabel || qualified(w) || newLabelRE.MatchString(text) || trailingLabelRE.MatchString(text) {
			return hold
		}
		if v.status != "" {
			return v
		}
		if optionCommaRE.MatchString(text) || datedCommaRE.MatchString(text) {
			return hold
		}
	}
	if slot || leadingAlertRE.MatchString(text) || (current || d.paragraph) && reversal(w) {
		return hold
	}
	return none
}

func (d *decisionRegion) endParagraph() {
	d.pending = nil
	d.paragraph = false
}

func (d *decisionRegion) observe(u voteUnit) {
	item := strings.TrimPrefix(u.text, listRE.FindString(u.text))
	listed := item != u.text
	if listed {
		d.endParagraph()
	}
	choice := choiceRE.MatchString(item)
	numbered := listed && u.text[0] >= '0' && u.text[0] <= '9' ||
		d.numbered && u.continuation
	// Only a mechanism or a described note closing numbered steps can
	// carry the choice across a styled paragraph.
	detail := detailRE.FindStringSubmatch(item)
	mechanism := detail != nil && (strings.EqualFold(detail[1], "Mechanism") || d.numbered && strings.Contains(detail[1], " — "))
	d.numbered = numbered
	if !choice && !mechanism && !u.paired && !numbered {
		d.choice = false
	}
	for _, s := range statements(item, u.line) {
		slot := d.slot || u.labelled || s.labelled
		v := d.classify(s, u, slot)
		obs := Observation{Path: d.record.Source.Path, HeadingPath: d.headings, Span: s.span, Form: s.raw, Disposition: v.status, Target: v.target}
		if v.status == "" {
			// An isolated alternative consumes the preference, even if its
			// explanation repeats the preference.
			d.preference = preferenceRE.MatchString(s.text) && !strings.HasPrefix(s.text, "rejected") &&
				!s.example() && !s.question &&
				!qualified(words(s.text)) && !qualified(words(s.detail))
			if !d.paragraph && !s.example() && !listedOptionRE.MatchString(s.raw) && !u.paired && reversal(words(s.text)) && !strings.HasPrefix(s.text, "rejected") {
				// A later explicit vote in this paragraph can make a preceding
				// uncued reversal relevant. Preserve its original file position.
				d.pending = append(d.pending, len(d.record.Observations))
				d.record.Observations = append(d.record.Observations, obs)
			}
			continue
		}
		if v.status != decisionrecord.StatusUnknown {
			for _, i := range d.pending {
				d.record.Observations[i].Disposition = decisionrecord.StatusUnknown
			}
			d.pending = nil
			d.paragraph = true
		}
		d.record.Observations = append(d.record.Observations, obs)
		*d.positive = v.status == decisionrecord.StatusAccepted
		d.choice = choice && *d.positive
		d.preference = false
		// A separate warning in a design or attribution does not
		// turn an explicit affirmative into a negative disposition.
		if v.status == decisionrecord.StatusAccepted && reversal(words(s.text)) {
			obs.Disposition = decisionrecord.StatusUnknown
			d.record.Observations = append(d.record.Observations, obs)
			*d.positive = false
			d.choice = false
		}
	}
	if u.paired {
		d.choice = false
	}
}

// Unknown evidence withholds both results, but cannot erase an independent
// contradiction. Compare each named successor to each nonempty copy.
func (r *Record) confirmStatus() {
	const (
		A = decisionrecord.StatusAccepted
		S = decisionrecord.StatusSuperseded
		U = decisionrecord.StatusUnknown
	)
	front, index := r.Front.Status, r.Index.Status
	known := func(v decisionrecord.Status) bool {
		return v == A || v == S || v == decisionrecord.StatusProposed || v == decisionrecord.StatusRejected
	}
	var vote decisionrecord.Status
	var uncertain, incompatible, targetConflict bool
	successors := func(ids []string) map[string]bool {
		m := make(map[string]bool, len(ids))
		for _, id := range ids {
			m[id] = true
		}
		return m
	}
	f, i := successors(r.Front.SupersededBy), successors(r.Index.SupersededBy)
	for _, v := range r.Observations {
		if v.Disposition == U {
			uncertain = true
			continue
		}
		if vote != "" && vote != v.Disposition && (vote != A || v.Disposition != S) {
			incompatible = true
		}
		vote = v.Disposition
		if v.Target != "" && (len(f) > 0 && !f[v.Target] || len(i) > 0 && !i[v.Target]) {
			targetConflict = true
		}
	}
	if !uncertain && !incompatible && vote != "" {
		r.Decision = vote
	}
	later := vote == A && index == S && front == S && len(i) > 0 && slices.Equal(r.Index.SupersededBy, r.Front.SupersededBy)
	conflict := incompatible || targetConflict || known(front) && known(index) && front != index ||
		vote != "" && !later && (known(front) && front != vote || known(index) && index != vote)
	if !conflict && r.Source.State == Available && known(index) && index == front && r.Decision != U {
		r.Status = index
		return
	}
	finding := Finding{RecordID: r.Index.ID, Field: "status", Detail: fmt.Sprintf("front %q, index %q, Decision %q, unsupported=%t, incompatible=%t, target conflict=%t", front, index, r.Decision, uncertain, incompatible, targetConflict), Markers: Markers{Incomplete: ReasonSet{{"status_uncertain", r.Index.ID}: {}}}}
	if conflict {
		finding.Conflict = ReasonSet{{"decision_conflict", r.Index.ID}: {}}
	}
	r.Findings = append(r.Findings, finding)
}

const metadataPrefix = "- **Record metadata.** "

var (
	bodyKeys     = []string{"amends", "supersedes", "applies_to"}
	markerRE     = regexp.MustCompile(`(?i)^ *(?:[-*+][ \t]*)?\**record metadata[.*: \t]*`)
	structuredRE = regexp.MustCompile(`^(?:(?:amends|supersedes|applies_to)\b|[a-z_]+: *\[|$)`)
	keyRE        = regexp.MustCompile(`\b(amends|supersedes|applies_to)\b`)
	quotedRE     = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
)

// Recognize structured candidates before demanding exact punctuation.
// Narrative mentions, including inline code in historical records, do not
// assert a field. Never let a broken second entry make the first authoritative.
func (r *Record) scanMetadata(h2, text, raw string, line int) {
	if h2 != "Consequences" && h2 != "Record metadata" {
		return
	}
	marker := markerRE.FindString(text)
	if marker == "" {
		return
	}
	rest := text[len(marker):]
	if !structuredRE.MatchString(rest) {
		return
	}
	e := MetadataEntry{Span: Span{line, line}, Raw: raw, Class: Strict, Fields: map[string]MetadataField{}}
	if h2 == "Record metadata" || marker == strings.TrimPrefix(metadataPrefix, "- ") {
		e.Class = Noncanonical
	}
	if marker != metadataPrefix && marker != strings.TrimPrefix(metadataPrefix, "- ") {
		e.Class = InvalidMetadata
	}
	e.parseFields(rest)
	r.Entries = append(r.Entries, e)
}

func (e *MetadataEntry) parseFields(rest string) {
	first := make(map[string][]string, len(bodyKeys))
	for i := 0; ; i++ {
		pos := keyRE.FindStringIndex(rest)
		if pos == nil || i >= len(bodyKeys) && strings.HasPrefix(rest, ".") {
			if strings.HasPrefix(rest, ";") {
				e.Class = InvalidMetadata
			} else if rest != "" && e.Class == Strict {
				e.Class = Noncanonical
			}
			break
		}
		key := rest[pos[0]:pos[1]]
		sep := ""
		if i > 0 {
			sep = "; "
		}
		prefix := rest[:pos[0]]
		rest = rest[pos[1]:]
		if i >= len(bodyKeys) || key != bodyKeys[i] || prefix != sep {
			e.Class = InvalidMetadata
		}
		value := strings.TrimLeft(rest, ":= \t")
		if len(rest)-len(value) != 2 || !strings.HasPrefix(rest, ": ") {
			e.Class = InvalidMetadata
		}
		field, repeated := e.Fields[key]
		var values []string
		for {
			members, tail, ok := readBodyList(key, value)
			rest = tail
			values = append(values, members...)
			field.Unknown = field.Unknown || !ok
			// Extra arrays belong to this field, not the next separator.
			// Keep uncertainty bounded when all their members are readable.
			value = strings.TrimLeft(rest, " \t,;")
			if !strings.HasPrefix(value, "[") {
				break
			}
			field.Uncertain = true
		}
		if field.Unknown || repeated || field.Uncertain {
			e.Class = InvalidMetadata
			field.Uncertain = true
		}
		// Compare occurrences before concatenating their evidence.
		if repeated {
			field.Conflict = field.Conflict || !slices.Equal(first[key], values)
		} else {
			first[key] = values
		}
		field.Values = append(field.Values, values...)
		e.Fields[key] = field
	}
	for _, key := range bodyKeys {
		if _, ok := e.Fields[key]; !ok {
			e.Class = InvalidMetadata
			e.Fields[key] = MetadataField{Unknown: true, Uncertain: true}
		}
	}
}

func readBodyList(key, value string) (values []string, rest string, ok bool) {
	raw, err := jsontext.NewDecoder(strings.NewReader(value)).ReadValue()
	if err == nil {
		values, ok = parseList(key, raw)
		rest = value[len(raw):]
	} else {
		// Resynchronize on the next named field only after JSON parsing failed.
		// Retain recognizable positive leads, never a negative assertion.
		end := len(value)
		if next := keyRE.FindStringIndex(value); next != nil {
			end = next[0]
		}
		raw = []byte(value[:end])
		rest = value[end:]
	}
	if !ok {
		values = nil
		for _, literal := range quotedRE.FindAll(raw, -1) {
			recovered, _ := parseList(key, []byte("["+string(literal)+"]"))
			values = append(values, recovered...)
		}
	}
	return values, rest, ok
}

func (r *Record) compareMetadata() {
	if len(r.Entries) == 0 {
		r.Metadata = Legacy
		return
	}
	r.Metadata = r.Entries[0].Class
	if len(r.Entries) > 1 {
		r.Metadata = Multiple
	}
	id := r.Index.ID
	if r.Metadata == Multiple || r.Metadata == InvalidMetadata {
		r.Valid = false
		r.Findings = append(r.Findings, Finding{RecordID: id, Field: "body", Detail: fmt.Sprintf("%s record metadata (%d entries)", r.Metadata, len(r.Entries)),
			Markers: Markers{Incomplete: ReasonSet{{"metadata_" + string(r.Metadata), id}: {}}}})
	}
	// A later candidate cannot silently replace the first, or vice versa.
	// Flag only the fields for which the candidates actually disagree.
	for _, key := range bodyKeys {
		first := r.Entries[0].Fields[key]
		if slices.ContainsFunc(r.Entries, func(e MetadataEntry) bool {
			f := e.Fields[key]
			return f.Conflict || !slices.Equal(f.Values, first.Values) || f.Unknown != first.Unknown || f.Uncertain != first.Uncertain
		}) {
			var details []string
			for _, e := range r.Entries {
				f := e.Fields[key]
				f.Uncertain, f.Conflict = true, true
				e.Fields[key] = f
				details = append(details, fmt.Sprintf("%s:%d %s", r.Index.Path, e.Span.Start, e.Raw))
			}
			r.Findings = append(r.Findings, Finding{RecordID: id, Field: "body." + key, Detail: strings.Join(details, " vs "),
				Markers: Markers{Conflict: ReasonSet{{"metadata_conflict", id}: {}}}})
		}
	}
	for _, e := range r.Entries {
		origin := fmt.Sprintf("%s:%d", r.Index.Path, e.Span.Start)
		for _, key := range bodyKeys {
			field := e.Fields[key]
			if field.Uncertain {
				r.Findings = append(r.Findings, Finding{RecordID: id, Field: "body." + key, Detail: origin + " uncertain " + key,
					Markers: Markers{Incomplete: ReasonSet{{"metadata_uncertain", id}: {}}}})
			}
			r.compareBody(e, key, "front", r.Front, origin)
			r.compareBody(e, key, "index", r.Index, origin)
		}
	}
}

func (r *Record) compareBody(e MetadataEntry, key, name string, copyRecord decisionrecord.Record, origin string) {
	field := e.Fields[key]
	other := *listField(&copyRecord, key)
	// Incomplete and historical entries can only supply positive facts.
	if r.Metadata != Strict {
		if !slices.ContainsFunc(field.Values, func(v string) bool { return !slices.Contains(other, v) }) {
			return
		}
	}
	r.compare(name+"."+key, field.Values, other, origin+" vs "+name)
}
