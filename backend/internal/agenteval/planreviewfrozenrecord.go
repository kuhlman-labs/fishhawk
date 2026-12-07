// Frozen decision-record tree (ADR-113 D4, as amended by ADR-120; #4639): the
// architect catch-rate arm renders its decision record from a committed FROZEN
// copy of docs/adr (testdata/planreview-catchrate/decision-record/docs/adr:
// index.json plus every record a corpus case selects), so an ADR landing that
// changes no selected record leaves the arm's rendered prompt, and so its
// evidence fingerprint, unchanged. Production plan reviews keep reading the
// live tree; nothing in decisionrecord or repodoc changes.
//
// Three pieces live here:
//
//   - DecisionRecordSelectionDigest, a field-wise digest of every input of each
//     shown record's rendered prompt block (and of each dropped record's index
//     framing line), deliberately EXCLUDING the whole index (Index.Content and
//     Index.ContentHash), TotalRecords and RecordPathConvention: ADR-113 D4's
//     accepted residual;
//   - CheckDecisionRecordTripwire, which assembles every architect corpus case
//     over the live tree and over the frozen tree and compares the digests,
//     naming each differing case, ADR and half (the verify leg
//     _verify_decision_record_tripwire runs it through catchrategate
//     --decision-record-tripwire);
//   - FreezeDecisionRecord, which rewrites the frozen docs/adr from the live
//     tree through the SAME assembly the arm renders with, refusing a target
//     that is, contains or resolves onto the live record and any source that
//     is not a regular file inside the live docs/adr.

package agenteval

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

// committedFrozenRecordRel is the committed frozen tree's root, relative to the
// repository root; it holds docs/adr/index.json and the frozen records.
const committedFrozenRecordRel = "backend/internal/agenteval/testdata/planreview-catchrate/decision-record"

// decisionRecordSelectionDigestTag is the digest's domain tag.
const decisionRecordSelectionDigestTag = "architect-decision-record-selection-v2"

// frozenRecordADRDir is the directory, relative to a tree root, the freeze
// replaces and the tripwire reads.
const frozenRecordADRDir = "docs/adr"

// decisionRecordTripwireRemedy ends every tripwire refusal.
const decisionRecordTripwireRemedy = "re-freeze with `catchrategate --freeze-decision-record` (cd backend && go run ./internal/agenteval/catchrategate --freeze-decision-record), " +
	"confirm `catchrategate --decision-record-tripwire` is green, and re-record the architect arm " +
	"(FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=architect, " + catchRateRunbook + ")"

// Errors the tripwire and the freeze wrap, so a caller can tell the failure
// modes apart with errors.Is.
var (
	// ErrDecisionRecordTripwire: the frozen tree is not selection-equivalent
	// to the live tree for at least one corpus case.
	ErrDecisionRecordTripwire = errors.New("agenteval: decision-record tripwire: the frozen decision-record tree is not selection-equivalent to the live tree")
	// errFrozenIndexAbsent: the frozen root holds no docs/adr/index.json.
	errFrozenIndexAbsent = errors.New("agenteval: decision-record tripwire: the frozen tree has no docs/adr/index.json")
	// errFrozenAssembly: the frozen tree's assembly failed (a selected record
	// missing from it, or an invalid frozen index).
	errFrozenAssembly = errors.New("agenteval: decision-record tripwire: the frozen decision record could not be assembled")
	// errLiveAssembly: the live tree's assembly failed.
	errLiveAssembly = errors.New("agenteval: decision-record tripwire: the live decision record could not be assembled")
	// errDecisionRecordCorpus: the architect corpus could not be loaded over
	// the live tree (absent corpus, an invalid live index, a broken premise).
	errDecisionRecordCorpus = errors.New("agenteval: decision-record tripwire: the architect corpus could not be loaded over the live tree")
	// errFreezeTarget: the freeze target is, contains or resolves onto the
	// live record.
	errFreezeTarget = errors.New("agenteval: freeze decision record: the target is the live decision record")
	// errFreezeSource: a freeze source is not a regular file inside the live
	// docs/adr.
	errFreezeSource = errors.New("agenteval: freeze decision record: a source is outside the live decision record")
	// errFrozenRootAlias: the frozen decision-record root aliases the live
	// tree or contains a symlink under docs/adr.
	errFrozenRootAlias = errors.New("agenteval: frozen decision record: the frozen tree aliases the live decision record or contains a symlink")
)

// selectionSection is one of a Selection's three record sections, by name.
type selectionSection struct {
	name    string
	entries []selectionEntry
}

// selectionEntry is one record of a section: its Match and, for a shown
// (included or excerpted) record, its Document; nil for a dropped record.
type selectionEntry struct {
	m   decisionrecord.Match
	doc *repodoc.Document
}

// selectionSections returns sel's sections in render order: included,
// excerpted, dropped, each in rank order.
func selectionSections(sel *decisionrecord.Selection) []selectionSection {
	secs := []selectionSection{{name: "included"}, {name: "excerpted"}, {name: "dropped"}}
	for i := range sel.Included {
		secs[0].entries = append(secs[0].entries, selectionEntry{m: sel.Included[i].Match, doc: &sel.Included[i].Document})
	}
	for i := range sel.Excerpted {
		secs[1].entries = append(secs[1].entries, selectionEntry{m: sel.Excerpted[i].Match, doc: &sel.Excerpted[i].Document})
	}
	for _, m := range sel.Dropped {
		secs[2].entries = append(secs[2].entries, selectionEntry{m: m})
	}
	return secs
}

// DecisionRecordSelectionDigest is "sha256:<hex>" over a domain tag,
// PromotedAmendments and, per section (included, excerpted, dropped) its name,
// its count and per entry in rank order the record id and its
// selectionEntryDigest. It covers every input of each record's rendered prompt
// block (repodoc renderBody's Source line, truncation line and body, and the
// record / excerpt framing) and of each dropped record's index-framing line.
// It EXCLUDES the whole index (Index.Content, Index.ContentHash),
// TotalRecords and RecordPathConvention (ADR-113 D4's accepted residual), and
// the measurement-only fields (OriginalBytes, RenderedBytes, DroppedBytes,
// RenderingBytes, CapBytes, DeclarationSite, BaseSource, Selection.CapBytes
// and IncludedBytes). CapBytes is read by renderBody only on a truncated
// document, and Assemble never truncates a record Document.
func DecisionRecordSelectionDigest(sel *decisionrecord.Selection) (string, error) {
	if sel == nil {
		return "", errors.New("agenteval: decision-record selection digest: no selection")
	}
	f := newFingerprintHasher()
	f.put([]byte(decisionRecordSelectionDigestTag))
	f.put([]byte(strconv.Itoa(sel.PromotedAmendments)))
	for _, sec := range selectionSections(sel) {
		f.put([]byte(sec.name))
		f.put([]byte(strconv.Itoa(len(sec.entries))))
		for _, e := range sec.entries {
			f.put([]byte(e.m.Record.ID))
			d, err := selectionEntryDigest(e.m, e.doc)
			if err != nil {
				return "", err
			}
			f.put([]byte(d))
		}
	}
	return f.sum(), nil
}

// recordIndexLine is m's record as the index rendering shows it: RenderIndex
// over a one-record index (title capped, path left out).
func recordIndexLine(m decisionrecord.Match) ([]byte, error) {
	line, err := decisionrecord.RenderIndex(&decisionrecord.Index{SchemaVersion: decisionrecord.IndexSchemaVersion, Records: []decisionrecord.Record{m.Record}})
	if err != nil {
		return nil, fmt.Errorf("agenteval: decision-record selection digest: render the index entry of %s: %w", m.Record.ID, err)
	}
	return line, nil
}

// selectionEntryDigest is the ONLY per-record hash: the record's rendered
// index line (status, amended_by and superseded_by, which the framing reads),
// its rank keys (Rank, MatchedPaths, RankPaths, Via, AmendsVia), the record
// path (which the dropped-record line and the excerpt note render, and which
// RenderIndex blanks), and for a shown record its Document's rendered fields
// (putShownDocument). doc is nil for a dropped record.
func selectionEntryDigest(m decisionrecord.Match, doc *repodoc.Document) (string, error) {
	indexLine, err := recordIndexLine(m)
	if err != nil {
		return "", err
	}
	f := newFingerprintHasher()
	f.put(indexLine)
	f.put([]byte(strconv.Itoa(m.Rank)))
	f.put([]byte(strconv.Itoa(m.MatchedPaths)))
	f.put([]byte(strconv.Itoa(m.RankPaths)))
	putDigestList(f, m.Via)
	putDigestList(f, m.AmendsVia)
	f.put([]byte(m.Record.Path))
	if doc == nil {
		f.put([]byte("dropped"))
		return f.sum(), nil
	}
	f.put([]byte("shown"))
	putShownDocument(f, *doc)
	return f.sum(), nil
}

// putShownDocument puts every Document field repodoc renderBody reads, each
// separately: the Source line's path, commit, content hash and rendering, the
// truncation flag, and the shown body.
func putShownDocument(f *fingerprintHasher, doc repodoc.Document) {
	f.put([]byte(doc.Path))
	f.put([]byte(doc.Commit))
	f.put([]byte(doc.ContentHash))
	f.put([]byte(doc.Rendering))
	f.put([]byte(strconv.FormatBool(doc.Truncated)))
	f.put([]byte(doc.Content))
}

func putDigestList(f *fingerprintHasher, list []string) {
	f.put([]byte(strconv.Itoa(len(list))))
	for _, v := range list {
		f.put([]byte(v))
	}
}

// CheckDecisionRecordTripwire reports whether the frozen tree at frozenRoot is
// selection-equivalent to the live tree at liveRoot for every architect corpus
// case under corpusDir: it loads the corpus over the LIVE tree, assembles each
// case's decision record over both trees through assembleArchitectRecord (the
// arm's own assembly) and compares their DecisionRecordSelectionDigest. On a
// mismatch it returns ONE error wrapping ErrDecisionRecordTripwire that names
// every differing case, each differing ADR and the differing half, and the
// remedy (re-freeze, confirm green, re-record the architect arm). It fails
// closed on an absent corpus or an invalid live index (errDecisionRecordCorpus),
// a frozen root with no docs/adr/index.json (errFrozenIndexAbsent), a frozen
// assembly error such as a missing frozen record (errFrozenAssembly), and a
// live assembly error (errLiveAssembly).
func CheckDecisionRecordTripwire(corpusDir, liveRoot, frozenRoot string) error {
	cases, err := LoadPersonaCatchCorpus(corpusDir, liveRoot, ArmArchitect)
	if err != nil {
		return fmt.Errorf("%w: %w", errDecisionRecordCorpus, err)
	}
	if err := checkFrozenRootNotLiveAlias(liveRoot, frozenRoot); err != nil {
		return err
	}
	frozenIndex := filepath.Join(frozenRoot, filepath.FromSlash(personaArchitectIndexPath))
	if _, err := os.Stat(frozenIndex); err != nil {
		return fmt.Errorf("%w (%s): %w; %s", errFrozenIndexAbsent, frozenIndex, err, decisionRecordTripwireRemedy)
	}
	var diffs []string
	for _, c := range cases {
		live, err := assembleArchitectRecord(c, liveRoot)
		if err != nil {
			return fmt.Errorf("%w: case %q over %s: %w", errLiveAssembly, c.Name, liveRoot, err)
		}
		frozen, err := assembleArchitectRecord(c, frozenRoot)
		if err != nil {
			return fmt.Errorf("%w: case %q over %s: %w; %s", errFrozenAssembly, c.Name, frozenRoot, err, decisionRecordTripwireRemedy)
		}
		liveDigest, err := DecisionRecordSelectionDigest(live)
		if err != nil {
			return err
		}
		frozenDigest, err := DecisionRecordSelectionDigest(frozen)
		if err != nil {
			return err
		}
		if liveDigest != frozenDigest {
			lines, err := diagnoseSelectionDiff(live, frozen)
			if err != nil {
				return err
			}
			for _, l := range lines {
				diffs = append(diffs, fmt.Sprintf("case %q: %s", c.Name, l))
			}
		}
	}
	if len(diffs) == 0 {
		return nil
	}
	return fmt.Errorf("%w (live %s, frozen %s):\n  %s\nRemedy: %s", ErrDecisionRecordTripwire, liveRoot, frozenRoot,
		strings.Join(diffs, "\n  "), decisionRecordTripwireRemedy)
}

// selectionPlace is where one record sits in a selection.
type selectionPlace struct {
	section string
	entry   selectionEntry
}

func selectionPlaces(sel *decisionrecord.Selection) map[string]selectionPlace {
	out := map[string]selectionPlace{}
	for _, sec := range selectionSections(sel) {
		for _, e := range sec.entries {
			out[e.m.Record.ID] = selectionPlace{section: sec.name, entry: e}
		}
	}
	return out
}

// diagnoseSelectionDiff names, per ADR selected on either side (id order),
// how the live and frozen selections differ, field by field from the same
// Match / Document values the digest reads. A digest difference no half
// explains is reported as "entry digest differs", never dropped.
func diagnoseSelectionDiff(live, frozen *decisionrecord.Selection) ([]string, error) {
	lp, fp := selectionPlaces(live), selectionPlaces(frozen)
	ids := make([]string, 0, len(lp)+len(fp))
	for id := range lp {
		ids = append(ids, id)
	}
	for id := range fp {
		if _, ok := lp[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var out []string
	for _, id := range ids {
		l, inLive := lp[id]
		f, inFrozen := fp[id]
		switch {
		case !inFrozen:
			out = append(out, id+": selected live but not frozen")
			continue
		case !inLive:
			out = append(out, id+": selected frozen but not live")
			continue
		case l.section != f.section || l.entry.m.Rank != f.entry.m.Rank:
			out = append(out, fmt.Sprintf("%s: section or rank differs (live %s#%d, frozen %s#%d)", id, l.section, l.entry.m.Rank, f.section, f.entry.m.Rank))
			continue
		}
		halves, err := differingHalves(l.entry, f.entry)
		if err != nil {
			return nil, err
		}
		if len(halves) > 0 {
			out = append(out, id+": entry differs: "+strings.Join(halves, ", "))
			continue
		}
		ld, err := selectionEntryDigest(l.entry.m, l.entry.doc)
		if err != nil {
			return nil, err
		}
		fd, err := selectionEntryDigest(f.entry.m, f.entry.doc)
		if err != nil {
			return nil, err
		}
		if ld != fd {
			out = append(out, id+": entry digest differs")
		}
	}
	if live.PromotedAmendments != frozen.PromotedAmendments {
		out = append(out, fmt.Sprintf("promoted amendments differ (live %d, frozen %d)", live.PromotedAmendments, frozen.PromotedAmendments))
	}
	if len(out) == 0 {
		out = append(out, "entry digest differs (no ADR-level half explains the selection digest difference)")
	}
	return out, nil
}

// differingHalves names each half of one record's digest inputs that differs
// between a and b.
func differingHalves(a, b selectionEntry) ([]string, error) {
	al, err := recordIndexLine(a.m)
	if err != nil {
		return nil, err
	}
	bl, err := recordIndexLine(b.m)
	if err != nil {
		return nil, err
	}
	var out []string
	if string(al) != string(bl) {
		out = append(out, "index entry")
	}
	if a.m.MatchedPaths != b.m.MatchedPaths || a.m.RankPaths != b.m.RankPaths || !slices.Equal(a.m.Via, b.m.Via) || !slices.Equal(a.m.AmendsVia, b.m.AmendsVia) {
		out = append(out, "rank keys")
	}
	if a.m.Record.Path != b.m.Record.Path {
		out = append(out, "record path")
	}
	if (a.doc == nil) != (b.doc == nil) {
		return append(out, "shown vs dropped"), nil
	}
	if a.doc == nil {
		return out, nil
	}
	da, db := *a.doc, *b.doc
	for _, h := range []struct {
		name string
		same bool
	}{
		{"path", da.Path == db.Path},
		{"commit", da.Commit == db.Commit},
		{"content hash", da.ContentHash == db.ContentHash},
		{"rendering", da.Rendering == db.Rendering},
		{"truncated", da.Truncated == db.Truncated},
		{"document bytes", da.Content == db.Content},
	} {
		if !h.same {
			out = append(out, h.name)
		}
	}
	return out, nil
}

// frozenADRFilenamePattern matches the numbered ADR filenames FreezeDecisionRecord
// writes under docs/adr.
var frozenADRFilenamePattern = regexp.MustCompile(`^[0-9]+-[a-z0-9-]+\.md$`)

// pathWithin reports whether a equals b or lies under b; both are cleaned
// absolute paths.
func pathWithin(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, strings.TrimSuffix(b, string(filepath.Separator))+string(filepath.Separator))
}

// sameOrAncestorBySameFile reports whether a equals b or has an existing
// ancestor referring to the same filesystem entry as b via os.SameFile. It
// complements pathWithin on case-insensitive filesystems (macOS APFS), where
// filepath.EvalSymlinks can preserve caller-supplied casing.
func sameOrAncestorBySameFile(a, b string) bool {
	bInfo, err := os.Stat(b)
	if err != nil {
		return false
	}
	for cur := filepath.Clean(a); ; cur = filepath.Dir(cur) {
		if info, err := os.Stat(cur); err == nil && os.SameFile(info, bInfo) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
	}
}

func pathWithinOrSameFile(a, b string) bool {
	return pathWithin(a, b) || sameOrAncestorBySameFile(a, b)
}

// absFromPhysicalCWD resolves p against the symlink-resolved current working
// directory when p is relative, so a relative path containing ".." under a
// symlinked working directory agrees with what the kernel resolves.
func absFromPhysicalCWD(p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	cwdR, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	return filepath.Clean(filepath.Join(cwdR, p)), nil
}

// isAllowedFreezeFilename reports whether name is a file FreezeDecisionRecord
// itself produces (index.json, the ADR-120 topics file, or a numbered ADR
// markdown file). Anything else — notably README.md or hand-authored notes —
// indicates a non-freeze directory that must not be replaced.
func isAllowedFreezeFilename(name string) bool {
	switch name {
	case "index.json", "topics.yaml", "topics.yml", "topics.json":
		return true
	}
	return frozenADRFilenamePattern.MatchString(name)
}

// checkFreezeTargetContents refuses to replace a target root carrying .git
// (another checkout or worktree) or an existing <frozenAbs>/docs/adr holding
// non-freeze content (README.md, arbitrary files, subdirectories, or symlinks).
func checkFreezeTargetContents(frozenAbs string) error {
	if _, err := os.Lstat(filepath.Join(frozenAbs, ".git")); err == nil {
		return fmt.Errorf("%w: refusing to freeze into %s: target root contains .git (another checkout or worktree)", errFreezeTarget, frozenAbs)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("agenteval: freeze decision record: stat %s/.git: %w", frozenAbs, err)
	}
	target := filepath.Join(frozenAbs, filepath.FromSlash(frozenRecordADRDir))
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("agenteval: freeze decision record: stat %s: %w", target, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: refusing to replace %s: target is not a real directory", errFreezeTarget, target)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return fmt.Errorf("agenteval: freeze decision record: read %s: %w", target, err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return fmt.Errorf("%w: refusing to replace %s: entry %q is not a regular file", errFreezeTarget, target, e.Name())
		}
		if !isAllowedFreezeFilename(e.Name()) {
			return fmt.Errorf("%w: refusing to replace %s: entry %q is not a frozen decision-record file", errFreezeTarget, target, e.Name())
		}
	}
	return nil
}

// resolveExisting resolves every symlink in the longest existing ancestor of
// p (an absolute path) and re-appends the rest, so a symlinked component of a
// not-yet-created path resolves to its target.
func resolveExisting(p string) (string, error) {
	p = filepath.Clean(p)
	var rest []string
	for cur := p; ; cur = filepath.Dir(cur) {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
	}
}

// freezeTargetGuard refuses a freeze whose frozen root equals or contains the
// live root, or whose <frozenRoot>/docs/adr resolves onto, into or above the
// live docs/adr (including symlinked frozen docs dirs, symlinked working
// directories, and case-variant spellings on case-insensitive filesystems). It
// returns the resolved (physical-cwd Abs then EvalSymlinks) live root, the
// resolved live docs/adr the source guard confines every source to, and the
// physical-cwd-resolved frozen root so the swap and post-swap tripwire operate
// on the exact target the guard inspected.
func freezeTargetGuard(liveRoot, frozenRoot string) (string, string, string, error) {
	liveAbs, err := absFromPhysicalCWD(liveRoot)
	if err != nil {
		return "", "", "", fmt.Errorf("agenteval: freeze decision record: live root %q: %w", liveRoot, err)
	}
	liveR, err := filepath.EvalSymlinks(liveAbs)
	if err != nil {
		return "", "", "", fmt.Errorf("agenteval: freeze decision record: live root %q: %w", liveRoot, err)
	}
	liveADRR, err := filepath.EvalSymlinks(filepath.Join(liveR, filepath.FromSlash(frozenRecordADRDir)))
	if err != nil {
		return "", "", "", fmt.Errorf("agenteval: freeze decision record: live docs/adr under %q: %w", liveRoot, err)
	}
	frozenAbs, err := absFromPhysicalCWD(frozenRoot)
	if err != nil {
		return "", "", "", fmt.Errorf("agenteval: freeze decision record: frozen root %q: %w", frozenRoot, err)
	}
	frozenR, err := resolveExisting(frozenAbs)
	if err != nil {
		return "", "", "", fmt.Errorf("agenteval: freeze decision record: frozen root %q: %w", frozenRoot, err)
	}
	targetR, err := resolveExisting(filepath.Join(frozenR, filepath.FromSlash(frozenRecordADRDir)))
	if err != nil {
		return "", "", "", fmt.Errorf("agenteval: freeze decision record: frozen docs/adr under %q: %w", frozenRoot, err)
	}
	if pathWithinOrSameFile(liveR, frozenR) || pathWithinOrSameFile(targetR, liveADRR) || pathWithinOrSameFile(liveADRR, targetR) {
		return "", "", "", fmt.Errorf("%w: refusing to freeze into %s (its docs/adr resolves to %s): it is, contains or resolves onto the live tree %s (live docs/adr %s)",
			errFreezeTarget, frozenRoot, targetR, liveR, liveADRR)
	}
	return liveR, liveADRR, frozenAbs, nil
}

// checkFrozenRootNotLiveAlias refuses a frozen decision-record root that is
// empty, aliases the live tree (via direct path or symlinks onto liveRoot,
// docs, or docs/adr), or carries any symlink at docs, docs/adr, or anywhere
// inside docs/adr (such as a symlinked index.json or individual record file).
// personaFSFetcher follows symlinks, so any symlink inside the frozen tree
// could silently read live records while leaving the tripwire green and the
// architect arm fingerprint unchanged (#5771).
func checkFrozenRootNotLiveAlias(liveRoot, frozenRoot string) error {
	if frozenRoot == "" {
		return fmt.Errorf("%w: the frozen root is empty", errFrozenRootAlias)
	}
	_, _, frozenAbs, err := freezeTargetGuard(liveRoot, frozenRoot)
	if err != nil {
		if errors.Is(err, errFreezeTarget) {
			return fmt.Errorf("%w: %w", errFrozenRootAlias, err)
		}
		return err
	}
	for _, rel := range []string{"docs", frozenRecordADRDir} {
		p := filepath.Join(frozenAbs, filepath.FromSlash(rel))
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: stat %s: %w", errFrozenRootAlias, p, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is a symlink (frozen decision-record trees must hold real directories and regular files)", errFrozenRootAlias, p)
		}
	}
	frozenADR := filepath.Join(frozenAbs, filepath.FromSlash(frozenRecordADRDir))
	return filepath.WalkDir(frozenADR, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%w: walk %s: %w", errFrozenRootAlias, p, err)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is a symlink (frozen decision-record files must be regular files, not symlinks)", errFrozenRootAlias, p)
		}
		return nil
	})
}

// recordingFetcher wraps a fetcher and records every path requested of it.
type recordingFetcher struct {
	inner personaDocFetcher
	seen  map[string]bool
}

func (r *recordingFetcher) FetchFile(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, path, ref string) (*forge.FileContent, error) {
	r.seen[path] = true
	return r.inner.FetchFile(ctx, scope, repo, path, ref)
}

// FreezeDecisionRecord rewrites <frozenRoot>/docs/adr — and only it — from the
// live tree at liveRoot: every path the architect assembly fetches for any
// corpus case (assembleArchitectRecordWith over a recording fetcher, so the
// index and, once ADR-120 D2 lands, its topics file) plus every matched
// record's path. It refuses an empty frozen root and a target that is,
// contains or resolves onto the live record (freezeTargetGuard), and any
// source that is not under docs/adr, not a regular file, or resolves outside
// the live docs/adr, all before anything is written. The new tree is written
// to a temp dir beside the target and swapped in, so stale files are removed.
// It returns the sorted written repo-relative paths, and then re-runs
// CheckDecisionRecordTripwire, returning its error: a freeze is never reported
// done unless it is selection-equivalent.
func FreezeDecisionRecord(corpusDir, liveRoot, frozenRoot string) ([]string, error) {
	return freezeDecisionRecordWith(corpusDir, liveRoot, frozenRoot, CheckDecisionRecordTripwire)
}

func freezeDecisionRecordWith(corpusDir, liveRoot, frozenRoot string, verifyFn func(corpusDir, liveRoot, frozenRoot string) error) ([]string, error) {
	if frozenRoot == "" {
		return nil, fmt.Errorf("%w: the frozen root is empty", errFreezeTarget)
	}
	// The guard resolves live and frozen roots once against the physical cwd
	// so every later read, write and verification uses the exact paths checked.
	liveR, liveADRR, frozenAbs, err := freezeTargetGuard(liveRoot, frozenRoot)
	if err != nil {
		return nil, err
	}
	if err := checkFreezeTargetContents(frozenAbs); err != nil {
		return nil, err
	}
	cases, err := LoadPersonaCatchCorpus(corpusDir, liveR, ArmArchitect)
	if err != nil {
		return nil, fmt.Errorf("agenteval: freeze decision record: %w", err)
	}
	rec := &recordingFetcher{inner: personaFSFetcher{root: liveR}, seen: map[string]bool{}}
	for _, c := range cases {
		sel, err := assembleArchitectRecordWith(c, rec)
		if err != nil {
			return nil, fmt.Errorf("agenteval: freeze decision record: case %q: assemble over the live tree: %w", c.Name, err)
		}
		for _, sec := range selectionSections(sel) {
			for _, e := range sec.entries {
				rec.seen[e.m.Record.Path] = true
			}
		}
	}
	paths := make([]string, 0, len(rec.seen))
	for p := range rec.seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	contents := make(map[string][]byte, len(paths))
	for _, p := range paths {
		if _, ok := strings.CutPrefix(p, frozenRecordADRDir+"/"); !ok {
			return nil, fmt.Errorf("%w: %s is not under %s/, the only directory the frozen tree holds", errFreezeSource, p, frozenRecordADRDir)
		}
		resolved, err := filepath.EvalSymlinks(filepath.Join(liveR, filepath.FromSlash(p)))
		if err != nil {
			return nil, fmt.Errorf("agenteval: freeze decision record: source %s: %w", p, err)
		}
		info, err := os.Lstat(resolved)
		if err != nil {
			return nil, fmt.Errorf("agenteval: freeze decision record: source %s: %w", p, err)
		}
		if !info.Mode().IsRegular() || !pathWithin(resolved, liveADRR) {
			return nil, fmt.Errorf("%w: source %s resolves to %s, outside the live docs/adr %s or not a regular file: refusing to freeze it", errFreezeSource, p, resolved, liveADRR)
		}
		b, err := os.ReadFile(resolved)
		if err != nil {
			return nil, fmt.Errorf("agenteval: freeze decision record: source %s: %w", p, err)
		}
		contents[p] = b
	}
	if err := swapFrozenADR(frozenAbs, contents); err != nil {
		return nil, err
	}
	if err := verifyFn(corpusDir, liveR, frozenAbs); err != nil {
		return paths, fmt.Errorf("agenteval: freeze decision record: the written tree is not selection-equivalent: %w", err)
	}
	return paths, nil
}

// swapFrozenADR writes contents (repo-relative docs/adr/... paths) into a temp
// dir beside <frozenRoot>/docs/adr and swaps it in for that directory.
func swapFrozenADR(frozenRoot string, contents map[string][]byte) error {
	return swapFrozenADRWith(frozenRoot, contents, os.Rename)
}

func swapFrozenADRWith(frozenRoot string, contents map[string][]byte, renameFn func(oldpath, newpath string) error) error {
	target := filepath.Join(frozenRoot, filepath.FromSlash(frozenRecordADRDir))
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("agenteval: freeze decision record: %w", err)
	}
	tmp, err := os.MkdirTemp(parent, ".adr-freeze-")
	if err != nil {
		return fmt.Errorf("agenteval: freeze decision record: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := os.Chmod(tmp, 0o755); err != nil {
		return fmt.Errorf("agenteval: freeze decision record: %w", err)
	}
	for p, b := range contents {
		rel := strings.TrimPrefix(p, frozenRecordADRDir+"/")
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("agenteval: freeze decision record: %w", err)
		}
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			return fmt.Errorf("agenteval: freeze decision record: %w", err)
		}
	}
	old := tmp + ".old"
	hadOld := false
	if _, err := os.Lstat(target); err == nil {
		if err := renameFn(target, old); err != nil {
			return fmt.Errorf("agenteval: freeze decision record: move the previous tree aside: %w", err)
		}
		hadOld = true
	}
	if err := renameFn(tmp, target); err != nil {
		if hadOld {
			_ = os.Rename(old, target)
		}
		return fmt.Errorf("agenteval: freeze decision record: swap in the new tree: %w", err)
	}
	if hadOld {
		if err := os.RemoveAll(old); err != nil {
			return fmt.Errorf("agenteval: freeze decision record: remove the previous tree: %w", err)
		}
	}
	return nil
}
