package server

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watch_events_docs_test.go pins the documentation of the ADR-151 D3 watch
// reads (#5716) to the code. Every expected list is DERIVED from the code's
// own tables (watchEventKinds, watchEventPayloadAllowList,
// watchUntrustedFieldPaths, the wire structs' json tags and the handler's
// constants), never hand-copied (approval condition E4). A change to any of
// them without its docs fails here, naming the sites to update:
//
//   - docs/api/v0.openapi.yaml: the watch-events path and its refusal codes;
//     the WatchEvents, WatchEvent, WatchEventKind, WatchEventCategory,
//     WatchSnapshots, WatchRunnerSnapshot, WatchDispatcherSnapshot and
//     WatchHostThresholds schemas; the WatchUnavailable source enum; the
//     WatchStatus description's untrusted text inventory;
//   - docs/api/v0.md: the route index line and "## Watch events read";
//   - backend/internal/server/docs/endpoints.md: the watch status untrusted
//     text inventory and the watch events category-to-kind table;
//   - site/src/content/docs/reference/api.md: regenerate with
//     scripts/gen-site-reference.

const (
	watchDocsOpenAPIPath   = "../../../docs/api/v0.openapi.yaml"
	watchDocsV0mdPath      = "../../../docs/api/v0.md"
	watchDocsEndpointsPath = "docs/endpoints.md"
	watchEventsRoute       = "/v0/repos/{owner}/{name}/watch-events"
)

// watchDocsRead returns a repository file's text.
func watchDocsRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// watchDocsOpenAPI parses the OpenAPI document into a generic map.
func watchDocsOpenAPI(t *testing.T) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(watchDocsRead(t, watchDocsOpenAPIPath)), &doc); err != nil {
		t.Fatalf("parse %s: %v", watchDocsOpenAPIPath, err)
	}
	return doc
}

// watchDocsAt walks a mapping path of the OpenAPI document.
func watchDocsAt(t *testing.T, m map[string]any, path ...string) map[string]any {
	t.Helper()
	cur := m
	for _, k := range path {
		next, ok := cur[k].(map[string]any)
		if !ok {
			t.Fatalf("docs/api/v0.openapi.yaml: no mapping at %s", strings.Join(path, " > "))
		}
		cur = next
	}
	return cur
}

// watchDocsStrings returns a YAML sequence of scalars as sorted strings.
func watchDocsStrings(t *testing.T, v any, where string) []string {
	t.Helper()
	list, ok := v.([]any)
	if !ok {
		t.Fatalf("docs/api/v0.openapi.yaml: %s is not a list (%T)", where, v)
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, strings.TrimSpace(strings.TrimSuffix(watchDocsScalar(e), "\n")))
	}
	sort.Strings(out)
	return out
}

// watchDocsScalar renders one decoded YAML scalar as its text.
func watchDocsScalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	default:
		b, _ := yaml.Marshal(x)
		return string(b)
	}
}

// watchDocsSorted returns a sorted copy of a set.
func watchDocsSorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// watchDocsJSONFields returns a struct type's json field names and the
// subset WITHOUT omitempty (the fields the schema must require).
func watchDocsJSONFields(t reflect.Type) (all, required []string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}
		all = append(all, name)
		if !strings.Contains(opts, "omitempty") {
			required = append(required, name)
		}
	}
	sort.Strings(all)
	sort.Strings(required)
	return all, required
}

// watchEventKindSet is every kind the read can emit: the table's values plus
// the payload-dependent kind watchEventKind derives for a hold-setting
// campaign_item_added row.
func watchEventKindSet(t *testing.T) []string {
	t.Helper()
	set := map[string]bool{}
	for _, kind := range watchEventKinds {
		set[kind] = true
	}
	held, ok := watchEventKind(watchCategoryCampaignItemAdded, map[string]any{"hold_dispatch": true})
	if !ok {
		t.Fatalf("watchEventKind refused %s", watchCategoryCampaignItemAdded)
	}
	set[held] = true
	return watchDocsSorted(set)
}

// TestOpenAPI_WatchEventsDocumented pins the watch-events route, its refusal
// codes and query bounds, and every response schema to the handler: the kind
// and category enums equal watchEventKinds, each schema's properties and
// required list equal its wire struct's json tags, and every closed vocabulary
// equals the handler's constants.
func TestOpenAPI_WatchEventsDocumented(t *testing.T) {
	doc := watchDocsOpenAPI(t)
	op := watchDocsAt(t, doc, "paths", watchEventsRoute, "get")
	if op["operationId"] != "getRepoWatchEvents" {
		t.Errorf("docs/api/v0.openapi.yaml: watch-events operationId = %v, want getRepoWatchEvents", op["operationId"])
	}
	opYAML, err := yaml.Marshal(op)
	if err != nil {
		t.Fatalf("marshal operation: %v", err)
	}
	for _, code := range []string{
		"invalid_watch_cursor", "watch_events_cursor_ahead", "invalid_limit", "watch_events_unconfigured", "internal_error",
		"run_token_forbidden", "watch_status_subject_forbidden", "insufficient_scope", "repo_forbidden",
		watchCursorMalformed, watchCursorVersionWrong, watchCursorRepoMismatch,
		watchUntrustedTextBegin, watchUntrustedTextEnd,
	} {
		if !strings.Contains(string(opYAML), code) {
			t.Errorf("docs/api/v0.openapi.yaml GET %s does not name %q", watchEventsRoute, code)
		}
	}
	// Each refusal is named by the response that answers it.
	responses := watchDocsAt(t, op, "responses")
	if _, ok := responses["200"]; !ok {
		t.Errorf("docs/api/v0.openapi.yaml GET %s lacks a 200 response", watchEventsRoute)
	}
	if _, ok := responses["401"]; !ok {
		t.Errorf("docs/api/v0.openapi.yaml GET %s lacks a 401 response", watchEventsRoute)
	}
	for status, codes := range map[string][]string{
		"400": {"invalid_watch_cursor", "watch_events_cursor_ahead", "invalid_limit",
			watchCursorMalformed, watchCursorVersionWrong, watchCursorRepoMismatch},
		"403": {"run_token_forbidden", "watch_status_subject_forbidden", "insufficient_scope", "repo_forbidden"},
		"500": {"internal_error"},
		"503": {"watch_events_unconfigured"},
	} {
		resp, ok := responses[status].(map[string]any)
		if !ok {
			t.Errorf("docs/api/v0.openapi.yaml GET %s lacks a %s response", watchEventsRoute, status)
			continue
		}
		desc, _ := resp["description"].(string)
		for _, code := range codes {
			if !strings.Contains(desc, "`"+code+"`") {
				t.Errorf("docs/api/v0.openapi.yaml GET %s %s response does not name `%s`", watchEventsRoute, status, code)
			}
		}
	}
	params, _ := op["parameters"].([]any)
	var limitSchema map[string]any
	for _, p := range params {
		if pm, ok := p.(map[string]any); ok && pm["name"] == "limit" {
			limitSchema, _ = pm["schema"].(map[string]any)
		}
	}
	if limitSchema == nil {
		t.Fatalf("docs/api/v0.openapi.yaml GET %s has no limit parameter schema", watchEventsRoute)
	}
	if limitSchema["maximum"] != watchEventsMaxLimit || limitSchema["default"] != watchEventsDefaultLimit || limitSchema["minimum"] != 1 {
		t.Errorf("docs/api/v0.openapi.yaml limit = %v, want minimum 1, maximum %d, default %d",
			limitSchema, watchEventsMaxLimit, watchEventsDefaultLimit)
	}

	schemas := watchDocsAt(t, doc, "components", "schemas")

	kinds := watchDocsStrings(t, watchDocsAt(t, schemas, "WatchEventKind")["enum"], "WatchEventKind.enum")
	if want := watchEventKindSet(t); !reflect.DeepEqual(kinds, want) {
		t.Errorf("docs/api/v0.openapi.yaml WatchEventKind enum = %v, want the watchEventKinds kinds %v "+
			"(update the enum, v0.md \"## Watch events read\" and endpoints.md's kind table)", kinds, want)
	}
	cats := watchDocsStrings(t, watchDocsAt(t, schemas, "WatchEventCategory")["enum"], "WatchEventCategory.enum")
	wantCats := map[string]bool{}
	for c := range watchEventKinds {
		wantCats[c] = true
	}
	if want := watchDocsSorted(wantCats); !reflect.DeepEqual(cats, want) {
		t.Errorf("docs/api/v0.openapi.yaml WatchEventCategory enum = %v, want the watchEventKinds categories %v", cats, want)
	}

	// Each schema's properties and required list equal its wire struct.
	hostThr := watchDocsAt(t, schemas, "WatchHostThresholds")
	for _, c := range []struct {
		name   string
		schema map[string]any
		typ    reflect.Type
	}{
		{"WatchEvents", watchDocsAt(t, schemas, "WatchEvents"), reflect.TypeFor[watchEventsResponse]()},
		{"WatchEvent", watchDocsAt(t, schemas, "WatchEvent"), reflect.TypeFor[watchEvent]()},
		{"WatchSnapshots", watchDocsAt(t, schemas, "WatchSnapshots"), reflect.TypeFor[watchSnapshots]()},
		{"WatchRunnerSnapshot", watchDocsAt(t, schemas, "WatchRunnerSnapshot"), reflect.TypeFor[watchRunnerSnapshot]()},
		{"WatchDispatcherSnapshot", watchDocsAt(t, schemas, "WatchDispatcherSnapshot"), reflect.TypeFor[watchDispatcherSnapshot]()},
		{"WatchHostThresholds", hostThr, reflect.TypeFor[watchHostThresholds]()},
		{"WatchHostThresholds.admission_hold", watchDocsAt(t, hostThr, "properties", "admission_hold"), reflect.TypeFor[watchAdmissionHold]()},
		{"WatchHostThresholds.latest_crossing", watchDocsAt(t, hostThr, "properties", "latest_crossing"), reflect.TypeFor[watchThresholdCrossing]()},
	} {
		all, required := watchDocsJSONFields(c.typ)
		props := map[string]bool{}
		for k := range watchDocsAt(t, c.schema, "properties") {
			props[k] = true
		}
		if got := watchDocsSorted(props); !reflect.DeepEqual(got, all) {
			t.Errorf("docs/api/v0.openapi.yaml %s properties = %v, want the %s json fields %v", c.name, got, c.typ, all)
		}
		var gotReq []string
		if raw, ok := c.schema["required"]; ok {
			gotReq = watchDocsStrings(t, raw, c.name+".required")
		}
		if !reflect.DeepEqual(gotReq, required) {
			t.Errorf("docs/api/v0.openapi.yaml %s required = %v, want the %s non-omitempty fields %v", c.name, gotReq, c.typ, required)
		}
	}

	// Closed vocabularies equal the handler's constants.
	for _, c := range []struct {
		where string
		got   any
		want  []string
	}{
		{"WatchEvent.delivery", watchDocsAt(t, schemas, "WatchEvent", "properties", "delivery")["enum"], []string{watchEventDeliveryAtLeastOnce}},
		{"WatchSnapshots.delivery", watchDocsAt(t, schemas, "WatchSnapshots", "properties", "delivery")["enum"], []string{watchSnapshotDelivery}},
		{"WatchRunnerSnapshot.state", watchDocsAt(t, schemas, "WatchRunnerSnapshot", "properties", "state")["enum"],
			[]string{watchRunnerBusy, watchRunnerQuiet, watchRunnerUnknown}},
		{"WatchDispatcherSnapshot.health", watchDocsAt(t, schemas, "WatchDispatcherSnapshot", "properties", "health")["enum"],
			[]string{watchDispatcherHealthy, watchDispatcherPausedState, watchDispatcherHealthTickFailing, watchDispatcherCappedState, watchDispatcherStale}},
	} {
		got := watchDocsStrings(t, c.got, c.where)
		want := append([]string{}, c.want...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("docs/api/v0.openapi.yaml %s enum = %v, want %v", c.where, got, want)
		}
	}

	// The watch events read's own unavailable sources are in the shared
	// WatchUnavailable enum, with the watch seat's withheld sources (#5845).
	sources := watchDocsStrings(t, watchDocsAt(t, schemas, "WatchUnavailable", "properties", "source")["enum"], "WatchUnavailable.source")
	for _, src := range []string{watchSourceEventVisibility, watchSourceEventRunVisibility, watchSourceHostAdmissionHold,
		watchSourceThresholdCrossings, watchSourceWatchStatusSnapshots,
		watchSourceHostDispatchers, watchSourceAwaitingHostCounts, watchSourceConcurrencyHostGroups} {
		if !slices.Contains(sources, src) {
			t.Errorf("docs/api/v0.openapi.yaml WatchUnavailable.source enum lacks the watch source %q", src)
		}
	}
	reasons := watchDocsStrings(t, watchDocsAt(t, schemas, "WatchUnavailable", "properties", "reason")["enum"], "WatchUnavailable.reason")
	wantReasons := []string{watchReasonNotImplemented, watchReasonReadFailed, watchReasonUnconfigured, watchReasonNotDerived, watchReasonWithheld}
	sort.Strings(wantReasons)
	if !reflect.DeepEqual(reasons, wantReasons) {
		t.Errorf("docs/api/v0.openapi.yaml WatchUnavailable.reason enum = %v, want %v (update v0.md and endpoints.md with it)", reasons, wantReasons)
	}

	// A watch seat on another repository is refused by the REST fence
	// (#5845): both watch reads' 403 response names the code.
	for _, route := range []string{"/v0/repos/{owner}/{name}/watch-status", watchEventsRoute} {
		resp, _ := watchDocsAt(t, doc, "paths", route, "get", "responses")["403"].(map[string]any)
		if desc, _ := resp["description"].(string); !strings.Contains(desc, "`watch_repository_mismatch`") {
			t.Errorf("docs/api/v0.openapi.yaml GET %s 403 response does not name `watch_repository_mismatch`", route)
		}
	}
}

// TestDocs_WatchSeatWithheldDocumented (#5845) pins the watch seat's
// confinement prose on the two hand-written mirrors: docs/api/v0.md and
// backend/internal/server/docs/endpoints.md each name the fence code, the
// withheld reason and every withheld source.
func TestDocs_WatchSeatWithheldDocumented(t *testing.T) {
	for _, path := range []string{watchDocsV0mdPath, watchDocsEndpointsPath} {
		text := watchDocsRead(t, path)
		for _, tok := range []string{"watch_repository_mismatch", watchReasonWithheld, watchSourceHostDispatchers,
			watchSourceAwaitingHostCounts, watchSourceConcurrencyHostGroups, watchSourceHostAdmissionHold, watchSourceThresholdCrossings} {
			if !strings.Contains(text, "`"+tok+"`") {
				t.Errorf("%s does not name `%s` (the watch seat's confinement, #5845)", path, tok)
			}
		}
	}
}

// watchDocsInventoryLine matches one inventory bullet: "- `path`".
var watchDocsInventoryLine = regexp.MustCompile("^\\s*- `([^`]+)`\\s*$")

// watchDocsBullets returns the backticked bullet paths of the first bullet
// list in text after marker.
func watchDocsBullets(t *testing.T, text, marker, where string) []string {
	t.Helper()
	i := strings.Index(text, marker)
	if i < 0 {
		t.Fatalf("%s lacks the marker %q that introduces the watch status untrusted text inventory", where, marker)
	}
	var out []string
	started := false
	for _, line := range strings.Split(text[i+len(marker):], "\n") {
		m := watchDocsInventoryLine.FindStringSubmatch(line)
		if m == nil {
			if started {
				break
			}
			continue
		}
		started = true
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

// TestOpenAPI_WatchStatusUntrustedInventoryMatchesContainment pins both
// documented copies of the watch status untrusted text inventory (the
// OpenAPI WatchStatus description and endpoints.md's "Untrusted text"
// paragraph) to watchUntrustedFieldPaths, the list containWatchStatus walks.
func TestOpenAPI_WatchStatusUntrustedInventoryMatchesContainment(t *testing.T) {
	want := append([]string{}, watchUntrustedFieldPaths...)
	sort.Strings(want)

	doc := watchDocsOpenAPI(t)
	desc, _ := watchDocsAt(t, doc, "components", "schemas", "WatchStatus")["description"].(string)
	if got := watchDocsBullets(t, desc, "Untrusted text inventory", "docs/api/v0.openapi.yaml WatchStatus.description"); !reflect.DeepEqual(got, want) {
		t.Errorf("docs/api/v0.openapi.yaml WatchStatus description inventory = %v,\nwant watchUntrustedFieldPaths %v "+
			"(update the WatchStatus description and endpoints.md's watch status \"Untrusted text\" list)", got, want)
	}
	for _, delim := range []string{watchUntrustedTextBegin, watchUntrustedTextEnd} {
		if !strings.Contains(desc, delim) {
			t.Errorf("docs/api/v0.openapi.yaml WatchStatus description does not name the delimiter %q", delim)
		}
	}

	endpoints := watchDocsRead(t, watchDocsEndpointsPath)
	if got := watchDocsBullets(t, endpoints, "The inventory is `watchUntrustedFieldPaths`", watchDocsEndpointsPath); !reflect.DeepEqual(got, want) {
		t.Errorf("%s watch status untrusted text inventory = %v,\nwant watchUntrustedFieldPaths %v", watchDocsEndpointsPath, got, want)
	}
	for _, delim := range []string{watchUntrustedTextBegin, watchUntrustedTextEnd} {
		if !strings.Contains(endpoints, delim) {
			t.Errorf("%s does not name the delimiter %q", watchDocsEndpointsPath, delim)
		}
	}
}

// watchDocsKeyAnnotation is how endpoints.md's kind table marks a key of a
// field class: free text "(text)", a run id "(run)", anything else bare.
func watchDocsKeyAnnotation(class watchFieldClass) string {
	switch class {
	case watchFieldText, watchFieldTextList, watchFieldPaths:
		return " *(text)*"
	case watchFieldRunID:
		return " *(run)*"
	}
	return ""
}

// watchDocsTableRow matches one category row of the kind table.
var watchDocsTableRow = regexp.MustCompile("^\\| `([a-z_]+)` \\| (.*) \\| (.*) \\|$")

// TestEndpointsMD_WatchEventsKindTableMatchesCode ranges over
// watchEventKinds and watchEventPayloadAllowList: endpoints.md's watch events
// table has exactly one row per category, naming its kind and every
// allow-listed key with its class annotation, and no key the allow-list
// lacks.
func TestEndpointsMD_WatchEventsKindTableMatchesCode(t *testing.T) {
	text := watchDocsRead(t, watchDocsEndpointsPath)
	start := strings.Index(text, "## Watch events read")
	if start < 0 {
		t.Fatalf("%s lacks \"## Watch events read\"", watchDocsEndpointsPath)
	}
	section := text[start:]
	if end := strings.Index(section[1:], "\n## "); end >= 0 {
		section = section[:end+1]
	}
	rows := map[string][2]string{}
	for _, line := range strings.Split(section, "\n") {
		m := watchDocsTableRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		// Only the kind table's rows open with a lone backticked token.
		if _, ok := watchEventKinds[m[1]]; !ok {
			t.Errorf("%s watch events table has a row for %q, which watchEventKinds does not deliver", watchDocsEndpointsPath, m[1])
			continue
		}
		if _, dup := rows[m[1]]; dup {
			t.Errorf("%s watch events table has two rows for %q", watchDocsEndpointsPath, m[1])
		}
		rows[m[1]] = [2]string{m[2], m[3]}
	}
	keyPattern := regexp.MustCompile("`([a-z_]+)`( \\*\\((?:text|run)\\)\\*)?")
	for category, kind := range watchEventKinds {
		row, ok := rows[category]
		if !ok {
			t.Errorf("%s watch events table lacks a row for category %q (kind %q)", watchDocsEndpointsPath, category, kind)
			continue
		}
		if !strings.HasPrefix(row[0], "`"+kind+"`") {
			t.Errorf("%s row %q kind cell = %q, want it to start with `%s`", watchDocsEndpointsPath, category, row[0], kind)
		}
		allow := watchEventPayloadAllowList[category]
		documented := map[string]string{}
		for _, m := range keyPattern.FindAllStringSubmatch(row[1], -1) {
			documented[m[1]] = m[2]
		}
		for key, spec := range allow {
			got, ok := documented[key]
			if !ok {
				t.Errorf("%s row %q lacks allow-listed key %q", watchDocsEndpointsPath, category, key)
				continue
			}
			if want := watchDocsKeyAnnotation(spec.Class); got != want {
				t.Errorf("%s row %q key %q annotation = %q, want %q", watchDocsEndpointsPath, category, key, got, want)
			}
		}
		for key := range documented {
			if _, ok := allow[key]; !ok {
				t.Errorf("%s row %q documents key %q, which watchEventPayloadAllowList does not carry", watchDocsEndpointsPath, category, key)
			}
		}
	}
	if len(watchEventPayloadAllowList) != len(watchEventKinds) {
		t.Errorf("watchEventPayloadAllowList has %d categories, watchEventKinds %d; the docs table follows both",
			len(watchEventPayloadAllowList), len(watchEventKinds))
	}
}

// TestV0md_WatchEventsDocumented pins the v0.md companion: the route index
// line, the section, every refusal code, every kind the read can emit and
// the containment delimiters.
func TestV0md_WatchEventsDocumented(t *testing.T) {
	text := watchDocsRead(t, watchDocsV0mdPath)
	if !regexp.MustCompile(`(?m)^GET\s+` + regexp.QuoteMeta(watchEventsRoute) + `\s+—`).MatchString(text) {
		t.Errorf("docs/api/v0.md route index lacks a GET %s line", watchEventsRoute)
	}
	start := strings.Index(text, "## Watch events read (`GET "+watchEventsRoute+"`)")
	if start < 0 {
		t.Fatalf("docs/api/v0.md lacks \"## Watch events read\"")
	}
	section := text[start:]
	if end := strings.Index(section[1:], "\n## "); end >= 0 {
		section = section[:end+1]
	}
	// Refusal codes appear inside a status span ("`400 invalid_limit`").
	for _, code := range []string{"invalid_watch_cursor", "watch_events_cursor_ahead", "invalid_limit", "watch_events_unconfigured"} {
		if !strings.Contains(section, code) {
			t.Errorf("docs/api/v0.md \"## Watch events read\" does not name %s", code)
		}
	}
	tokens := append([]string{watchCursorMalformed, watchCursorVersionWrong, watchCursorRepoMismatch, watchSourceEventVisibility},
		watchEventKindSet(t)...)
	for _, s := range tokens {
		if !strings.Contains(section, "`"+s+"`") {
			t.Errorf("docs/api/v0.md \"## Watch events read\" does not name `%s`", s)
		}
	}
	for _, delim := range []string{watchUntrustedTextBegin, watchUntrustedTextEnd} {
		if !strings.Contains(text, delim) {
			t.Errorf("docs/api/v0.md does not name the delimiter %q", delim)
		}
	}
}

// ---- Cross-campaign overlap and the Z1 withholds (#6187, slice 3) ----
//
// Helpers here carry the watchClearanceStatusDocsT prefix (C5).

// watchClearanceStatusDocsTVisibility is the CONSTANT visibility sentence:
// it never varies with what is hidden, so it reveals nothing.
const watchClearanceStatusDocsTVisibility = "Runs outside the seat's visibility are not assessed by this section."

// watchClearanceStatusDocsTTruncated is the list-bound rule (coordinator D68
// item 1): a truncated section is read as unknown, never as clear.
const watchClearanceStatusDocsTTruncated = "When `runs_truncated` is true, `scan_truncated` is true: live runs past the list bound are not listed, " +
	"so the section is incomplete and must be read as unknown, never as clear."

// watchClearanceStatusDocsTPairsTruncated is the rendered pair bound's rule
// (D72 item 2): a cut section is read as unknown, never as clear.
const watchClearanceStatusDocsTPairsTruncated = "When `pairs_truncated` is true, the rendered pair bound (100 pairs or 256 KiB " +
	"of listed path bytes) cut the pairs: the section is incomplete and must be read as unknown, never as clear."

// watchClearanceStatusDocsTNilStore is v0.md's nil-store exception (C6, D72
// item 3): the section is still rendered, every scanned run unknown.
const watchClearanceStatusDocsTNilStore = "With no artifact, audit or scope amendment repository wired, the store is named in " +
	"`unavailable` (source `cross_campaign_overlap`, reason `unconfigured`) and every scanned run is `scope_unresolved`; " +
	"the section is still rendered."

// watchClearanceStatusDocsTFlat collapses every whitespace run to one space,
// so a wrapped sentence matches its one-line form.
func watchClearanceStatusDocsTFlat(s string) string { return strings.Join(strings.Fields(s), " ") }

// watchClearanceStatusDocsTParagraph is the paragraph of text that opens at
// marker (up to the next blank line), flattened.
func watchClearanceStatusDocsTParagraph(t *testing.T, text, marker, where string) string {
	t.Helper()
	i := strings.Index(text, marker)
	if i < 0 {
		t.Fatalf("%s lacks the paragraph %q", where, marker)
	}
	para := text[i:]
	if end := strings.Index(para, "\n\n"); end >= 0 {
		para = para[:end]
	}
	return watchClearanceStatusDocsTFlat(para)
}

// TestOpenAPI_RunBoundWithholdNamesClearanceRows (Z1) derives the withheld
// rows from the code, then requires both "Run-bound withhold" paragraphs to
// name them: GET /v0/runs/{run_id}/audit names watch_clearance_answered
// (withheld from a run-bound caller, still seat-readable); GET /v0/audit
// names it too, plus every RUN-LESS category the global feed withholds from
// a run-bound caller (iterated from runlessWithheldFromRunBound, so a new
// entry needs its doc), says run-anchored rows are unaffected, and says the
// three run-less escalation page rows (#5769) are also withheld from a
// caller lacking read:audit. It also pins reads.go's persisted page
// categories to the emitters' constants (crew_escalation_page.go,
// issuecomment/push.go), so a renamed emitter category cannot silently
// escape the withhold.
func TestOpenAPI_RunBoundWithholdNamesClearanceRows(t *testing.T) {
	const runBound = "mcp:run:00000000-0000-0000-0000-000000000001"
	if got := withholdDispatchHoldDetailFromRunBound([]*audit.Entry{{Category: CategoryWatchClearanceAnswered}}, runBound); len(got) != 0 {
		t.Fatalf("the code no longer withholds %s from a run-bound caller; update both Run-bound withhold paragraphs", CategoryWatchClearanceAnswered)
	}
	if got := withholdDispatchHoldDetailFromRunBound([]*audit.Entry{{Category: CategoryWatchClearanceAnswered}}, watchseat.SubjectPrefix+"acme/widgets"); len(got) != 1 {
		t.Fatalf("the code withholds %s from the watch seat; the docs say it stays seat-readable", CategoryWatchClearanceAnswered)
	}
	runID := uuid.New()
	// The emitters' categories are in the withheld sets (the persisted
	// strings reads.go names must match what the page feature writes).
	if runlessCrewEscalationPageCategory != CategoryCrewEscalationPage {
		t.Fatalf("reads.go withholds %q but crew_escalation_page.go writes %q", runlessCrewEscalationPageCategory, CategoryCrewEscalationPage)
	}
	for _, cat := range []string{crewmessage.CategorySent, CategoryCrewMessageDelivered, crewmessage.CategoryDisposed, crewmessage.CategoryEscalated,
		CategoryCrewEscalationPage, issuecomment.CategoryPushNotificationSent, issuecomment.CategoryPushNotificationFailed} {
		if !runlessWithheldFromRunBound[cat] {
			t.Errorf("runlessWithheldFromRunBound lacks the run-less %s", cat)
		}
	}
	for _, cat := range []string{CategoryCrewEscalationPage, issuecomment.CategoryPushNotificationSent, issuecomment.CategoryPushNotificationFailed} {
		if !runlessEscalationPageCategories[cat] {
			t.Errorf("runlessEscalationPageCategories lacks the run-less %s", cat)
		}
	}
	var withheld []string
	for cat := range runlessWithheldFromRunBound {
		withheld = append(withheld, cat)
	}
	sort.Strings(withheld)
	var crew []string
	for _, cat := range withheld {
		if got := watchClearanceWithholdRunlessCrewFromRunBound([]*audit.Entry{{Category: cat}}, runBound); len(got) != 0 {
			t.Errorf("the code no longer withholds a run-less %s from a run-bound caller", cat)
			continue
		}
		if got := watchClearanceWithholdRunlessCrewFromRunBound([]*audit.Entry{{Category: cat, RunID: &runID}}, runBound); len(got) != 1 {
			t.Errorf("the code withholds a run-ANCHORED %s from a run-bound caller; the docs say it is unaffected", cat)
			continue
		}
		crew = append(crew, cat)
	}
	anonymous := Identity{}
	for cat := range runlessEscalationPageCategories {
		if got := withholdRestrictedAuditWithoutScope([]*audit.Entry{{Category: cat}}, anonymous); len(got) != 0 {
			t.Errorf("the code no longer withholds a run-less %s from a caller lacking read:audit; the docs say it does", cat)
		}
	}

	doc := watchDocsOpenAPI(t)
	const marker = "**Run-bound withhold"
	for _, c := range []struct {
		route string
		want  []string
	}{
		{"/v0/runs/{run_id}/audit", []string{"`" + CategoryWatchClearanceAnswered + "`", "withheld from a run-bound caller", "readable by the watch seat"}},
		{"/v0/audit", append([]string{"`" + CategoryWatchClearanceAnswered + "`", "withheld from a run-bound caller", "readable by the watch seat",
			"RUN-LESS", "run-anchored rows of these categories are unaffected", "lacking `read:audit`"}, func() []string {
			var out []string
			for _, cat := range crew {
				out = append(out, "`"+cat+"`")
			}
			return out
		}()...)},
	} {
		desc, _ := watchDocsAt(t, doc, "paths", c.route, "get")["description"].(string)
		para := watchClearanceStatusDocsTParagraph(t, desc, marker, "docs/api/v0.openapi.yaml GET "+c.route)
		for _, w := range c.want {
			if !strings.Contains(para, w) {
				t.Errorf("docs/api/v0.openapi.yaml GET %s \"Run-bound withhold\" paragraph does not state %q:\n%s", c.route, w, para)
			}
		}
	}
}

// TestDocs_OverlapVisibilitySentenceConstant pins the constant visibility
// sentence, the list-bound read-as-unknown sentence and the rendered pair
// bound's pairs_truncated sentence, verbatim, on every
// documented copy of the section: the OpenAPI WatchCrossCampaignOverlap
// description, endpoints.md's "Cross-campaign overlap" paragraph and v0.md's
// watch status section.
func TestDocs_OverlapVisibilitySentenceConstant(t *testing.T) {
	desc, _ := watchDocsAt(t, watchDocsOpenAPI(t), "components", "schemas", "WatchCrossCampaignOverlap")["description"].(string)
	endpoints := watchDocsRead(t, watchDocsEndpointsPath)
	v0 := watchDocsRead(t, watchDocsV0mdPath)
	for _, c := range []struct{ where, text string }{
		{"docs/api/v0.openapi.yaml WatchCrossCampaignOverlap.description", desc},
		{watchDocsEndpointsPath + " \"Cross-campaign overlap\"", endpoints[strings.Index(endpoints, "**Cross-campaign overlap"):]},
		{watchDocsV0mdPath + " \"Cross-campaign overlap\"", v0[strings.Index(v0, "**Cross-campaign overlap**"):]},
	} {
		flat := watchClearanceStatusDocsTFlat(c.text)
		for _, s := range []string{watchClearanceStatusDocsTVisibility, watchClearanceStatusDocsTTruncated, watchClearanceStatusDocsTPairsTruncated} {
			if !strings.Contains(flat, s) {
				t.Errorf("%s does not carry the sentence %q verbatim", c.where, s)
			}
		}
	}
}

// TestOpenAPI_WatchOverlapSchemasMatchWire pins the overlap schemas to the
// wire structs (properties = json fields, required = non-omitempty fields),
// the class and evidence enums to the section's constants, and the section's
// presence on WatchStatus and WatchSnapshots and its unavailable source.
func TestOpenAPI_WatchOverlapSchemasMatchWire(t *testing.T) {
	schemas := watchDocsAt(t, watchDocsOpenAPI(t), "components", "schemas")
	for _, c := range []struct {
		name string
		typ  reflect.Type
	}{
		{"WatchCrossCampaignOverlap", reflect.TypeFor[watchClearanceStatusSection]()},
		{"WatchOverlapPair", reflect.TypeFor[watchClearanceStatusPair]()},
		{"WatchOverlapUnknown", reflect.TypeFor[watchClearanceStatusUnknown]()},
	} {
		schema := watchDocsAt(t, schemas, c.name)
		all, required := watchDocsJSONFields(c.typ)
		props := map[string]bool{}
		for k := range watchDocsAt(t, schema, "properties") {
			props[k] = true
		}
		if got := watchDocsSorted(props); !reflect.DeepEqual(got, all) {
			t.Errorf("docs/api/v0.openapi.yaml %s properties = %v, want the %s json fields %v", c.name, got, c.typ, all)
		}
		if got := watchDocsStrings(t, schema["required"], c.name+".required"); !reflect.DeepEqual(got, required) {
			t.Errorf("docs/api/v0.openapi.yaml %s required = %v, want %v", c.name, got, required)
		}
	}
	for _, c := range []struct {
		where string
		got   any
		want  []string
	}{
		{"WatchOverlapPair.class", watchDocsAt(t, schemas, "WatchOverlapPair", "properties", "class")["enum"],
			[]string{watchClearanceStatusClassCode, watchClearanceStatusClassDocsOnly}},
		{"WatchOverlapUnknown.evidence", watchDocsAt(t, schemas, "WatchOverlapUnknown", "properties", "evidence")["enum"],
			[]string{watchClearanceEvidencePlanAbsent, watchClearanceEvidenceScopeReadFailed, watchClearanceEvidenceScopeUnresolved,
				watchClearanceEvidenceLineageUnresolved, watchClearanceEvidenceScanTruncated}},
	} {
		got := watchDocsStrings(t, c.got, c.where)
		want := append([]string{}, c.want...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("docs/api/v0.openapi.yaml %s enum = %v, want %v", c.where, got, want)
		}
	}
	for _, parent := range []string{"WatchStatus", "WatchSnapshots"} {
		ref, _ := watchDocsAt(t, schemas, parent, "properties", "cross_campaign_overlap")["$ref"].(string)
		if ref != "#/components/schemas/WatchCrossCampaignOverlap" {
			t.Errorf("docs/api/v0.openapi.yaml %s.cross_campaign_overlap $ref = %q", parent, ref)
		}
	}
	sources := watchDocsStrings(t, watchDocsAt(t, schemas, "WatchUnavailable", "properties", "source")["enum"], "WatchUnavailable.source")
	if !slices.Contains(sources, watchSourceCrossCampaignOverlap) {
		t.Errorf("docs/api/v0.openapi.yaml WatchUnavailable.source enum lacks %q", watchSourceCrossCampaignOverlap)
	}
}

// TestV0md_WatchStatusOverlapDocumented pins v0.md's overlap bullet to the
// code's vocabulary: the section key, every pair class, every evidence the
// section emits, the enveloped path inventory entry, the unavailable source,
// the nil-store exception sentence (the section is still rendered, every
// scanned run scope_unresolved) and the snapshot fingerprint's plan_absent
// exception.
func TestV0md_WatchStatusOverlapDocumented(t *testing.T) {
	text := watchDocsRead(t, watchDocsV0mdPath)
	start := strings.Index(text, "## Watch status read (`GET /v0/repos/{owner}/{name}/watch-status`)")
	if start < 0 {
		t.Fatalf("docs/api/v0.md lacks \"## Watch status read\"")
	}
	section := text[start:]
	if end := strings.Index(section[1:], "\n## "); end >= 0 {
		section = section[:end+1]
	}
	for _, tok := range []string{"cross_campaign_overlap", watchClearanceStatusClassCode, watchClearanceStatusClassDocsOnly,
		watchClearanceEvidencePlanAbsent, watchClearanceEvidenceScopeReadFailed, watchClearanceEvidenceScopeUnresolved,
		watchClearanceEvidenceLineageUnresolved, watchClearanceEvidenceScanTruncated, "cross_campaign_overlap.pairs[].paths[]",
		watchSourceCrossCampaignOverlap, watchReasonUnconfigured} {
		if !strings.Contains(section, "`"+tok+"`") {
			t.Errorf("docs/api/v0.md \"## Watch status read\" does not name `%s`", tok)
		}
	}
	if !strings.Contains(watchClearanceStatusDocsTFlat(section), watchClearanceStatusDocsTNilStore) {
		t.Errorf("docs/api/v0.md \"## Watch status read\" does not state the nil-store exception verbatim: %q", watchClearanceStatusDocsTNilStore)
	}
	if !strings.Contains(watchClearanceStatusDocsTFlat(section), "`503 watch_status_unconfigured`") {
		t.Errorf("docs/api/v0.md \"## Watch status read\" does not name `503 watch_status_unconfigured` (a nil campaign or run repository)")
	}
	events := text[strings.Index(text, "## Watch events read"):]
	if flat := watchClearanceStatusDocsTFlat(events); !strings.Contains(flat, "except `plan_absent`") ||
		!strings.Contains(flat, "can flip `snapshot_changed`") {
		t.Errorf("docs/api/v0.md \"## Watch events read\" does not state the overlap fingerprint classes (except `plan_absent`; transient evidence can flip `snapshot_changed`)")
	}
}
