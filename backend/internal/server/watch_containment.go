package server

// watch_containment.go is the ADR-151 D3 containment of the watch status read
// (#5716): every untrusted-origin text field of the response is returned only
// inside a per-purpose <<<BEGIN/END UNTRUSTED WATCH TEXT>>> envelope, the
// ADR-081 rule 5 untrusted-text envelope family (backend/internal/prompt keeps
// the sibling pairs: ISSUE TEXT, OBLIGATION TEXT, VERIFY OUTPUT and so on).
// backend/internal/agenteval/injection_test.go holds the byte-exact drift copy
// of the delimiter pair.
//
// The inventory is watchUntrustedFieldPaths, one json path per field. The
// containment walks each path over the response, so the list IS the contract:
// a field missing from it is returned raw. The test
// TestWatchContainment_EveryStringFieldClassified fails on a string field of
// the response family that is neither in the inventory nor in its reviewed
// list of server-derived fields.
//
// CONTAIN BY COPY. composeWatchStatus shares pointers and slices with the
// stores and between sections (one dispatch-hold payload backs a run's
// dispatch_hold and the stranded candidate; amendment path slices can back
// both pending_amendments blocks). The walker therefore replaces every slice
// and pointer target on a path with a copy BEFORE it rewrites a value, so the
// stores and every other response field keep their raw values and no value is
// enveloped twice.

import (
	"reflect"
	"strings"
)

// The watch text delimiter pair. Each envelope holds one value.
const (
	watchUntrustedTextBegin = "<<<BEGIN UNTRUSTED WATCH TEXT>>>"
	watchUntrustedTextEnd   = "<<<END UNTRUSTED WATCH TEXT>>>"
)

// watchLineSeparators collapses U+2028 LINE SEPARATOR and U+2029 PARAGRAPH
// SEPARATOR, which unicode.IsControl does not cover, so the body cannot open
// a new line on a renderer that honours them.
var watchLineSeparators = strings.NewReplacer(" ", " ", " ", " ")

// watchEnvelope returns s inside one watch text envelope: BEGIN, a "| "
// prefixed single-line body, END as the last line. The body is
// structure-neutralized (the server's run-splitting, control-collapsing
// neutralizer, then the line separators), so it can neither forge either
// delimiter nor start a new line. Every word of s is kept. "" stays "", so an
// omitempty field stays absent.
func watchEnvelope(s string) string {
	if s == "" {
		return ""
	}
	body := watchLineSeparators.Replace(neutralizeUntrustedFixupText(s))
	return watchUntrustedTextBegin + "\n| " + body + "\n" + watchUntrustedTextEnd
}

// watchUntrustedFieldPaths is the watch status read's untrusted text
// inventory, in json-tag notation: "." descends into a field (pointers and
// embedded structs are transparent) and "[]" visits every element of a slice.
// Each leaf is a string or *string. Every entry is text a forge, an agent, a
// dispatcher or an operator's free-text input wrote; ids, closed enums,
// server-constant prose, timestamps and validated codes are not listed.
//
// Notes on the inventory (E10(d)): the campaign hotfix hold
// (campaigns[].dispatch_hold, dispatchHoldPayload) carries no reason field,
// so only the run holds are listed; the awaiting block's reason
// (campaign_item_awaiting.go) is a closed server vocabulary set through
// setAwaitingReason, and campaigns.go's next-action detail is server-constant
// text that the watch read does not carry, so neither is listed. The
// campaign's operator_agent is caller-written delegation JSON whose string
// members are not grammar-bounded and which an envelope cannot be applied
// inside, so composeCampaign omits it from the watch read instead.
var watchUntrustedFieldPaths = []string{
	// Top-level pending scope amendments.
	"pending_amendments[].reason",
	"pending_amendments[].decision_reason",
	"pending_amendments[].paths[].path",
	// Each campaign's pending scope amendments.
	"campaigns[].pending_amendments.items[].amendment.reason",
	"campaigns[].pending_amendments.items[].amendment.decision_reason",
	"campaigns[].pending_amendments.items[].amendment.paths[].path",
	// The campaign row: working_dir is caller-written at campaign create
	// and checked only for being absolute, so it can carry any text.
	"campaigns[].campaign.working_dir",
	// Campaign items.
	"campaigns[].items[].expedite_reason",
	"campaigns[].items[].awaiting.dispatch_hold.reason",
	"campaigns[].items[].awaiting.dispatch_hold.evidence_paths[]",
	"campaigns[].items[].awaiting.dispatch_hold.until_merged[].ref",
	"campaigns[].items[].awaiting.dispatch_hold.until_merged[].reason",
	"campaigns[].items[].awaiting.dispatch_hold.until_merged_unsatisfiable[].ref",
	"campaigns[].items[].awaiting.dispatch_hold.until_merged_unsatisfiable[].reason",
	"campaigns[].items[].awaiting.host_dispatcher.refusal_detail",
	// Live runs.
	"runs[].dispatch_hold.reason",
	"runs[].dispatch_hold.evidence_paths[]",
	"runs[].dispatch_hold.until_merged[].ref",
	"runs[].dispatch_hold.until_merged[].reason",
	"runs[].dispatch_hold.until_merged_unsatisfiable[].ref",
	"runs[].dispatch_hold.until_merged_unsatisfiable[].reason",
	// Host-dispatcher heartbeats.
	"host_dispatchers[].run_refusals[].detail",
	// Merge queue.
	"merge_queue[].entries[].yield_detail",
	"merge_queue[].entries[].dispatch_claim.reason",
	"merge_queue[].head_of_line.yield_detail",
	"merge_queue[].ejections[].reason",
	"merge_queue[].ejections[].forge_detail",
	// Merge-queue merge_refusal (#5683): copied from the recorded overlap
	// refusal; issue_ref and paths are recorded free text.
	"merge_queue[].entries[].merge_refusal.blocking[].issue_ref",
	"merge_queue[].entries[].merge_refusal.blocking[].paths[]",
	"merge_queue[].head_of_line.merge_refusal.blocking[].issue_ref",
	"merge_queue[].head_of_line.merge_refusal.blocking[].paths[]",
	// Cross-campaign overlap (#6187): shared paths come from agent-authored
	// plans, approval add_scope_files and amendment paths.
	"cross_campaign_overlap.pairs[].paths[]",
}

// containWatchStatus envelopes every inventoried field of resp. resp's own
// fields are rewritten (it is the per-request response); every slice and
// pointer target beneath them is copied first (CONTAIN BY COPY above).
func containWatchStatus(resp *watchStatusResponse) {
	if resp == nil {
		return
	}
	root := reflect.ValueOf(resp).Elem()
	for _, path := range watchUntrustedFieldPaths {
		watchContainPath(root, strings.Split(path, "."))
	}
}

// watchContainPath envelopes the string or *string leaf at segs under v (a
// settable value). A nil pointer or slice, or a path that does not resolve,
// is left unchanged; TestWatchContainment_EveryInventoryPathResolves pins
// resolution.
func watchContainPath(v reflect.Value, segs []string) {
	v, ok := watchCloneThroughPointers(v)
	if !ok {
		return
	}
	if len(segs) == 0 {
		if v.Kind() == reflect.String {
			v.SetString(watchEnvelope(v.String()))
		}
		return
	}
	if v.Kind() != reflect.Struct {
		return
	}
	name, each := strings.CutSuffix(segs[0], "[]")
	index, ok := watchJSONFieldIndex(v.Type(), name)
	if !ok {
		return
	}
	f := v.FieldByIndex(index)
	if !each {
		watchContainPath(f, segs[1:])
		return
	}
	f, ok = watchCloneThroughPointers(f)
	if !ok || f.Kind() != reflect.Slice || f.IsNil() {
		return
	}
	clone := reflect.MakeSlice(f.Type(), f.Len(), f.Len())
	reflect.Copy(clone, f)
	f.Set(clone)
	for i := range clone.Len() {
		watchContainPath(clone.Index(i), segs[1:])
	}
}

// watchCloneThroughPointers replaces every pointer at v with a pointer to a
// copy of its target and returns the target; false on a nil pointer.
func watchCloneThroughPointers(v reflect.Value) (reflect.Value, bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		clone := reflect.New(v.Type().Elem())
		clone.Elem().Set(v.Elem())
		v.Set(clone)
		v = clone.Elem()
	}
	return v, true
}

// watchJSONFieldIndex finds the field of struct type t whose json name is
// name, searching value-embedded structs the way encoding/json promotes
// them. An embedded POINTER is not searched: the walker would have to clone
// it through an unexported field, so the resolution test refuses such a path.
func watchJSONFieldIndex(t reflect.Type, name string) ([]int, bool) {
	for i := range t.NumField() {
		sf := t.Field(i)
		tag, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if tag == "-" {
			continue
		}
		if sf.Anonymous && tag == "" {
			if sf.Type.Kind() != reflect.Struct {
				continue
			}
			if sub, ok := watchJSONFieldIndex(sf.Type, name); ok {
				return append([]int{i}, sub...), true
			}
			continue
		}
		if tag == name {
			return []int{i}, true
		}
	}
	return nil, false
}
