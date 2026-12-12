package server

// run_lineage_audit_redact.go projects run LINEAGE ids out of audit payloads
// at READ time (E116.48 / #6201, slice 1). Audit rows stay append-only: the
// projection rewrites only the response COPY on the non-chain run feed
// (GET /v0/runs/{run_id}/audit without chain=true) and the global feed
// (GET /v0/audit, the read behind the MCP recent_audit), never a stored row.
//
// The rule, PER ENTRY (D108 R2: nothing depends on another row of the page,
// so a category filter or a page boundary cannot change an entry's answer),
// through ONE request's runLineageViewer (one memoized RunRepo.GetRun per
// distinct id per response) and its single helper, resolveLineage:
//
//   - FAIL CLOSED (approval condition C2): a run-anchored entry whose run
//     cannot be loaded, whose ancestor walk meets a read error at ANY hop
//     (run.ErrNotFound excepted: a deleted ancestor is a terminal hidden
//     link) or still has a frontier at auditLineageMaxHops, whose payload
//     cannot be decoded or re-marshalled, or one of whose lineage-key
//     ids is unverifiable, gets the fixed auditLineageEnvelope. That
//     holds whatever the payload names (no uuid at all included).
//   - A LINEAGE KEY (auditLineageKeys, matched case-insensitively) keeps a
//     run id value only when the viewer admits THAT id, the entry's own run
//     included (C3: a tenanted root's own lineage delay_key follows
//     direct-GET visibility on the global feed). A rejected exact-uuid value
//     is dropped and replaced by `<key>_redacted: true`; a rejected uuid
//     inside a longer string (a delay_key "lineage:<id>") is replaced by
//     redactedRunToken. A delay_key that is not "lineage:<id>" (the
//     "campaign:<campaign id>" form) is verbatim and never looked up.
//   - PROSE (a string that is not exactly one uuid) is projected through
//     projectText: every foreign uuid is kept only when the viewer admits it
//     as a run (a deleted parent's id therefore redacts even when the
//     entry's run no longer links it), with projectText's bounds (an
//     unverifiable id, or too many ids, redacts every foreign uuid of that
//     string). A non-run uuid in prose (a stage or concern id) therefore
//     reads as redactedRunToken on these feeds; chain=true keeps it.
//   - An exact-uuid value under any other key, a slice element and a map key
//     are redacted when they name one of the entry run's hidden ancestors or
//     a lineage-key value this entry rejected.
//
// A payload with no uuid substring keeps its stored bytes after the entry's
// run load and ancestor walk, and a payload with nothing to redact keeps its
// stored bytes. A projected payload no longer hashes to its entry_hash: hash
// verification reads the complete feeds (chain=true, the JSON export
// GET /v0/audit/export), which this projection does not touch.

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
// (never the repository's entries) through viewer, one entry at a time.
func projectAuditLineage(viewer *runLineageViewer, items []auditEntryResponse) {
	for i := range items {
		items[i].Payload = viewer.projectAuditPayload(items[i].RunID, items[i].Payload)
	}
}

// projectAuditPayload is ONE entry's projection (see the file comment).
func (v *runLineageViewer) projectAuditPayload(runID *uuid.UUID, payload json.RawMessage) json.RawMessage {
	self := auditRowRun(runID)
	hidden := map[uuid.UUID]bool{}
	if runID != nil && !v.collectHiddenAncestors(self, hidden) {
		return auditLineageEnvelope
	}
	if !runIDPattern.Match(payload) {
		return payload
	}
	doc, ok := decodeAuditPayload(payload)
	if !ok {
		return auditLineageEnvelope
	}
	p := &auditLineageProjector{v: v, self: self, hidden: hidden}
	p.collectLineageValues(doc)
	if p.unverifiable {
		return auditLineageEnvelope
	}
	out, changed := p.walk(doc)
	if p.unverifiable {
		return auditLineageEnvelope
	}
	if !changed {
		return payload
	}
	raw, err := auditLineageMarshal(out)
	if err != nil {
		return auditLineageEnvelope
	}
	return raw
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

// collectHiddenAncestors walks runID's lineage (decomposed_from and
// parent_run_id, transitively) through resolveLineage and adds every
// ancestor the viewer does not admit to hidden. It keeps walking past a
// hidden ancestor whose row loaded; a deleted ancestor (run.ErrNotFound) is
// a terminal hidden link. It reports false (the entry's lineage is
// unverifiable, C2 / D108 R2) when runID itself cannot be loaded, when ANY
// ancestor read fails with another error, and when ancestors remain
// unexplored at auditLineageMaxHops.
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
	for hop := 0; len(frontier) > 0; hop++ {
		if hop >= auditLineageMaxHops {
			return false
		}
		next := frontier
		frontier = nil
		for _, id := range next {
			switch v.resolveLineage(id) {
			case lineageVisible:
			case lineageHidden:
				hidden[id] = true
			case lineageDeleted:
				hidden[id] = true
				continue
			default:
				return false
			}
			r, _ := v.load(id)
			push(r.DecomposedFrom)
			push(r.ParentRunID)
		}
	}
	return true
}

// auditLineageProjector carries one entry's projection state.
type auditLineageProjector struct {
	v      *runLineageViewer
	self   uuid.UUID
	hidden map[uuid.UUID]bool
	// unverifiable is set when a lineage-key or prose id could not be
	// resolved; the entry then gets the envelope.
	unverifiable bool
}

// lineageKeyValue reports whether key k holding string s is a lineage value
// to project: any auditLineageKeys key, except a delay_key that is not the
// "lineage:<run id>" form (a "campaign:<id>" key names no run, D108 R1).
func lineageKeyValue(k, s string) bool {
	lk := strings.ToLower(k)
	if !auditLineageKeys[lk] {
		return false
	}
	return lk != "delay_key" || strings.HasPrefix(s, holdDelayKeyLineagePrefix)
}

// isLineageKey reports whether k is an auditLineageKeys key.
func isLineageKey(k string) bool { return auditLineageKeys[strings.ToLower(k)] }

// collectLineageValues adds every lineage-key uuid the viewer does not admit
// (the entry's own run included, C3) to hidden; an unverifiable one marks
// the entry unverifiable.
func (p *auditLineageProjector) collectLineageValues(node any) {
	switch n := node.(type) {
	case map[string]any:
		for k, val := range n {
			if s, ok := val.(string); ok && isLineageKey(k) {
				if !lineageKeyValue(k, s) {
					continue
				}
				for _, m := range runIDPattern.FindAllString(s, -1) {
					id, err := uuid.Parse(m)
					if err != nil {
						continue
					}
					switch p.v.resolveLineage(id) {
					case lineageVisible:
					case lineageUnverifiable:
						p.unverifiable = true
					default:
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

// hides reports whether id is hidden on this entry. A lineage-key value of
// the entry's own run is in hidden only when the viewer rejected it, so no
// self exemption is needed.
func (p *auditLineageProjector) hides(id uuid.UUID) bool {
	return p.hidden[id]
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

// projectProse projects a string that is not exactly one uuid: hidden ids
// first, then projectText's value rule on every remaining foreign uuid
// (bounded; an unverifiable id redacts every foreign uuid of the string).
func (p *auditLineageProjector) projectProse(s string) (string, bool) {
	out, changed := p.redactString(s)
	out2, c2 := p.v.projectTextChanged(out, p.self)
	return out2, changed || c2
}

// projectString projects one string value under key k ("" for a slice
// element): a lineage value through hidden (its ids were judged by
// collectLineageValues), a verbatim non-lineage delay_key, a whole-uuid value
// through hidden, and prose through projectProse.
func (p *auditLineageProjector) projectString(k, s string) (string, bool) {
	if k != "" && isLineageKey(k) {
		if !lineageKeyValue(k, s) {
			return s, false
		}
		return p.redactString(s)
	}
	if len(s) == 36 {
		if _, err := uuid.Parse(s); err == nil {
			return p.redactString(s)
		}
	}
	return p.projectProse(s)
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
			if s, ok := val.(string); ok {
				if p.isHidden(s) && (!isLineageKey(k) || lineageKeyValue(k, s)) {
					out[k+"_redacted"] = true
					changed = true
					continue
				}
				ns, c := p.projectString(k, s)
				changed = changed || c
				if _, exists := out[k]; !exists {
					out[k] = ns
				}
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
			if s, ok := el.(string); ok {
				if p.isHidden(s) {
					out[i] = redactedRunToken
					changed = true
					continue
				}
				ns, c := p.projectString("", s)
				out[i] = ns
				changed = changed || c
				continue
			}
			nv, c := p.walk(el)
			out[i] = nv
			changed = changed || c
		}
		return out, changed
	case string:
		return p.projectString("", n)
	default:
		return node, false
	}
}
