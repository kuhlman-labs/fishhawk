package server

// run_lineage_audit_redact.go projects run LINEAGE ids out of audit payloads
// at READ time (E116.48 / #6201, slice 1). Audit rows stay append-only: the
// projection rewrites only the response COPY on the non-chain run feed
// (GET /v0/runs/{run_id}/audit without chain=true) and the global feed
// (GET /v0/audit, the read behind the MCP recent_audit), never a stored row.
//
// The rule, per payload, through ONE request's runLineageViewer (one memoized
// RunRepo.GetRun per distinct id per response):
//
//   - A LINEAGE KEY (auditLineageKeys, matched case-insensitively) keeps a
//     run id value only when the viewer admits THAT id (value based, so a
//     deleted parent, a grand-ancestor or a root id is judged on its own
//     visibility, not on the row's current links, which go NULL on parent
//     deletion). A rejected exact-uuid value is dropped and replaced by
//     `<key>_redacted: true` (plan_reused_from.parent_run_id becomes
//     parent_run_id_redacted: true); a rejected uuid inside a longer string
//     (a delay_key "lineage:<id>") is replaced by redactedRunToken.
//   - Every OTHER string replaces each occurrence (either case) of a hidden
//     ancestor of a row's run, or of a hidden lineage-key value anywhere on the
//     page (lineage-key values on every row of the response), with
//     redactedRunToken; a slice element or a whole value equal
//     to one is redacted the same way, and a map key containing one is
//     dropped.
//   - FAIL CLOSED (approval condition C2): when the row's run cannot be
//     loaded, or a payload holding a candidate id cannot be decoded or
//     re-marshalled, the payload is replaced by the fixed auditLineageEnvelope.
//     The original payload is never returned on those paths.
//
// A payload naming no run id other than the row's own run is returned
// untouched with no read and no decode, and a payload with nothing to redact
// keeps its stored bytes. A projected payload no longer hashes to its
// entry_hash: hash verification reads the complete feeds (chain=true, the
// JSON export GET /v0/audit/export), which this projection does not touch.

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
)

// auditLineageEnvelope replaces a payload whose lineage could not be
// verified (C2). Fixed bytes: it carries nothing from the stored payload.
var auditLineageEnvelope = json.RawMessage(`{"redacted":true,"reason":"lineage_unverifiable"}`)

// auditLineageKeys are the payload keys that carry a run LINEAGE id (lower
// case; matched case-insensitively). Their uuid values are admitted only when
// the viewer admits that id.
var auditLineageKeys = map[string]bool{
	"parent_run_id":          true,
	"decomposed_from":        true,
	"decomposed_from_run_id": true,
	"root_run_id":            true,
	"lineage_root":           true,
	"lineage_root_run_id":    true,
	"ancestor_run_id":        true,
	"delay_key":              true,
}

// auditLineageMaxHops bounds the ancestor walk that collects the row's hidden
// ancestors (a corrupt cycle or an unbounded chain cannot spin the read).
const auditLineageMaxHops = 16

// auditLineageMarshal is the re-marshal step (a var so a test can inject
// the re-marshal failure path).
var auditLineageMarshal = json.Marshal

// projectAuditLineage rewrites items' payloads on the response copies
// (never the repository's entries) through viewer. Two passes over the page:
// the first loads each candidate row's run and decodes its payload, building
// ONE hidden set for the response (every hidden ancestor of a row's run and
// every lineage-key value the viewer rejects, on any row); the second
// projects each payload against that set, so a row's prose naming an id that
// another row on the page names under a lineage key (a deleted parent's
// provenance row) is redacted too.
func projectAuditLineage(viewer *runLineageViewer, items []auditEntryResponse) {
	hidden := map[uuid.UUID]bool{}
	docs := make([]any, len(items))
	candidate := make([]bool, len(items))
	for i := range items {
		self := auditRowRun(items[i].RunID)
		if !payloadNamesForeignRunID(items[i].Payload, self) {
			continue
		}
		if items[i].RunID != nil && !viewer.collectHiddenAncestors(self, hidden) {
			items[i].Payload = auditLineageEnvelope
			continue
		}
		doc, ok := decodeAuditPayload(items[i].Payload)
		if !ok {
			items[i].Payload = auditLineageEnvelope
			continue
		}
		(&auditLineageProjector{v: viewer, self: self, hidden: hidden}).collectLineageValues(doc)
		docs[i], candidate[i] = doc, true
	}
	for i := range items {
		if !candidate[i] {
			continue
		}
		p := &auditLineageProjector{v: viewer, self: auditRowRun(items[i].RunID), hidden: hidden}
		out, changed := p.walk(docs[i])
		if !changed {
			continue
		}
		raw, err := auditLineageMarshal(out)
		if err != nil {
			items[i].Payload = auditLineageEnvelope
			continue
		}
		items[i].Payload = raw
	}
}

// auditRowRun is the row's run id, or the zero uuid for a global-chain row.
func auditRowRun(runID *uuid.UUID) uuid.UUID {
	if runID == nil {
		return uuid.Nil
	}
	return *runID
}

// decodeAuditPayload decodes payload with exact numbers; ok is false when it
// is not exactly one JSON value.
func decodeAuditPayload(payload json.RawMessage) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, false
	}
	if dec.More() {
		return nil, false
	}
	return doc, true
}

// payloadNamesForeignRunID reports whether payload holds any uuid substring
// (either case) other than self: the only payloads that can name a lineage
// id.
func payloadNamesForeignRunID(payload json.RawMessage, self uuid.UUID) bool {
	for _, m := range runIDPattern.FindAll(payload, -1) {
		id, err := uuid.ParseBytes(m)
		if err != nil || id != self {
			return true
		}
	}
	return false
}

// collectHiddenAncestors walks runID's lineage (decomposed_from and
// parent_run_id, transitively) through the viewer memo and adds every
// ancestor the viewer does not admit to hidden. It keeps walking past a
// hidden ancestor whose row loaded. It reports false when runID itself
// cannot be loaded (C2: the row's lineage is unverifiable).
func (v *runLineageViewer) collectHiddenAncestors(runID uuid.UUID, hidden map[uuid.UUID]bool) bool {
	start, err := v.load(runID)
	if err != nil || start == nil {
		return false
	}
	seen := map[uuid.UUID]bool{runID: true}
	frontier := []uuid.UUID{}
	push := func(id *uuid.UUID) {
		if id != nil && !seen[*id] {
			seen[*id] = true
			frontier = append(frontier, *id)
		}
	}
	push(start.DecomposedFrom)
	push(start.ParentRunID)
	for hop := 0; hop < auditLineageMaxHops && len(frontier) > 0; hop++ {
		next := frontier
		frontier = nil
		for _, id := range next {
			if !v.admits(id) {
				hidden[id] = true
			}
			r, lerr := v.load(id)
			if lerr != nil || r == nil {
				continue
			}
			push(r.DecomposedFrom)
			push(r.ParentRunID)
		}
	}
	return true
}

// auditLineageProjector carries one payload's projection state.
type auditLineageProjector struct {
	v      *runLineageViewer
	self   uuid.UUID
	hidden map[uuid.UUID]bool
}

// admitsLineageID is the value rule for a lineage-key uuid: self is kept,
// any other id only when the viewer admits it.
func (p *auditLineageProjector) admitsLineageID(id uuid.UUID) bool {
	return id == p.self || p.v.admits(id)
}

// collectLineageValues adds every lineage-key uuid the viewer rejects to
// hidden.
func (p *auditLineageProjector) collectLineageValues(node any) {
	switch n := node.(type) {
	case map[string]any:
		for k, val := range n {
			if s, ok := val.(string); ok && auditLineageKeys[strings.ToLower(k)] {
				for _, m := range runIDPattern.FindAllString(s, -1) {
					if id, err := uuid.Parse(m); err == nil && !p.admitsLineageID(id) {
						p.hidden[id] = true
					}
				}
				continue
			}
			p.collectLineageValues(val)
		}
	case []any:
		for _, el := range n {
			p.collectLineageValues(el)
		}
	}
}

// hides reports whether id is hidden on this row: in the response's hidden
// set and not the row's own run.
func (p *auditLineageProjector) hides(id uuid.UUID) bool {
	return id != p.self && p.hidden[id]
}

// isHidden reports whether s is exactly a hidden id (either case).
func (p *auditLineageProjector) isHidden(s string) bool {
	if len(s) != 36 {
		return false
	}
	id, err := uuid.Parse(s)
	return err == nil && p.hides(id)
}

// redactString replaces every hidden id occurrence (either case) in s.
func (p *auditLineageProjector) redactString(s string) (string, bool) {
	if !runIDPattern.MatchString(s) {
		return s, false
	}
	changed := false
	out := runIDPattern.ReplaceAllStringFunc(s, func(m string) string {
		if id, err := uuid.Parse(m); err == nil && p.hides(id) {
			changed = true
			return redactedRunToken
		}
		return m
	})
	return out, changed
}

// walk returns node projected and whether anything changed. It builds new
// containers for every changed level, so the decoded input is the only
// thing it touches.
func (p *auditLineageProjector) walk(node any) (any, bool) {
	switch n := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		changed := false
		for k, val := range n {
			if _, kc := p.redactString(k); kc {
				changed = true
				continue
			}
			if s, ok := val.(string); ok && p.isHidden(s) {
				out[k+"_redacted"] = true
				changed = true
				continue
			}
			nv, c := p.walk(val)
			if c {
				changed = true
			}
			if _, exists := out[k]; !exists {
				out[k] = nv
			}
		}
		return out, changed
	case []any:
		out := make([]any, len(n))
		changed := false
		for i, el := range n {
			if s, ok := el.(string); ok && p.isHidden(s) {
				out[i] = redactedRunToken
				changed = true
				continue
			}
			nv, c := p.walk(el)
			out[i] = nv
			changed = changed || c
		}
		return out, changed
	case string:
		return p.redactString(n)
	default:
		return node, false
	}
}
