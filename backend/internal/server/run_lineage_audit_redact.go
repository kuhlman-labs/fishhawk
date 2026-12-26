package server

// run_lineage_audit_redact.go projects run LINEAGE ids out of audit payloads
// at READ time (E116.48 / #6201, slice 1). Audit rows stay append-only: the
// projection rewrites only the response COPY on the non-chain run feed
// (GET /v0/runs/{run_id}/audit without chain=true) and the global feed
// (GET /v0/audit, the read behind the MCP recent_audit), never a stored row.
//
// The rule, through ONE request's runLineageViewer (one memoized
// RunRepo.GetRun per distinct id per response) and its single helper,
// resolveLineage. Hidden-id CONFIDENTIALITY is PER ENTRY and never
// page-dependent (D108 R2): no hidden id's redaction depends on another row
// of the page, so a category filter or a page boundary cannot reveal one.
// RETENTION of a visible non-ancestor run id in text is budget-dependent
// (D108 F5): text lookups share the response's lineageTextMaxLoads budget,
// and once it is spent an unmemoized id is unverifiable, so it redacts
// (over-redaction). Exhaustion always redacts and never reveals.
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
//     reads as redactedRunToken on these feeds; chain=true keeps it. The
//     canonical inspection ref at the end of a pull_request_failed reason
//     repeats the row's visible IDs and is handled separately from prose.
//   - A BARE uuid value under a FREE-TEXT key (auditFreeTextKey: reason,
//     detail, message, note, error, summary, ...; a slice element under that
//     key; a top-level value) takes the same value-checked path as prose
//     (D108 F3: a reason that is only a deleted parent's id). A bare uuid
//     under any other key is a server-authored identifier field (stage_id,
//     run_id, duplicate_of, concern_ids, ...): it and every map key are
//     redacted when they name one of the entry run's hidden ancestors or a
//     lineage-key value this entry rejected, so audit consumers still
//     correlate runs, stages and concerns by id.
//
// Every non-empty payload is DECODED first (D108 F4): an undecodable one,
// uuid-free or not, gets the envelope. A decodable payload with no uuid
// substring keeps its stored bytes after the entry's run load and ancestor
// walk, and a payload with nothing to redact keeps its stored bytes. A projected payload no longer hashes to its entry_hash: hash
// verification reads the complete feeds (chain=true, the JSON export
// GET /v0/audit/export), which this projection does not touch.

import (
	"bytes"
	"encoding/json"
	"regexp"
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
		items[i].Payload = viewer.projectAuditPayload(&items[i])
	}
}

// projectAuditPayload is ONE entry's projection (see the file comment).
func (v *runLineageViewer) projectAuditPayload(row *auditEntryResponse) json.RawMessage {
	runID, payload := row.RunID, row.Payload
	self := auditRowRun(runID)
	hidden := map[uuid.UUID]bool{}
	if runID != nil && !v.collectHiddenAncestors(self, hidden) {
		return auditLineageEnvelope
	}
	if len(payload) == 0 {
		return payload
	}
	// Decode BEFORE the uuid shortcut (D108 F4): any undecodable payload,
	// uuid-free or not, gets the envelope.
	doc, ok := decodeAuditPayload(payload)
	if !ok {
		return auditLineageEnvelope
	}
	if !runIDPattern.Match(payload) {
		return payload
	}
	p := &auditLineageProjector{v: v, self: self, hidden: hidden}
	p.collectLineageValues(doc)
	if p.unverifiable {
		return auditLineageEnvelope
	}
	out, changed := p.walk(row, doc)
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

// projectString projects one string value under key k (a slice element
// carries its parent key; "" at the top level): a lineage value through
// hidden (its ids were judged by collectLineageValues), a verbatim
// non-lineage delay_key, a whole-uuid value under an identifier key (not
// auditFreeTextKey) through hidden, and EVERY other string, a bare uuid
// under a free-text key included (D108 F3: a reason that is only a deleted
// parent's uuid), through projectProse's value check.
func (p *auditLineageProjector) projectString(k, s string) (string, bool) {
	if k != "" && isLineageKey(k) {
		if !lineageKeyValue(k, s) {
			return s, false
		}
		return p.redactString(s)
	}
	if len(s) == 36 && !auditFreeTextKey(k) {
		if _, err := uuid.Parse(s); err == nil {
			return p.redactString(s)
		}
	}
	return p.projectProse(s)
}

// auditFreeTextWords name the payload keys that carry FREE TEXT (lower case,
// singular): a key equal to one, or ending in "_" plus one, optionally
// plural ("decision_reason", "details").
var auditFreeTextWords = []string{
	"reason", "detail", "message", "note", "error", "summary",
	"description", "comment", "text", "rationale", "explanation", "hint",
}

// auditFreeTextKey reports whether a bare uuid under k is free text that
// takes projectProse's value check (D108 F3). "" (a top-level value, or an
// element of a slice under a lineage key) is free text. Every other key is
// an identifier field (stage_id, run_id, duplicate_of, ...) whose bare uuid
// keeps the hidden-set rule.
func auditFreeTextKey(k string) bool {
	lk := strings.TrimSuffix(strings.ToLower(k), "s")
	if lk == "" {
		return true
	}
	for _, w := range auditFreeTextWords {
		if lk == w || strings.HasSuffix(lk, "_"+w) {
			return true
		}
	}
	return false
}

var auditInspectionHead = regexp.MustCompile(`; inspection-only verify head [0-9a-f]{40}$`)
var planDefectJSONEscape = regexp.MustCompile(`\\(?:u[0-9a-fA-F]{4}|.)`)

// walk projects the decoded payload. Only the top-level failure reason can
// end in the runner's inspection clause (#5596). Match the exact ref built
// from the response row, never IDs claimed by the payload.
func (p *auditLineageProjector) walk(row *auditEntryResponse, node any) (any, bool) {
	if row.Category == categoryPlanDefect {
		obj, _ := node.(map[string]any)
		if report, ok := obj["untrusted_report"].(string); ok {
			// Keep one prose budget for the whole block. A JSON escape's
			// trailing hex digits must never become part of a UUID match.
			// Containment escapes every NUL, so a literal NUL is unambiguous.
			protected := planDefectJSONEscape.ReplaceAllString(report, "$0\x00")
			text, redacted := p.projectProse(protected)
			delete(obj, "untrusted_report")
			out, changed := p.walkKeyed("", obj)
			projected, _ := out.(map[string]any)
			projected["untrusted_report"] = strings.ReplaceAll(text, "\x00", "")
			return projected, changed || redacted
		}
	}
	if row.Category == "pull_request_failed" && row.RunID != nil && row.StageID != nil {
		obj, _ := node.(map[string]any)
		reason, _ := obj["reason"].(string)
		ref := " pinned at refs/fishhawk/checkpoints/" + row.RunID.String() + "/" + row.StageID.String() + "-verify"
		if prefix, ok := strings.CutSuffix(reason, ref); ok && auditInspectionHead.MatchString(prefix) {
			delete(obj, "reason")
			out, changed := p.walkKeyed("", obj)
			text, redacted := p.projectProse(prefix)
			projected, _ := out.(map[string]any) // walkKeyed preserves the map type.
			projected["reason"] = text + ref
			return projected, changed || redacted
		}
	}
	return p.walkKeyed("", node)
}

// walkKeyed is walk for a node held under key k: a slice's string elements
// are projected under k (D108 F3).
func (p *auditLineageProjector) walkKeyed(k string, node any) (any, bool) {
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
			nv, c := p.walkKeyed(k, val)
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
		// An element of a slice under a lineage key was not judged by
		// collectLineageValues: it takes the value check (key "").
		ek := k
		if isLineageKey(k) {
			ek = ""
		}
		for i, el := range n {
			if s, ok := el.(string); ok {
				if p.isHidden(s) {
					out[i] = redactedRunToken
					changed = true
					continue
				}
				ns, c := p.projectString(ek, s)
				out[i] = ns
				changed = changed || c
				continue
			}
			nv, c := p.walkKeyed(ek, el)
			out[i] = nv
			changed = changed || c
		}
		return out, changed
	case string:
		return p.projectString(k, n)
	default:
		return node, false
	}
}
