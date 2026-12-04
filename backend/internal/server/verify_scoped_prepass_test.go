package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// Served verify_scoped_prepass (E118.30 / #6000, ADR-161 D6), backend half:
// the resolver, both real prompt handlers, and the shared wire golden the
// runner decodes.

// scopedPrepassVerifyCommand is the golden's verify_command.
const scopedPrepassVerifyCommand = "scripts/test verify"

// scopedPrepassSpecYAML is a v2 spec whose implement stage carries the given
// executor.verify lines (indented under verify:), or no verify block when
// verifyLines is "-". It is run through spec.ParseBytes AND spec.Validate, so
// every fixture is one the validators admit.
func scopedPrepassSpecYAML(t *testing.T, verifyLines string) []byte {
	t.Helper()
	verify := ""
	if verifyLines != "-" {
		verify = "          verify:\n" +
			"            command: \"" + scopedPrepassVerifyCommand + "\"\n" + verifyLines
	}
	src := []byte("version: \"2\"\n" +
		"workflows:\n" +
		"  feature_change:\n" +
		"    stages:\n" +
		"      - id: plan\n" +
		"        type: plan\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		"      - id: implement\n" +
		"        type: implement\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		verify)
	scopedPrepassMustValidate(t, src)
	return src
}

// scopedPrepassMustValidate fails the test unless src parses and validates.
func scopedPrepassMustValidate(t *testing.T, src []byte) {
	t.Helper()
	parsed, err := spec.ParseBytes(src)
	if err != nil {
		t.Fatalf("fixture does not parse: %v\n%s", err, src)
	}
	if err := spec.Validate(parsed); err != nil {
		t.Fatalf("fixture does not validate: %v\n%s", err, src)
	}
}

// scopedPrepassDeclared is the implement verify line declaring mode.
func scopedPrepassDeclared(mode string) string {
	return "            scoped_prepass: " + mode + "\n"
}

// TestResolveVerifyScopedPrepass is the resolver table: the declared member
// verbatim, "" on every silent or degraded path, and the stage matched by id
// before type.
func TestResolveVerifyScopedPrepass(t *testing.T) {
	newServer := func() (*Server, *bytes.Buffer) {
		var buf bytes.Buffer
		return &Server{cfg: Config{Logger: slog.New(slog.NewTextHandler(&buf, nil))}}, &buf
	}
	runFor := func(src []byte) *run.Run {
		return &run.Run{ID: uuid.New(), WorkflowID: "feature_change", WorkflowSpec: src}
	}

	for _, mode := range []string{"auto", "always", "never"} {
		t.Run("declared "+mode, func(t *testing.T) {
			s, _ := newServer()
			if got := s.resolveVerifyScopedPrepass(context.Background(), runFor(scopedPrepassSpecYAML(t, scopedPrepassDeclared(mode))), run.StageTypeImplement); got != mode {
				t.Errorf("resolveVerifyScopedPrepass = %q, want %q", got, mode)
			}
		})
	}

	// idBeforeType: the first implement-typed stage (id build) declares
	// always; the stage whose id IS "implement" declares never. The id match
	// must win, and a type-first lookup would return always.
	idBeforeType := []byte("version: \"2\"\n" +
		"workflows:\n" +
		"  feature_change:\n" +
		"    stages:\n" +
		"      - id: build\n" +
		"        type: implement\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		"          verify:\n" +
		"            command: \"scripts/test verify\"\n" +
		"            scoped_prepass: always\n" +
		"      - id: implement\n" +
		"        type: implement\n" +
		"        executor:\n" +
		"          agent: claude-code\n" +
		"          verify:\n" +
		"            command: \"scripts/test verify\"\n" +
		"            scoped_prepass: never\n")
	if _, err := spec.ParseBytes(idBeforeType); err != nil {
		t.Fatalf("id-before-type fixture does not parse: %v", err)
	}
	t.Run("stage matched by id before type", func(t *testing.T) {
		s, _ := newServer()
		if got := s.resolveVerifyScopedPrepass(context.Background(), runFor(idBeforeType), run.StageTypeImplement); got != "never" {
			t.Errorf("resolveVerifyScopedPrepass = %q, want never (the stage whose id is implement)", got)
		}
	})

	// typeFallback: no stage has id "implement", so the first implement-typed
	// stage answers.
	typeFallback := []byte(strings.Replace(string(idBeforeType), "      - id: implement\n", "      - id: implement_two\n", 1))
	if _, err := spec.ParseBytes(typeFallback); err != nil {
		t.Fatalf("type-fallback fixture does not parse: %v", err)
	}
	t.Run("stage matched by type when no id matches", func(t *testing.T) {
		s, _ := newServer()
		if got := s.resolveVerifyScopedPrepass(context.Background(), runFor(typeFallback), run.StageTypeImplement); got != "always" {
			t.Errorf("resolveVerifyScopedPrepass = %q, want always (the first implement-typed stage)", got)
		}
	})

	declared := scopedPrepassSpecYAML(t, scopedPrepassDeclared("never"))
	for _, c := range []struct {
		name      string
		runRow    *run.Run
		stageType run.StageType
		wantWarn  bool
	}{
		{"verify without the key", runFor(scopedPrepassSpecYAML(t, "")), run.StageTypeImplement, false},
		{"no verify block", runFor(scopedPrepassSpecYAML(t, "-")), run.StageTypeImplement, false},
		{"stage without verify in a declaring spec", runFor(declared), run.StageTypePlan, false},
		{"stage type absent from the workflow", runFor(declared), run.StageTypeReview, false},
		{"unknown workflow", &run.Run{ID: uuid.New(), WorkflowID: "other", WorkflowSpec: declared}, run.StageTypeImplement, false},
		{"nil spec", &run.Run{ID: uuid.New(), WorkflowID: "feature_change"}, run.StageTypeImplement, false},
		{"nil run", nil, run.StageTypeImplement, false},
		{"unparsable spec", runFor([]byte("version: [")), run.StageTypeImplement, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, logs := newServer()
			if got := s.resolveVerifyScopedPrepass(context.Background(), c.runRow, c.stageType); got != "" {
				t.Errorf("resolveVerifyScopedPrepass = %q, want \"\"", got)
			}
			warned := strings.Contains(logs.String(), "prompt: parse workflow spec for verify scoped_prepass")
			if warned != c.wantWarn {
				t.Errorf("parse WARN logged = %v, want %v:\n%s", warned, c.wantWarn, logs.String())
			}
		})
	}
}

// decodePromptKeys decodes a prompt-response body into a raw key map.
func decodePromptKeys(t *testing.T, where, body string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%s decode: %v\n%s", where, err, body)
	}
	return m
}

// TestGetStagePrompt_ServesVerifyScopedPrepass drives the REAL signed /prompt
// and unsigned /prompt-render handlers. A declaring spec serves
// "verify_scoped_prepass":"never" on both; a silent spec, and a spec with no
// verify block, omit the key on both, so a non-declaring workflow's response
// is byte-identical to before the field existed.
func TestGetStagePrompt_ServesVerifyScopedPrepass(t *testing.T) {
	t.Run("declared", func(t *testing.T) {
		signed, rendered := fetchBothPromptBodies(t, scopedPrepassSpecYAML(t, scopedPrepassDeclared("never")), run.StageTypeImplement)
		for where, body := range map[string]string{"/prompt": signed, "/prompt-render": rendered} {
			got, ok := decodePromptKeys(t, where, body)["verify_scoped_prepass"]
			if !ok || string(got) != `"never"` {
				t.Errorf("%s verify_scoped_prepass = %s (present %v), want \"never\"", where, got, ok)
			}
		}
	})
	for name, verifyLines := range map[string]string{"silent verify block": "", "no verify block": "-"} {
		t.Run(name, func(t *testing.T) {
			signed, rendered := fetchBothPromptBodies(t, scopedPrepassSpecYAML(t, verifyLines), run.StageTypeImplement)
			for where, body := range map[string]string{"/prompt": signed, "/prompt-render": rendered} {
				if got, ok := decodePromptKeys(t, where, body)["verify_scoped_prepass"]; ok {
					t.Errorf("%s verify_scoped_prepass = %s, want the key absent", where, got)
				}
			}
		})
	}
}

// TestVerifyScopedPrepassPrompt_MatchesSharedGolden is the EMIT half of the
// pinned spec -> handler response -> wire golden -> runner decode -> applied
// pre-pass chain: for a pinned spec declaring never, the {stage_type,
// verify_command, verify_scoped_prepass} subset the REAL /prompt and
// /prompt-render handlers emit equals testdata/wire/verify_scoped_prepass_prompt.json
// byte for byte. The runner decodes the SAME bytes (upload_test.go) and serves
// them through its real client into run() (main_test.go).
func TestVerifyScopedPrepassPrompt_MatchesSharedGolden(t *testing.T) {
	path := filepath.Join(repoRoot(t), "testdata", "wire", "verify_scoped_prepass_prompt.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shared verify_scoped_prepass prompt golden %s: %v", path, err)
	}
	want := strings.TrimSuffix(string(b), "\n")
	signed, rendered := fetchBothPromptBodies(t, scopedPrepassSpecYAML(t, scopedPrepassDeclared("never")), run.StageTypeImplement)
	keys := []string{"stage_type", "verify_command", "verify_scoped_prepass"}
	if got := projectPromptKeys(t, signed, keys...); got != want {
		t.Errorf("/prompt projection = %s\nwant shared golden      %s", got, want)
	}
	if got := projectPromptKeys(t, rendered, keys...); got != want {
		t.Errorf("/prompt-render projection = %s\nwant shared golden             %s", got, want)
	}
}
