package server

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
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
