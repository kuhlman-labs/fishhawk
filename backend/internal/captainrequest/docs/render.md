# Rendering (ADR-159 D6)

`render.go` is the one server-side renderer of a captain request. It is pure: no I/O and no clock. It produces both textual forms, `Rendered{Markdown, Text}`, for:

- `RenderBlock(r, RenderOptions)`, the D6 block;
- `RenderExpanded(r, RenderOptions)`, the block followed by the expanded lines;
- `RenderLedger(repository, open, closed)`, the `Open` ledger line of one repository. `open` is rendered in the caller's order (#5934 sets ADR-159 D5's total order). `closed` is the caller's recently closed window (`Limits.LedgerWindow`). A request whose repository differs is skipped.

The rendered forms reach an agent only inside the prompt-package `CAPTAIN REQUEST` envelope (#5936's response contract). This file covers the renderer alone.

## Order

The block follows D6 "What binds". In the markdown form each line carries a `> ` quote marker, and the kind word with the ID, the option keys and the `Reply:` / `Outcome:` label carry `**` emphasis. The text form is the same lines without either.

1. **Header (line 1).** The glyph (`⚑` for a decision, `▶` for an action), the kind word and the ID, then the repository. Next come the blocks (`#n` issue, `PR #n`, `run <first 8>`, `campaign <first 8>`, `request <ID>`), omitted when there are none. Then the attribution `from <subject>`, followed by ` (self-declared "<seat_label>")` only when a label exists. `RenderOptions.Stale` appends ` · stale`.
2. **Line 2.** The question or the step.
3. **Line 3.** For a decision, the options, keyed `A`, `B`, … by position, with `(recommended)` on the recommended key. For an action, the command under the fixed label `raiser-supplied, not checked by Fishhawk:` in a code span. An action without a command has no line 3.
4. **Last line.** An open request carries the reply line: the D3 tokens (`<ID> A` … `<ID> other: <text>`, or `<ID> done` | `<ID> declined: <reason>`) and the channels (`record with` `fishhawk inbox answer` `or Needs You`). A closed request carries a fixed-label outcome line and no reply token. The outcome line holds the state, then the choice or `other:` text, the reason or the close reason and note, `superseded by` or the predicate for a retirement, `closed by <subject>`, and `flagged:` with any of `by raiser`, `non-session` and `not sitting captain`.

The expanded view is the block, then `retires when:`, `topic:`, `supersedes:` and `raised:` (each when present), then every `detail` line under the fixed `detail:` prefix. `detail` is never inside the block, so in the expanded view the reply or outcome line is the block's last line, not the output's.

The ledger is one line, for example `⚑ Open · owner/name: D7 · A3   (closed: D6 ✓ (by raiser, non-session) · A2 ✗ · D5 –)`. The marks are `✓` for answered or done, `✗` for declined, `–` for withdrawn, dismissed or retired, and `?` for an unknown state. The two D3 ledger flags, `by raiser` and `non-session`, follow an answered or dismissed ID.

## Escaping

Glyphs, labels, separators, IDs (built from the typed reference), option keys (`OptionKey`, never the stored key), reply tokens and the `raised:` timestamp are writer-owned constants or writer-formatted. Nothing else is concatenated into a label position. Every other value goes through the value path. That covers raiser text, answer text, subjects, the seat label, block refs, predicates, close reasons, `supersedes`, and any kind, state or block kind outside its closed set.

1. **`neutralizeInline`, both forms.** It replaces each Unicode `Cc` rune (`\t`, `\r`, `\n` included), each `Cf` rune (the bidirectional controls and zero-width characters), U+2028, U+2029 and the reserved glyphs U+2691 and U+25B6 with a visible `\uXXXX` escape. No value can open a line, reorder text or forge a header glyph. An invalid UTF-8 byte becomes U+FFFD. `detail` is split on `\n` first, and then each line is neutralized.
2. **Markdown form only.** Every ASCII punctuation character is backslash-escaped ([CommonMark 0.31.2 §2.4](https://spec.commonmark.org/0.31.2/#backslash-escapes)). That defeats emphasis, `[..](..)` links, `<..>` autolinks, raw HTML, entities, table pipes, headings and list markers. No link is ever emitted from a value.
3. **The command.** The command is preserved byte-for-byte because raise refuses backticks and delimiter runs. Its code span fence is one backtick longer than the longest backtick run in the command. The command is space-padded when it begins or ends with a backtick, or begins and ends with a space, since CommonMark strips one space from each side. A constructed command carrying backticks therefore still yields exactly one code span. Only `neutralizeInline` can alter a command, and only for characters raise refuses (the D1 text rules). The delimiter-run rule (`delimiter_run`: three or more `<` or `>`) exists because the envelope neutralizes such runs.
4. **The repository.** A repository matching the grammar is written verbatim in the text form. In markdown only `.` and `_` are escaped, because they are the two grammar characters that can open a construct (a `www.` autolink, `_` emphasis). A repository outside the grammar is an ordinary value.

The text form has no escaping. A value may spell `Reply: …` or a header, and it is told apart by line position: line 1 is the header, and the reply or outcome line is the block's last line. The text form is delivered only inside the envelope.

## Golden files

`testdata/render/{decision,action,ledger,decision-expanded}.{md,txt}.golden` pin the typography: an open decision, an open action, the ledger (2 open, 3 closed covering `✓`, `✗`, `–` and one flagged answer), and an answered decision's expanded view. Changing typography is an implementation change, not an ADR amendment. Regenerate with:

```sh
go test ./backend/internal/captainrequest/ -run TestRender_Golden -update
```

## Controls

| Control | Test | Mutation that turns it red |
|---|---|---|
| markdown escaping | `TestRender_Forgery` | `escapeMarkdown` returns its input |
| inline neutralization | `TestRender_Forgery` | `neutralizeInline` returns its input |
| `detail:` prefix | `TestRender_Forgery` (absolute, not twin-relative) | write detail lines without the prefix |
| detail split before neutralizing | `TestRender_ValuesOutsideTheirGrammar` | neutralize the whole detail as one line |
| command fence and padding | `TestRender_CommandBytesPreserved` | fence fixed at one backtick; no padding; escape the command |
| ledger marks and flags | `TestRenderLedger_MarksAndFlags` | declined mapped to `✓`; drop a ledger flag |
| no reply tokens when closed | `TestRender_ClosedRequestHasNoReplyTokens` | render the reply line whatever the state |
| stale mark | `TestRender_StaleMark` | never append the mark |
| one repository per ledger | `TestRenderLedger_SkipsOtherRepositories` | keep other repositories |
| repository grammar fallback, unknown kind word | `TestRender_ValuesOutsideTheirGrammar` | write every repository verbatim; use the raw kind as the word |
| `command` delimiter-run raise rule | `TestParseRaise_RefusesCommandDelimiterRun` | `hasDelimiterRun` returns false |

`TestRender_Forgery` feeds each payload into each field and checks the block and the expanded view, in markdown and in text. The payloads are a forged header and a forged reply line (markdown-spelled and text-spelled), a markdown link with bare and `www.` URLs, bidirectional and line-separator runes, and an envelope delimiter. The fields are question, step, each option label, command, detail, seat label, raised-by subject, answer other-text, answer reason and close note. Each case asserts the following:

- the line count equals the count for a benign twin with the same `\n` structure;
- there is one header glyph, and it is on line 1;
- the reply or outcome line is the block's last line;
- only the field's own lines differ from the twin, so a question or step payload stays on line 2;
- detail is never inside the block, and every detail line keeps its prefix;
- no raw `Cc`, `Cf` or line-separator rune survives;
- in markdown, no unescaped `](`, `<http`, `://` or `www.` occurs outside the command code span, and the label and emphasized kind word each occur once there. The span's contents are exempt: their bytes are unchanged (D6), and CommonMark parses no link inside a code span.

## Residuals

- **GFM extended autolinks.** [GFM's autolink extension](https://github.github.com/gfm/#autolinks-extension-) is renderer-specific post-processing over text that has already been unescaped, so its behaviour on escaped text varies by implementation. The shipped guarantee is the source-level property the forgery test asserts: no unescaped `://`, `www.`, `](` or `<http` comes from a value.
- **Invisible runes outside `Cc` and `Cf`.** Characters such as U+3164 are not escaped. This is the same residual as the D1 text rules in the package README.
- **Text-form look-alikes.** A text-form value can spell a label. Line position, the envelope and its framing are the boundary.
