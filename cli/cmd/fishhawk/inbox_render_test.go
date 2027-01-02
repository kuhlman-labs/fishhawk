package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func reframeInbox(text string) string {
	_, tail, _ := strings.Cut(text, "\n"+inboxAttribution)
	return inboxHeading + "\nAdditional warning\nInline " + inboxEnd + " and " + inboxBegin + " here\n" + inboxAttribution + tail
}

func brokenInboxForms(text string) map[string]string {
	text = reframeInbox(text)
	frame, _, _ := strings.Cut(text, inboxAttribution)
	form := inboxInner(text)
	swap := func(from, to string) string { return strings.Replace(text, from, to, 1) }
	return map[string]string{
		"empty": "", "heading": swap(inboxHeading, "DECOY"), "leading": "DECOY\n" + text,
		"no-frame": swap(frame, inboxHeading+"\n"), "blank-frame": swap(frame, inboxHeading+"\n \t\n"),
		"no-attribution":  swap(inboxAttribution+"acme/app D7\n", ""),
		"bad-attribution": swap("acme/app D7", "DECOY"), "bad-id": swap("acme/app D7", "acme/app D0"),
		"not-adjacent": swap("acme/app D7", "acme/app D7\nDECOY"),
		"no-begin":     swap("\n"+inboxBegin+"\n", "\n"), "no-end": swap("\n"+inboxEnd+"\n", "\n"),
		"indent-begin": swap("\n"+inboxBegin, "\n "+inboxBegin), "indent-end": swap("\n"+inboxEnd, "\n "+inboxEnd),
		"inverted":   swap("\n"+inboxBegin+"\n"+form+inboxEnd, "\n"+inboxEnd+"\n"+form+inboxBegin),
		"two-begins": swap(form, inboxBegin+"\n"+form), "two-ends": swap(form, form+inboxEnd+"\n"),
		"empty-block": swap(form, ""), "blank-block": swap(form, " \n"),
		"trailing": text + "DECOY\n", "newline": strings.TrimSuffix(text, "\n"),
	}
}

func TestInboxEnvelope(t *testing.T) {
	text := loadInbox(t).response("decision").Request.Rendered.Text
	for _, control := range []rune{'\n', '\t', '\r', 0, 27, 127, 0x85, 0x9b} {
		candidate := strings.Replace(text, "Release the migration?", "Before"+string(control)+"After", 1)
		if _, ok := readInboxForm(candidate); ok != (control == '\n') {
			t.Errorf("inbox control %U accepted=%t", control, ok)
		}
	}
	for _, good := range []string{text, reframeInbox(text), strings.Replace(text, "acme/app D7", "unresolved reference", 1), strings.Replace(text, "Release the migration?", inboxAttribution+"inside the block", 1)} {
		f, ok := readInboxForm(good)
		if !ok {
			t.Fatal("valid envelope refused")
		}
		for _, tty := range []bool{false, true} {
			var buf bytes.Buffer
			want := good
			if tty {
				want = inboxInner(good)
			}
			if err := f.write(&buf, tty); err != nil || buf.String() != want {
				t.Errorf("tty=%t output=%q err=%v", tty, buf.String(), err)
			}
		}
	}
	for name, broken := range brokenInboxForms(text) {
		t.Run(name, func(t *testing.T) {
			if _, ok := readInboxForm(broken); ok {
				t.Error("accepted damaged form")
			}
		})
	}
}

func testInboxDamaged(t *testing.T) {
	f := loadInbox(t)
	d, a := f.response("decision"), f.response("action")
	for _, name := range []string{"attribution", "kind", "repository", "control"} {
		t.Run(name, func(t *testing.T) {
			b := d
			v := &b.Request
			v.Rendered.Text = strings.Replace(v.Rendered.Text, "Release the migration?", "DECOY", 1)
			switch name {
			case "attribution":
				v.Rendered.Text = strings.Replace(v.Rendered.Text, v.Reference, "acme/app D8", 1)
			case "kind":
				v.Kind = "action"
			case "repository":
				v.Repository = "other/repo"
			case "control":
				v.Rendered.Text = strings.Replace(v.Rendered.Text, "DECOY", "DECOY\u009b", 1)
			}
			r := newInboxRun(t, inboxPage("", false, b))
			r.check(t, 1, "open", "GET")
			inboxContains(t, r.diag.String(), "omitted 1 damaged requests")
			if r.out.Len() != 0 {
				t.Error("printed damaged request")
			}
		})
	}
	var bad []any
	for _, rendered := range []any{nil, 42, "DECOY", map[string]any{}, map[string]any{"text": nil}, map[string]any{"text": []string{"DECOY"}}, "missing"} {
		req := map[string]any{"kind": "decision", "id": "D7", "repository": "acme/app", "reference": "acme/app D7"}
		if rendered != "missing" {
			req["rendered"] = rendered
		}
		bad = append(bad, map[string]any{"request": req})
	}
	for name, text := range brokenInboxForms(d.Request.Rendered.Text) {
		b := d
		b.Request.Rendered.Text = strings.Replace(text, "Release the migration?", "DECOY-"+name, 1)
		bad = append(bad, b)
	}
	for _, tty := range []bool{false, true} {
		r := newInboxRun(t, inboxPage("next", false, bad[0], d, "DECOY"), inboxPage("", false, append(bad[1:], a)...))
		r.outTTY = tty
		r.check(t, 1, "open", "GET GET")
		left, right := d.Request.Rendered.Text, a.Request.Rendered.Text
		if tty {
			left, right = inboxInner(left), inboxInner(right)
		}
		if r.out.String() != left+right || r.diag.String() != fmt.Sprintf("Test notice\nclosed_escalation_count=2\nfishhawk inbox: skipped 1 unsupported rows\nfishhawk inbox: omitted %d damaged requests\n", len(bad)) {
			t.Error("damage changed valid output, continuation or totals")
		}
		r = newInboxRun(t, inboxPage("", false, bad[0]))
		r.outTTY = tty
		r.check(t, 1, "open", "GET")
		if r.out.Len() != 0 {
			t.Error("only damaged request printed")
		}
		inboxContains(t, r.diag.String(), "omitted 1 damaged")
	}
}

func TestInboxReceipts(t *testing.T) {
	f := loadInbox(t)
	for _, verb := range []string{"answer", "dismiss"} {
		state := verb + "ed"
		args := append(inboxArgs(verb), "--repo=acme/app", "--yes")
		for _, mark := range []string{"absent", "null", "false", "true"} {
			t.Run(verb+"/"+mark, func(t *testing.T) {
				res := f.response(state)
				text := reframeInbox(res.Request.Rendered.Text)
				if mark == "null" {
					text = strings.Replace(text, res.Request.Reference, "unresolved reference", 1)
				}
				res.Request.Rendered.Text = text
				res.Confirmed = nil
				body := inboxJSON(res)
				want := "unknown"
				if mark != "absent" {
					body = `{"confirmed":` + mark + "," + body[1:]
				}
				if mark == "true" || mark == "false" {
					want = mark
				}
				r := newInboxRun(t, body)
				r.check(t, 0, state, "POST", args...)
				if r.out.String() != text {
					t.Error("redirected receipt lost envelope bytes")
				}
				inboxContains(t, r.diag.String(), res.Request.Kind+" "+res.Request.Reference, "state="+state, "credential_kind=static", "confirmed="+want,
					"answered_by_raiser=false", "non_session_credential=true", "not_sitting_captain=true")
			})
		}
		t.Run(verb+"/missing-flags", func(t *testing.T) {
			res := f.response(state)
			res.Flags = nil
			r := newInboxRun(t, inboxJSON(res))
			r.check(t, 0, state, "POST", args...)
			inboxContains(t, r.diag.String(), "answered_by_raiser=unknown", "non_session_credential=unknown", "not_sitting_captain=unknown")
		})
		for _, mode := range []string{"empty", "damaged", "control", "missing", "wrong-target", "wrong-kind", "wrong-state", "wrong-attribution", "short", "failed"} {
			t.Run(verb+"/"+mode, func(t *testing.T) {
				res := f.response(state)
				switch mode {
				case "empty":
					res.Request.Rendered.Text = ""
				case "damaged":
					res.Request.Rendered.Text += "DECOY"
				case "control":
					res.Request.Rendered.Text = strings.Replace(res.Request.Rendered.Text, "Outcome:", "DECOY\rOutcome:", 1)
				case "wrong-target":
					res.Request.Repository = "bad/DECOY"
					res.Request.Reference = "bad/DECOY " + res.Request.ID
					res.Request.Rendered.Text = strings.ReplaceAll(res.Request.Rendered.Text, "acme/app", "bad/DECOY")
				case "wrong-kind":
					res.Request.Kind = "DECOY"
				case "wrong-state":
					res.Request.State = "open"
				case "wrong-attribution":
					res.Request.Rendered.Text = strings.Replace(res.Request.Rendered.Text, res.Request.Reference, "bad/DECOY D8", 1)
				}
				body := inboxJSON(res)
				if mode == "missing" {
					body = strings.Replace(body, `"rendered"`, `"DECOY"`, 1)
				}
				r := newInboxRun(t, body)
				want := "damaged reply receipt"
				if mode == "short" || mode == "failed" {
					r.writer = inboxFault{mode == "short"}
					want = "cannot write reply receipt"
				}
				r.check(t, 1, state, "POST", args...)
				inboxContains(t, r.diag.String(), want, uncertain, "Inspect history for acme/app")
				if r.out.Len() != 0 || strings.Contains(r.diag.String(), "confirmed=") {
					t.Error("reported damaged receipt")
				}
			})
		}
	}
}

func TestInboxConfirmation(t *testing.T) {
	f := loadInbox(t)
	sentinel := filepath.Join(t.TempDir(), "executed")
	for _, tc := range []struct {
		name, preview, state, input string
		args, want                  []string
	}{
		{"recommended", "decision", "answered", " Y  \n", []string{"answer", "D7", "A"}, []string{"Selected: A (recommended) — Release"}},
		{"second", "decision", "answered", "  YeS \n", []string{"answer", "D7", "B", "--reason=one\ntwo"}, []string{`Selected: B — Wait \u00B7 review — tomorrow`, `Reason: "one\ntwo"`}},
		{"other", "decision", "answered", "yes\n", []string{"answer", "D7", "other", "--text=x\n\ty", "--reason=a"}, []string{`Other: "x\n\ty"`, `Reason: "a"`}},
		{"done", "action", "done", "yes\n", []string{"answer", "A3", "done", "--reason=checked"}, []string{"Answer: done", `Reason: "checked"`}},
		{"declined", "action", "declined", "y\n", []string{"answer", "A3", "declined", "--reason=can't"}, []string{"Answer: declined", `Reason: "can't"`}},
		{"default", "action", "dismissed", "yes\n", inboxArgs("dismiss"), []string{"Dismiss: moot", `Note: "moot"`}},
		{"override", "action", "dismissed", "yes\n", append(inboxArgs("dismiss"), "--note=test\x1b"), []string{"Dismiss: moot", `Note: "test\x1b"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := f.response(tc.preview)
			text := reframeInbox(res.Request.Rendered.Text)
			text = strings.ReplaceAll(text, "Release the migration?", "B — distraction?")
			text = strings.ReplaceAll(text, "The staging run finished.", "A — distraction")
			if tc.name == "declined" {
				text = strings.Replace(text, "raiser-supplied, not checked by Fishhawk: `git tag --list`\n", "", 1)
			} else {
				text = strings.ReplaceAll(text, "git tag --list", "touch "+sentinel)
			}
			res.Request.Rendered.Text = text
			receipt := inboxEcho(f, res.Request.ID, tc.state, true)
			r := newInboxRun(t, inboxJSON(res), inboxJSON(receipt))
			r.inTTY, r.outTTY = true, true
			r.input = strings.NewReader(tc.input)
			r.check(t, 0, tc.state, "GET POST", append(tc.args, "--repo=acme/app")...)
			r.checkHeader(t, true)
			if !strings.HasPrefix(r.atRead, inboxInner(text)) || !strings.HasSuffix(r.atRead, "Send reply? [y/N] ") || r.reads != 1 {
				t.Errorf("preview at read = %q", r.atRead)
			}
			inboxContains(t, r.atRead, tc.want...)
			inboxContains(t, r.out.String(), inboxInner(receipt.Request.Rendered.Text), "confirmed=true")
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatal("preview executed command")
			}
		})
	}
	for _, verb := range []string{"answer", "dismiss"} {
		for _, command := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/label-command-%t", verb, command), func(t *testing.T) {
				res := f.response("action")
				step := inboxCommand + "Check the release tag."
				text := strings.Replace(res.Request.Rendered.Text, "Check the release tag.", step, 1)
				if !command {
					text = strings.Replace(text, inboxCommand+"`git tag --list`\n", "", 1)
				}
				res.Request.Rendered.Text = text
				state, args := "dismissed", inboxArgs("dismiss")
				if verb == "answer" {
					state, args = "done", []string{"answer", "A3", "done"}
				}
				r := newInboxRun(t, inboxJSON(res), inboxJSON(inboxEcho(f, "A3", state, true)))
				r.inTTY, r.outTTY = true, true
				r.check(t, 0, state, "GET POST", append(args, "--repo=acme/app")...)
				r.checkHeader(t, true)
				inboxContains(t, r.atRead, step, "Send reply?")
				if strings.Contains(r.atRead, "`git tag --list`") != command {
					t.Error("wrong command preview")
				}
			})
		}
		for _, tc := range []struct{ name, input string }{
			{"no", "no\n"}, {"extra", "yes please\n"}, {"prefix", "ye\n"}, {"suffix", "y!\n"}, {"blank", "\n"}, {"unrelated", "maybe\n"}, {"eof", ""}, {"partial", "yes"}, {"read-error", ""}, {"short", "yes\n"}, {"failed", "yes\n"},
		} {
			t.Run(verb+"/"+tc.name, func(t *testing.T) {
				r := newInboxRun(t, inboxPair(f, verb, true)...)
				r.inTTY, r.outTTY = true, true
				r.input = strings.NewReader(tc.input)
				want := "cancelled"
				switch tc.name {
				case "read-error":
					r.input = io.MultiReader(strings.NewReader("yes"), iotest.ErrReader(io.ErrUnexpectedEOF))
				case "short", "failed":
					r.writer = inboxFault{tc.name == "short"}
					want = "cannot write preview"
				}
				r.check(t, 1, "open", "GET", append(inboxArgs(verb), "--repo=acme/app", "--yes")...)
				inboxContains(t, r.diag.String(), want)
				if (r.reads > 0) != (want == "cancelled") {
					t.Errorf("unexpected reads %d", r.reads)
				}
			})
		}
	}
}

func TestInboxPreviewRefusal(t *testing.T) {
	f := loadInbox(t)
	for _, tc := range []struct{ name, want string }{
		{"repository", "repository mismatch"}, {"id", "ID mismatch"}, {"kind", "kind mismatch"}, {"reference", "reference mismatch"},
		{"state", "not open"}, {"attribution", "attribution"}, {"unresolved", "attribution"}, {"missing", "envelope"}, {"malformed", "envelope"},
		{"header", "block does not match"}, {"blank-question", "question or step"}, {"blank-step", "question or step"},
		{"missing-question", "incomplete preview"}, {"missing-step", "incomplete preview"}, {"stored-step", "incomplete preview"}, {"bare-command", "incomplete preview"}, {"control", "invalid preview envelope"},
		{"options", "malformed preview options"}, {"no-key", "missing preview choice"}, {"duplicate", "ambiguous preview choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview, verb := "decision", "answer"
			if strings.HasSuffix(tc.name, "step") || tc.name == "bare-command" {
				preview, verb = "action", "dismiss"
			}
			res := f.response(preview)
			v := &res.Request
			text := strings.ReplaceAll(v.Rendered.Text, "github:bob", "DECOY")
			switch tc.name {
			case "repository":
				v.Repository, v.Reference = "other/repo", "other/repo D7"
				text = strings.ReplaceAll(text, "acme/app", "other/repo")
			case "id":
				v.ID, v.Reference = "D8", "acme/app D8"
				text = strings.ReplaceAll(text, "D7", "D8")
			case "kind":
				v.Kind = "action"
			case "reference":
				v.Reference = "acme/app D8"
			case "state":
				v.State = "answered"
			case "attribution":
				text = strings.Replace(text, "acme/app D7", "acme/app D8", 1)
			case "unresolved":
				text = strings.Replace(text, "acme/app D7", "unresolved reference", 1)
			case "missing":
				text = ""
			case "malformed":
				text += "DECOY"
			case "header":
				text = strings.Replace(text, "DECISION D7", "DECISION D8", 1)
			case "blank-question":
				text = strings.Replace(text, "Release the migration?", "  ", 1)
			case "blank-step":
				text = strings.Replace(text, "Check the release tag.", "", 1)
			case "missing-question":
				text = strings.Replace(text, "Release the migration?\n", "", 1)
			case "missing-step":
				text = strings.Replace(text, "Check the release tag.\n", "", 1)
			case "bare-command":
				text = strings.Replace(text, "`git tag --list`", "DECOY", 1)
			case "stored-step":
				text = strings.Replace(text, "Check the release tag.", inboxCommand+"`DECOY`", 1)
			case "control":
				text = strings.Replace(text, "Release the migration?", "DECOY\x1b[2J", 1)
			case "options":
				text = strings.Replace(text, "(recommended)", "(forged)", 1)
			case "no-key":
				text = strings.Replace(text, "A (recommended)", "C", 1)
			case "duplicate":
				text = strings.Replace(text, " · B —", " · A —", 1)
			}
			v.Rendered.Text = text
			r := newInboxRun(t, inboxJSON(res), inboxPair(f, verb, true)[1])
			r.inTTY, r.outTTY = true, true
			r.check(t, 1, "open", "GET", append(inboxArgs(verb), "--repo=acme/app")...)
			inboxContains(t, r.diag.String(), tc.want)
			if r.out.Len() != 0 || r.reads != 0 {
				t.Error("preview refusal must not print, prompt or read")
			}
		})
	}
}

type inboxWriteFault struct {
	io.Writer
	match string
}

func (w inboxWriteFault) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(w.match)) {
		return 0, io.ErrClosedPipe
	}
	return w.Writer.Write(p)
}

func TestInboxPromptFailure(t *testing.T) {
	f := loadInbox(t)
	for _, mode := range []string{"flush", "write"} {
		t.Run(mode, func(t *testing.T) {
			r := newInboxRun(t, inboxPair(f, "answer", true)...)
			r.inTTY, r.outTTY = true, true
			want := "cannot write prompt"
			if mode == "flush" {
				// A pipe posing as a terminal fails the discard ioctl. If the
				// failure is ignored, the queued yes would submit a reply.
				rd, wr, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer rd.Close()
				if _, err := wr.WriteString("yes\n"); err != nil {
					t.Fatal(err)
				}
				wr.Close()
				inboxStdin = rd
				want = "cannot discard pending terminal input"
			} else {
				r.writer = inboxWriteFault{&r.out, "Send reply?"}
			}
			r.check(t, 1, "open", "GET", "answer", "D7", "A", "--repo=acme/app")
			inboxContains(t, r.diag.String(), want)
			if strings.Contains(r.out.String(), "Send reply?") || r.reads != 0 {
				t.Error("prompted or read after failure")
			}
		})
	}
}

func TestInboxReceiptMetadataFailure(t *testing.T) {
	f := loadInbox(t)
	r := newInboxRun(t, inboxPair(f, "answer", true)...)
	r.inTTY, r.outTTY = true, true
	r.writer = inboxWriteFault{&r.out, " credential_kind="}
	r.check(t, 1, "answered", "GET POST", "answer", "D7", "A", "--repo=acme/app")
	inboxContains(t, r.diag.String(), "cannot write reply metadata", uncertain, "Inspect history")
}
