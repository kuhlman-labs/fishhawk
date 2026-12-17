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

const (
	verdictEnd   = `(?:$|[.:,!]| (?:[0-9]{4}-|\(|—|by\b|as\b|for\b|on\b))`
	rejectionEnd = `(?:\*\*)?(?:` + verdictEnd + `|;| because\b)`
	// Capture only an explicit ID in the grammatical target position.
	// An ID in a later explanation cannot identify the subject of the vote.
	voteTarget = `(?:(?:this|the|our) (?:adr|record|decision)|(adr-[0-9]{3,}))`
	voteEnd    = `(?:` + rejectionEnd + `| in its entirety\b)`
)

var (
	filenameRE      = regexp.MustCompile(`^([0-9]{3,})-[a-z0-9]+(-[a-z0-9]+)*\.md$`)
	bareToken       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#-]*$`)
	issuePath       = regexp.MustCompile(`^(/[^/\s?#]+)+/issues/[1-9][0-9]*$`)
	decisionHeading = regexp.MustCompile(`(?i)(^|/)\s*decision\b`)
	acceptedRE      = regexp.MustCompile(`(?i)^(recorded [0-9]{4}-[0-9]{2}-[0-9]{2}|adopt option (?:\*\*)?[a-z0-9]+)\b`)
	// A list marker or a styled label can introduce a verdict. Neither
	// alone identifies the subject of that verdict.
	listRE       = regexp.MustCompile(`^ *(?:[-*+]|[0-9]+[.)])[ \t]+`)
	labelRE      = regexp.MustCompile(`^\*\*([^*]+?)(?:[.:]\*\*|\*\*[.:]?)[ \t]+`)
	voteHeading  = regexp.MustCompile(`(?i)\b(outcome|vote|review|verdict|result|final decision|update)\b`)
	recordVoteRE = regexp.MustCompile(`(?i)\b(?:this|the) (?:adr|record|decision)(?:$|[^\w'’])`)
	adrRefRE     = regexp.MustCompile(`\bADR-[0-9]{3,}\b`)
	// A styled "Rejected" is itself a verdict. "Rejected (a)" can
	// instead be a local option label (063).
	letteredOptionRE = regexp.MustCompile(`(?i)^rejected \([a-z0-9]\)$`)
	rejectionRE      = regexp.MustCompile(`(?i)^rejected` + rejectionEnd)
	activeVoteRE     = regexp.MustCompile(`(?i)^(?:we(?: reverse that decision and)?|(?:a|the) [a-z]+|captain|reviewers?) (?:reject(?:s|ed)?|veto(?:es|ed)?) ` + voteTarget + voteEnd)
	passiveVoteRE    = regexp.MustCompile(`(?i)^` + voteTarget + ` (?:is|was|has been) (?:rejected|vetoed)` + voteEnd)
	retractionRE     = regexp.MustCompile(`(?i)^we (?:withdraw|rescind|revoke) ` + voteTarget + voteEnd)
	numberedOptionRE = regexp.MustCompile(`(?i)^rejected: option [a-z0-9]+\*\* `)
	optionReasonRE   = regexp.MustCompile(`(?i)^rejected(?:\*\*)? because it\b`)
	storageLabelRE   = regexp.MustCompile(`(?i)\bstorage$`)
	// Require named alternatives in a local storage section. For legacy
	// sections outside Storage, recognize a preference over two named options
	// (056), a stated reuse vs no such item, or a code artifact (065).
	optionRE  = regexp.MustCompile(`(?i)^rejected(?:\*\*)?:(?:\*\*)? (.+)$`)
	repoRE    = regexp.MustCompile(`(?i)^an? [\w-]+ repo$`)
	pairRE    = regexp.MustCompile(`(?i)^an? ([*\w-]+(?: [*\w-]+)*) \([^()]+\),? and (an?|no) ([*\w-]+(?: [*\w-]+)*) \([^()]+\)\.?$`)
	reuseRE   = regexp.MustCompile(`(?i)^reusing the \x60[^\x60]+\x60(?: format| plan artifact(?:\. Its shape \([^)]+\) [^.]+)?)?\.?$`)
	verdictRE = regexp.MustCompile(`(?i)^(accepted|approved|ratified|decided|adopted|proposed|superseded)(?:\*\*)?` + verdictEnd)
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
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || !issuePath.MatchString(strings.TrimPrefix(v, "https://"+u.Host)) {
				r.invalid(key, "invalid source issue "+v)
			} else {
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

func sentenceVote(text, id string) decisionrecord.Status {
	targetsRecord := func(re *regexp.Regexp) bool {
		m := re.FindStringSubmatch(text)
		return m != nil && (m[1] == "" || strings.EqualFold(m[1], id))
	}
	if targetsRecord(retractionRE) {
		// Withdrawal disputes acceptance without proving rejection.
		return decisionrecord.StatusUnknown
	}
	if targetsRecord(activeVoteRE) || targetsRecord(passiveVoteRE) {
		return decisionrecord.StatusRejected
	}
	return ""
}

// Recognize explicit statements only. A keyword anywhere in the section is
// merely check-adr's necessary condition, not evidence of a verdict.
func verdict(line, id, optionHeading string, outcome, preference bool) decisionrecord.Status {
	original := strings.TrimPrefix(line, "**")
	if acceptedRE.MatchString(original) {
		return decisionrecord.StatusAccepted
	}
	// Strip list and label syntax for rejections only. A local option's
	// acceptance cannot establish the status of the record.
	text := strings.TrimPrefix(line, listRE.FindString(line))
	listed := text != line
	label := ""
	if m := labelRE.FindStringSubmatch(text); m != nil {
		if v := sentenceVote(m[1], id); v != "" {
			return v
		}
		if !rejectionRE.MatchString(m[1]) || listed && !outcome && letteredOptionRE.MatchString(m[1]) {
			label = m[1]
			text = text[len(m[0]):]
		}
	}
	text = strings.TrimPrefix(text, "**")
	if v := sentenceVote(text, id); v != "" {
		return v
	}
	if rejectionRE.MatchString(text) {
		if ref := strings.ToUpper(label); recordIDPattern.MatchString(ref) && ref != id {
			return ""
		}
		if !outcome && !strings.EqualFold(label, "decision") && !voteHeading.MatchString(label) && !recordVoteRE.MatchString(line) &&
			!slices.Contains(adrRefRE.FindAllString(strings.ToUpper(line), -1), id) {
			// Explicitly numbered option labels also occur before the
			// accepting Decision (028).
			if listed && numberedOptionRE.MatchString(text) ||
				optionHeading != "" && isAlternative(optionHeading, label, text, listed, preference) {
				return ""
			}
		}
		return decisionrecord.StatusRejected
	}
	match := verdictRE.FindStringSubmatch(original)
	if match == nil {
		return ""
	}
	switch v := decisionrecord.Status(strings.ToLower(match[1])); v {
	case decisionrecord.StatusProposed, decisionrecord.StatusSuperseded:
		return v
	default:
		return decisionrecord.StatusAccepted
	}
}

func isAlternative(heading, label, text string, listed, preference bool) bool {
	storage := strings.EqualFold(heading, "Storage")
	if optionReasonRE.MatchString(text) {
		return storage && (listed && label == "" || storageLabelRE.MatchString(label))
	}
	option := optionRE.FindStringSubmatch(text)
	if option == nil {
		return false
	}
	if reuseRE.MatchString(option[1]) || storage && repoRE.MatchString(option[1]) {
		return true
	}
	pair := pairRE.FindStringSubmatch(option[1])
	if pair == nil {
		return false
	}
	if storage {
		return strings.EqualFold(pair[3], "copy") || strings.HasSuffix(strings.ToLower(pair[3]), " copy")
	}
	return preference && strings.HasPrefix(pair[1], "**") && strings.HasPrefix(pair[3], "**") ||
		strings.EqualFold(pair[2], "no") && strings.Contains(strings.ToLower(heading), "reuses ")
}

func (r *Record) confirmStatus(votes []decisionrecord.Status) {
	conflict := false
	for i, v := range votes {
		supersession := r.Decision == decisionrecord.StatusAccepted && v == decisionrecord.StatusSuperseded
		if i > 0 && v != r.Decision && !supersession {
			conflict = true
			r.Decision = decisionrecord.StatusUnknown
			break
		}
		r.Decision = v
	}
	if r.Source.State != Available {
		return
	}
	label := r.Index.Status
	// A record accepted in its original Decision may since have been
	// superseded. A partial successor on a still-accepted record is different.
	later := r.Decision == decisionrecord.StatusAccepted && label == decisionrecord.StatusSuperseded && len(r.Index.SupersededBy) > 0 && slices.Equal(r.Index.SupersededBy, r.Front.SupersededBy)
	if !conflict && (r.Decision == label || later) {
		r.Status = label
	}
	if r.Status == decisionrecord.StatusUnknown {
		f := Finding{RecordID: r.Index.ID, Field: "status", Detail: fmt.Sprintf("labels %q, Decision statements %q", label, votes),
			Markers: Markers{Incomplete: ReasonSet{{"status_uncertain", r.Index.ID}: {}}}}
		if conflict || r.Decision != decisionrecord.StatusUnknown {
			f.Conflict = ReasonSet{{"decision_conflict", r.Index.ID}: {}}
		}
		r.Findings = append(r.Findings, f)
	}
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
