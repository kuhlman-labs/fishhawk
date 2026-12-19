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

// These delimiters distinguish leading status labels from prose such as
// "Accepted inputs". They do not constrain text after a vote's object.
const (
	verdictEnd   = `(?:$|[.:,!]| (?:[0-9]{4}-|\(|—|by\b|as\b|for\b|on\b))`
	dashReason   = ` [—–-] \S`
	rejectionEnd = `(?:\*\*)?(?:` + verdictEnd + `|;| because\b|` + dashReason + `)`
)

var (
	filenameRE      = regexp.MustCompile(`^([0-9]{3,})-[a-z0-9]+(-[a-z0-9]+)*\.md$`)
	bareToken       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#-]*$`)
	issuePath       = regexp.MustCompile(`^(/[^/\s?#]+)+/issues/[1-9][0-9]*$`)
	decisionHeading = regexp.MustCompile(`(?i)(^|/)\s*decision\b`)
	acceptedRE      = regexp.MustCompile(`(?i)^(recorded [0-9]{4}-[0-9]{2}-[0-9]{2}|adopt option (?:\*\*)?[a-z0-9]+)\b`)
	// A list marker or a styled label can introduce a verdict. Neither
	// alone identifies the subject of that verdict.
	listRE         = regexp.MustCompile(`^ *(?:[-*+]|[0-9]+[.)])[ \t]+`)
	exampleLabelRE = regexp.MustCompile(`(?i)^(?:\*\*)?example(?:\*\*)?[.:](?:\*\*)?(?:\s|$)`)
	labelRE        = regexp.MustCompile(`^\*\*([^*]+?)(?:[.:]\*\*|\*\*[.:]?)[ \t]+`)
	voteHeading    = regexp.MustCompile(`(?i)\b(outcome|vote|review|verdict|result|final decision|update)\b`)
	// A styled "Rejected" is itself a verdict. "Rejected (a)" can
	// instead be a local option label (063).
	letteredOptionRE = regexp.MustCompile(`(?i)^rejected \([a-z0-9]\)$`)
	bareVoteRE       = regexp.MustCompile(`(?i)^(rejected|vetoed|withdrawn|rescinded|revoked)` + rejectionEnd)
	numberedOptionRE = regexp.MustCompile(`(?i)^rejected: option [a-z0-9]+\*\* `)
	optionReasonRE   = regexp.MustCompile(`(?i)^rejected(?:\*\*)? because it\b`)
	storageDashRE    = regexp.MustCompile(`(?i)^rejected(?:\*\*)?` + dashReason)
	storageLabelRE   = regexp.MustCompile(`(?i)^\S.* storage$`)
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

// Quoted examples and inline code are opaque.
// Fold case and strip bold markers. Words keep Unicode letters, marks,
// numbers, underscores, apostrophes, slashes, hyphens and internal dots.
// Other punctuation has its own token. This keeps possessives and clause
// IDs distinct from a whole record ID. No tokens alter the literal source.
var (
	quotedVoteRE = regexp.MustCompile(`"[^"]*"|“[^”]*”|‘[^’]*’|(?:^|\s)'[^']*'|\x60+[^\x60]*\x60+`)
	voteTokenRE  = regexp.MustCompile(`[\pL\pM\pN_'’/-]+(?:\.[\pL\pM\pN_'’/-]+)*|[^\s]`)
)

func voteTokens(text string) []string {
	text = quotedVoteRE.ReplaceAllString(text, " # ")
	return voteTokenRE.FindAllString(strings.ToLower(strings.ReplaceAll(text, "**", "")), -1)
}

// Return the width of a current target only in this position. Never search
// forward for an ID in an explanation of a vote on another object.
func currentTarget(words []string, id string) int {
	width, current := recordReference(words, id)
	if !current {
		return 0
	}
	return width
}

// Other records can share a modifier list without becoming vote targets.
func recordReference(words []string, id string) (int, bool) {
	n := 0
	switch {
	case len(words) > 0 && strings.HasPrefix(words[0], "adr-"):
		n = 1
	case len(words) >= 2 && (words[0] == "this" || words[0] == "the" || words[0] == "our"):
		switch words[1] {
		case "adr", "record", "decision":
			n = 2
		}
	}
	if n != 0 && len(words) > n {
		switch words[n] {
		case "option", "alternative", "proposal", "clause", "amendment", "template":
			return 0, false // The record modifies another noun.
		}
		if n == 2 && strings.HasPrefix(words[n], "adr-") {
			return 3, words[n] == id
		}
	}
	return n, n == 2 || n == 1 && words[0] == id
}

// A determiner, option noun or explicit ADR reference after a past-tense verb
// introduces a direct object. This rules out a passive reading.
func otherObject(word string) bool {
	switch word {
	case "a", "an", "the", "this", "that", "our", "option", "alternative", "proposal", "template":
		return true
	}
	return strings.HasPrefix(word, "adr-")
}

// A record inside a prepositional phrase modifies another subject.
func recordModifier(word string) bool {
	switch word {
	case "in", "of", "for", "from", "on", "by", "under", "to", "with", "about", "against":
		return true
	}
	return false
}

func votePredicate(word string) decisionrecord.Status {
	switch word {
	case "reject", "rejects", "rejected", "veto", "vetoes", "vetoed":
		return decisionrecord.StatusRejected
	case "withdraw", "withdraws", "withdrew", "withdrawn", "rescind", "rescinds", "rescinded", "revoke", "revokes", "revoked":
		return decisionrecord.StatusUnknown // Withdrawal cannot prove rejection.
	}
	return ""
}

func conditional(words []string, i int) bool {
	// Concessions and exhaustive alternatives leave the vote independent.
	if words[i] == "if" && i > 0 && words[i-1] == "even" {
		return false
	}
	if words[i] == "whether" && i+2 < len(words) && words[i+1] == "or" && words[i+2] == "not" {
		return false
	}
	if i >= 2 && words[i-2] == "regardless" && words[i-1] == "of" && words[i] == "whether" {
		return false
	}
	switch words[i] {
	case "if", "unless", "whether", "provided", "assuming", "conditionally", "hypothetically":
		return true
	}
	return false
}

const voteTail = 8

// Check up to eight tokens after the predicate and its target. A separate
// explanation or next step has its own polarity. With no break in sight,
// retain uncertainty instead of confirming a potentially conditional vote.
func qualifyVote(v decisionrecord.Status, tail []string) decisionrecord.Status {
	explanation := false
	for i, word := range tail[:min(voteTail, len(tail))] {
		switch word {
		case "because", "and", "so":
			// A question can include its reason or a coordinated action.
			explanation = true
		case ".", ";", "!":
			return v
		case "?":
			return ""
		}
		if !explanation && conditional(tail, i) {
			return ""
		}
	}
	if len(tail) > voteTail {
		return decisionrecord.StatusUnknown
	}
	return v
}

func participle(word string) bool {
	return votePredicate(word) != "" && (strings.HasSuffix(word, "ed") || word == "withdrawn")
}

func hedge(word string) bool {
	switch word {
	case "appears", "seems", "apparently", "reportedly", "possibly", "perhaps":
		return true
	}
	return false
}

const votePrefix = 12

// Never pair commas across a predicate, condition or sentence boundary.
func asideBoundary(words []string, i int) bool {
	switch words[i] {
	case ".", ";", "!", "?", ":", "but":
		return true
	case "and", "or", "so":
		// A coordinator immediately after a comma starts a new clause.
		// Allow conjunctions inside an aside ("after review and discussion").
		return i > 0 && words[i-1] == ","
	}
	return conditional(words, i) || votePredicate(words[i]) != ""
}

type voteClause struct {
	pending                                     decisionrecord.Status
	start                                       int
	subject, auxiliary, open, modifier          bool
	blocked, hypothetical, doubtful, infinitive bool
}

// A reference inside a modifier belongs to the existing noun phrase,
// even when followed by "was rejected".
func modifiesHead(words []string, i int) bool {
	word := words[i-1]
	return recordModifier(word) || strings.HasSuffix(word, "ing") ||
		i >= 2 && (words[i-2] == "that" || words[i-2] == "which") && strings.HasSuffix(word, "s")
}

// Keep the head of a modified subject up to its auxiliary. For example,
// "this record about the storage proposal" still names the current record.
func (c *voteClause) modifierWord(words []string, i int) {
	word := words[i]
	if voteAdverb(word) || i+1 < len(words) && words[i+1] == "been" {
		return
	}
	if c.subject && !c.auxiliary && (recordModifier(word) || strings.HasSuffix(word, "ing")) {
		c.modifier = true
	}
	if c.modifier || c.auxiliary && strings.HasSuffix(word, "ed") && i+1 < len(words) && words[i+1] == "and" {
		return
	}
	// An unfamiliar link directly before a participle leaves the voice
	// uncertain. Do not cross into another subject.
	c.subject = c.subject && i+1 < len(words) && participle(words[i+1]) && !strings.HasPrefix(word, "adr-")
	c.doubtful = c.doubtful || c.subject
	c.open = c.subject
}

func voteAdverb(word string) bool {
	switch word {
	case "instead", "then", "also", "now", "already", "later", "just", "even", "ever":
		return true
	}
	return strings.HasSuffix(word, "ly")
}

type phraseStart int

const (
	continuation phraseStart = iota
	newSubject
	finiteVerb
)

// Commas and coordinators use the same evidence. A determiner or pronoun
// starts a subject. For a bare phrase require a noun before an auxiliary
// or a plural head before the vote. An unfamiliar link before a passive
// participle leaves the interrupted subject in doubt.
func (c voteClause) transition(words []string) phraseStart {
	plural, noun := false, false
	for _, word := range words[:min(len(words), votePrefix)] {
		if voteAdverb(word) || hedge(word) {
			continue
		}
		switch word {
		case "i", "we", "you", "he", "she", "they", "it":
			return newSubject
		case "is", "was", "has", "had", "does", "did", "have", "do":
			if noun {
				return newSubject
			}
			if word == "have" || word == "do" {
				return continuation // Can share a modal.
			}
			return finiteVerb
		case "to", "been", "not", "never":
			return continuation
		}
		if otherObject(word) {
			return newSubject
		}
		if votePredicate(word) != "" {
			if plural && (!c.subject || !participle(word)) {
				return newSubject
			}
			if !noun && (participle(word) || word == "withdrew" || strings.HasSuffix(word, "s")) {
				return finiteVerb
			}
			return continuation
		}
		if r, _ := utf8.DecodeRuneInString(word); !unicode.IsLetter(r) {
			return continuation
		}
		noun, plural = true, strings.HasSuffix(word, "s")
	}
	return continuation
}

// Keep a single forward cursor. A predicate inspects its immediate target
// (up to three tokens) and eight tokens of qualifications. Prefixes beyond
// twelve tokens and incomplete passives can dispute but cannot reject.
// Report mentions of the current record and withdrawals of local choices separately.
func sentenceVotes(words []string, id string, prefixLen int) ([]decisionrecord.Status, bool, bool) {
	var votes []decisionrecord.Status
	var c, interrupted voteClause
	mentioned, withdrawn := false, false
	modifierEnd := -1
	for i := 0; i < len(words); i++ {
		word := words[i]
		if interrupted.open {
			if asideBoundary(words, i) {
				interrupted = voteClause{}
			} else if hedge(word) {
				interrupted.doubtful = true
			}
		}
		// Continue a noun modifier across adjacent references, including
		// a serial comma. A comma closing an aside takes precedence.
		if i == modifierEnd && !interrupted.open && (word == "," || word == "and" || word == "or") {
			next := i + 1
			if word == "," && next < len(words) && (words[next] == "and" || words[next] == "or") {
				next++
			}
			if width, current := recordReference(words[next:], id); width != 0 {
				mentioned = mentioned || current
				modifierEnd = next + width
				i = modifierEnd - 1
				continue
			}
		}
		if width, current := recordReference(words[i:], id); width != 0 {
			mentioned = mentioned || current
			if i > c.start && modifiesHead(words, i) {
				// A preposition after a past verb introduces its object
				// ("voted for ..."), not a list modifying the subject.
				if !recordModifier(words[i-1]) || i < 2 || !strings.HasSuffix(words[i-2], "ed") {
					modifierEnd = i + width
				}
			} else if current && (i == c.start || !c.infinitive && !strings.HasSuffix(words[i-1], "ed")) {
				c.subject, c.auxiliary, c.open = true, false, true
			} else if !current {
				c.modifierWord(words, i+width-1)
			}
			i += width - 1
			continue
		}
		// Contracted auxiliaries have the same governing verb form.
		if strings.HasSuffix(word, "n't") || strings.HasSuffix(word, "n’t") {
			c.blocked, c.open = true, true
			word = strings.TrimSuffix(strings.TrimSuffix(word, "n't"), "n’t")
			if word == "ca" || word == "wo" {
				c.infinitive = true
				continue
			}
		}
		switch word {
		case ".", ";", "!", "?", ":":
			c = voteClause{start: i + 1}
			continue
		case ",":
			// Save an unfinished clause until the closing comma. Keep its
			// original start so a long aside cannot prove a definite vote.
			tail := words[i+1:]
			if interrupted.pending != "" {
				width := currentTarget(tail, id)
				after := tail[width:min(len(tail), width+voteTail)]
				if width != 0 && interrupted.transition(after) != finiteVerb {
					v := interrupted.pending
					if interrupted.doubtful || i-interrupted.start > votePrefix {
						v = decisionrecord.StatusUnknown
					}
					if v = qualifyVote(v, tail[width:]); v != "" {
						votes = append(votes, v)
					}
					mentioned = true
					i += width
					c, interrupted = voteClause{start: i + 1}, voteClause{}
					continue
				}
			} else if interrupted.open && interrupted.transition(tail) != newSubject {
				c, interrupted = interrupted, voteClause{}
				continue
			}
			interrupted = c
			// A completed reason ends here. A leading condition still
			// governs the main clause after the comma.
			c = voteClause{start: i + 1, hypothetical: c.hypothetical}
			continue
		case "but":
			c = voteClause{start: i + 1, hypothetical: c.hypothetical}
			continue
		case "and", "or", "so":
			// Keep shared modifiers ("was formally and finally rejected")
			// but never lend a previous object to a coordinated predicate.
			if i+1 == len(words) {
				continue
			}
			if word == "so" && words[i+1] == "far" {
				i++
				continue
			}
			switch c.transition(words[i+1:]) {
			case newSubject:
				c = voteClause{start: i + 1, hypothetical: c.hypothetical}
			case finiteVerb:
				// A finite verb cannot share an earlier infinitive,
				// but a participle can share a perfect or passive.
				if c.infinitive && !c.open {
					c.blocked, c.infinitive = false, false
				}
			}
			continue
		case "would", "could", "should", "may", "might", "will", "can", "cannot", "must":
			c.infinitive = true
			fallthrough
		case "not", "never", "no", "neither":
			c.blocked, c.open = true, true
			continue
		case "is", "was", "been":
			c.auxiliary, c.modifier = c.subject, false
			fallthrough
		case "has", "have", "had":
			c.infinitive, c.open = false, true
			continue
		case "do", "does", "did":
			c.infinitive, c.open = true, true
			continue
		case "now", "already":
			c.open = true
			continue
		}
		if word == "to" || hedge(word) {
			c.doubtful = true
			continue
		}
		if conditional(words, i) {
			c.hypothetical = true
		}
		v := votePredicate(word)
		// A local withdrawal has the same polarity as a record vote, but
		// need not name the record itself.
		if !c.blocked && !c.hypothetical && (v != "" || word == "reverse") && i+2 < len(words) &&
			withdrawalRE.MatchString(strings.Join(words[i:i+3], " ")) &&
			qualifyVote(decisionrecord.StatusUnknown, words[i+3:]) != "" {
			withdrawn = true
		}
		if v == "" {
			c.modifierWord(words, i)
			continue
		}
		tail := words[i+1:]
		width := currentTarget(tail, id)
		passive := c.subject && participle(word) && (len(tail) == 0 || !otherObject(tail[0]))
		// A separate sentence may reverse a leading acceptance. A styled
		// label is handled by verdict with its own option and record checks.
		bare := i == c.start && i > prefixLen && words[i-1] == "." && participle(word) &&
			(len(tail) == 0 || slices.Contains([]string{".", "!", ";"}, tail[0]))
		mentioned = mentioned || width != 0
		// Save the predicate at its opening comma. The forward scan cancels
		// it at a clause boundary and checks only the closing comma's object.
		if !c.blocked && !c.hypothetical && !passive && len(tail) > 0 && tail[0] == "," {
			c = voteClause{pending: v, start: i, open: true, doubtful: c.doubtful || i-c.start > votePrefix || i == c.start}
			continue
		}
		if !c.blocked && !c.hypothetical && (width != 0 || passive || bare) {
			if c.doubtful || i-c.start > votePrefix || width > 0 && i == c.start || width == 0 && !bare && !c.auxiliary {
				v = decisionrecord.StatusUnknown
			}
			if v = qualifyVote(v, tail[width:]); v != "" {
				votes = append(votes, v)
			}
		}
		i += width
		c.subject, c.auxiliary, c.open, c.modifier = false, false, false, false
	}
	return votes, mentioned, withdrawn
}

// Strip list and label syntax for contrary votes only. A local option's
// acceptance cannot establish the status of the record.
func verdict(line, id, optionHeading string, outcome, preference bool) ([]decisionrecord.Status, bool) {
	text := strings.TrimPrefix(line, listRE.FindString(line))
	if strings.HasPrefix(strings.TrimSpace(text), ">") || exampleLabelRE.MatchString(text) {
		return nil, false
	}
	listed := text != line
	if m := inlineVoteRE.FindStringSubmatch(text); m != nil {
		text, outcome = m[1], true
	}
	label := ""
	var prefix []string
	if m := labelRE.FindStringSubmatch(text); m != nil {
		if !bareVoteRE.MatchString(m[1]) || listed && !outcome && letteredOptionRE.MatchString(m[1]) {
			label = m[1]
			prefix = voteTokens(m[0])
			text = text[len(m[0]):]
		}
	}
	// A styled sentence or subject still participates in the same clause.
	currentID := strings.ToLower(id)
	words := voteTokens(text)
	clause := words
	if len(prefix) != 0 {
		// Even without punctuation, a verdict label introduces a clause.
		if voteHeading.MatchString(label) && currentTarget(words, currentID) != 0 {
			prefix = append(prefix, ":")
		}
		clause = append(prefix, words...)
	}
	votes, mentioned, withdrawn := sentenceVotes(clause, currentID, len(prefix))
	if len(votes) != 0 {
		return votes, withdrawn
	}
	text = strings.TrimPrefix(text, "**")
	if ref := strings.ToUpper(label); recordIDPattern.MatchString(ref) && ref != id {
		return nil, withdrawn
	}
	verdictContext := outcome || strings.EqualFold(label, "decision") || voteHeading.MatchString(label)
	var v decisionrecord.Status
	if m := bareVoteRE.FindStringSubmatch(text); m != nil {
		if !verdictContext && !mentioned {
			// Explicitly numbered option labels also occur before the
			// accepting Decision (028).
			if listed && numberedOptionRE.MatchString(text) ||
				optionHeading != "" && isAlternative(optionHeading, label, text, listed, preference) {
				return nil, withdrawn
			}
		}
		v = qualifyVote(votePredicate(strings.ToLower(m[1])), words[1:])
	} else if verdictContext && len(words) > 1 && participle(words[0]) && !otherObject(words[1]) {
		// An unqualified participle disputes acceptance without proving rejection.
		v = qualifyVote(decisionrecord.StatusUnknown, words[1:])
	}
	if v != "" {
		return []decisionrecord.Status{v}, withdrawn
	}
	return nil, withdrawn
}

// Keep the original positive statement even when the same line contains
// a reversal. Only an explicit leading statement can supply acceptance.
func leadingStatus(line string) decisionrecord.Status {
	original := strings.TrimPrefix(line, "**")
	if match := verdictRE.FindStringSubmatch(original); match != nil {
		switch v := decisionrecord.Status(strings.ToLower(match[1])); v {
		case decisionrecord.StatusProposed, decisionrecord.StatusSuperseded:
			return v
		}
	} else if !acceptedRE.MatchString(original) {
		return ""
	}
	// Dated ratification labels can have long attributions. Track their
	// polarity through the first statement without looking ahead.
	words := voteTokens(original)
	for i, word := range words {
		switch word {
		case ".", ";", "!", "because":
			return decisionrecord.StatusAccepted
		case "?":
			return ""
		}
		if conditional(words, i) {
			return ""
		}
	}
	return decisionrecord.StatusAccepted
}

func isAlternative(heading, label, text string, listed, preference bool) bool {
	storage := strings.EqualFold(heading, "Storage")
	if storage && listed && storageLabelRE.MatchString(label) && storageDashRE.MatchString(text) {
		return true
	}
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
