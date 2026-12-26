package adrclause

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

// FileState distinguishes missing evidence from a failed read or parse.
type FileState string

// Fetch and decode outcomes for one pinned file.
const (
	// Absent records ErrMissingDocument, including inaccessible or nil
	// fetch results. It establishes neither inactivity nor coverage.
	Absent     FileState = "absent"
	Unreadable FileState = "unreadable"
	Empty      FileState = "empty"
	Malformed  FileState = "malformed"
	Available  FileState = "available"
)

// File retains the bytes even when decoding fails.
type File struct {
	Path   string
	State  FileState
	Raw    []byte
	Detail string
}

// Archive keeps the index order and independently resolved records.
type Archive struct {
	repo     forge.RepoRef
	Index    File
	Revision string
	Order    []string
	Records  map[string]*Record
	Findings []Finding
}

// Record keeps the copies separate. Status is the corroborated status, never
// simply the index label. Valid covers local structure, not coverage or trust.
type Record struct {
	Index, Front     decisionrecord.Record
	Source, Sidecar  File
	Issue            string
	Region           []byte
	RegionSHA256     string
	Decision, Status decisionrecord.Status
	Observations     []Observation
	Metadata         MetadataState
	Entries          []MetadataEntry
	Declaration      *Declaration
	Selectors        map[string]Selection
	Valid            bool
	Findings         []Finding
}

// Load reads the named index and every record and declaration at one commit.
// The request supplies the repository, credentials, commit and index path.
// A branch is never resolved, even if resolver has a branch reader.
func Load(ctx context.Context, resolver repodoc.Resolver, req repodoc.Request) Archive {
	req.Declaration.Base = repodoc.BaseSourceRunAdmission
	files := make(map[string]File)
	fetch := func(name string) File {
		if f, ok := files[name]; ok {
			return f
		}
		if err := ctx.Err(); err != nil {
			return File{Path: name, State: Unreadable, Detail: err.Error()}
		}
		req.Declaration.Path = name
		doc, err := resolver.Fetch(ctx, req)
		f := File{Path: name, State: Available}
		switch {
		case errors.Is(err, repodoc.ErrMissingDocument):
			f.State, f.Detail = Absent, err.Error()
		case err != nil:
			f.State, f.Detail = Unreadable, err.Error()
		default:
			req.BaseRef = doc.Commit
			f.Raw = bytes.Clone(doc.Content)
			if len(f.Raw) == 0 {
				f.State, f.Detail = Empty, "empty file"
			}
		}
		files[name] = f
		return f
	}
	index := fetch(req.Declaration.Path)
	a := Archive{repo: req.Repo, Index: index, Revision: req.BaseRef, Records: make(map[string]*Record)}
	var idx *decisionrecord.Index
	if a.Index.State == Available {
		var err error
		idx, err = parseArchiveIndex(a.Index.Raw)
		if err != nil {
			a.Index.State, a.Index.Detail = Malformed, err.Error()
		}
	}
	if a.Index.State != Available {
		a.Findings = []Finding{fileFinding("", "index", a.Index)}
		return a
	}
	for _, item := range idx.Records {
		name := path.Join(path.Dir(a.Index.Path), "clauses", strings.TrimPrefix(item.ID, "ADR-")+".json")
		r := &Record{Index: item, Source: fetch(item.Path), Sidecar: fetch(name), Valid: true,
			Status: decisionrecord.StatusUnknown, Decision: decisionrecord.StatusUnknown, Metadata: Unavailable}
		if err := ctx.Err(); err != nil {
			a.Findings = append(a.Findings, fileFinding("", "archive", File{Path: a.Index.Path, State: Unreadable, Detail: err.Error()}))
			break
		}
		a.Order = append(a.Order, item.ID)
		a.Records[item.ID] = r
		sections := r.readSource()
		r.readDeclaration(a.Revision, sections)
	}
	return a
}

// ParseIndex checks paths and link semantics but permits case-folded keys,
// duplicate names and missing lists. Check the wire shape on the same bytes.
func parseArchiveIndex(raw []byte) (*decisionrecord.Index, error) {
	var wire decisionrecord.Index
	lists := json.UnmarshalFunc(func(b []byte, dst *[]string) error {
		if bytes.Equal(b, []byte("null")) {
			return errors.New("null index list")
		}
		return json.Unmarshal(b, dst)
	})
	if err := json.Unmarshal(raw, &wire, json.RejectUnknownMembers(true), json.WithUnmarshalers(lists)); err != nil {
		return nil, err
	}
	if len(wire.Records) == 0 {
		return nil, errors.New("index requires nonempty records")
	}
	for _, r := range wire.Records {
		if !validText(r.Title) || r.Supersedes == nil || r.SupersededBy == nil || r.AppliesTo == nil {
			return nil, fmt.Errorf("%s: missing title or required index list", r.ID)
		}
	}
	return decisionrecord.ParseIndex(raw)
}

func fileFinding(id, field string, f File) Finding {
	return Finding{RecordID: id, Field: field, Detail: f.Path + ": " + f.Detail,
		Markers: Markers{Incomplete: ReasonSet{{field + "_" + string(f.State), f.Path}: {}}}}
}

func (r *Record) readDeclaration(revision string, sections []section) {
	if r.Sidecar.State == Available {
		d, err := ParseDeclaration(r.Sidecar.Raw)
		switch {
		case err != nil:
			r.Sidecar.State, r.Sidecar.Detail = Malformed, err.Error()
		case d.ADRID != r.Index.ID:
			r.Sidecar.State, r.Sidecar.Detail = Malformed, "adr_id mismatch: "+d.ADRID
		default:
			r.Declaration = d
			r.selectClauses(revision, sections)
			return
		}
	}
	r.Findings = append(r.Findings, fileFinding(r.Index.ID, "declaration", r.Sidecar))
	if r.Sidecar.State != Absent {
		r.Valid = false
	}
}
