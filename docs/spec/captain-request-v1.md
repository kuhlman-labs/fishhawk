# Captain request `captain-request-v1`

The raise body of a captain request: a typed `decision` or `action` addressed to a repository's captain, with typed blockers, retirement predicates and one reply. Implements [ADR-159](../adr/159-captain-requests.md) D1; filed as [E119.1 / #5933](https://github.com/kuhlman-labs/fishhawk/issues/5933).

- Canonical schema: [`captain-request-v1.schema.json`](captain-request-v1.schema.json)
- Go validator: `backend/internal/captainrequest` (`ParseRaise`, `ValidateRaise`, `ValidateAnswer`, `ValidateClose`). The package contract, defaults and residuals are in [`backend/internal/captainrequest/README.md`](../../backend/internal/captainrequest/README.md).
- Valid fixtures: `backend/internal/captainrequest/testdata/raise-decision.json`, `raise-action.json`

A captain request is not a crew message and not a plan artifact. An answer is an instruction to the raiser within the raiser's existing authority. It authorizes no act, satisfies no gate and becomes no plan or prompt text (ADR-159 D3), so the schema declares no authority vocabulary.

## No mirror

`scripts/sync-schemas` routes this file through a `captain-request-*.schema.json` arm that **copies nothing**. The arm exists only so the unrecognized-schema warning does not fire.

- The Go validator is the runtime enforcement. It applies every rule below, including the ones the schema cannot express.
- `backend/internal/captainrequest/schema_test.go` reads this canonical file directly. It pins closure at every level, the absence of authority vocabulary, field parity with the Go types in both directions, enum parity, the default bounds, and that both fixtures pass the schema (formats asserted) and `ParseRaise`.
- A mirror would be a new sync destination. `backend/internal/basedelta`'s `TestSchemaSyncDestinationsCoveredByDeclaration` refuses one until the live `.fishhawk/workflows.yaml` `verdict_transfer` block declares it. A later change that ships an embedded copy lands that declaration first.

## Fields

Server-derived fields are not members: `id`, `raised_by`, `raised_at`, `state` and the answer. A body naming `id`, in any letter case, is refused `captain_request_id_not_settable`. Any other unknown member, at any level, is refused `captain_request_invalid`. Member names are matched exactly, as the schema matches them: a case variant such as `Question` is an unknown member, although Go's `encoding/json` alone would accept it.

| Field | Type | Kind | Notes |
|---|---|---|---|
| `kind` | `decision` \| `action` | both, required | |
| `repository` | string | both, required | `owner/name`: two or more `/`-separated segments of `[A-Za-z0-9._-]`, 3–255 bytes (crew-message-v1's `anchor.repository` grammar) |
| `question` | line, ≤ 500 | decision, required | refused on an action |
| `options` | array of `{label, recommended}`, 2–6 | decision, required | refused on an action. The server keys them `A`, `B`, … in order, so a body `key` is an unknown member. `label` is a line, ≤ 200. Exactly one is `recommended` |
| `step` | line, ≤ 500 | action, required | refused on a decision |
| `command` | line, ≤ 500 | action, optional | displayed verbatim, never executed by Fishhawk; refused on a decision |
| `detail` | text, ≤ 4000 runes and ≤ 60 lines | both, optional | shown only when expanded |
| `blocks` | array of `{kind, ref}`, ≤ 16 | both, optional | see [References](#references) |
| `retire_when` | array of `{predicate, ref \| at}`, ≤ 8 | both, optional | see [References](#references) |
| `topic` | line, ≤ 64 | both, optional | collapse key |
| `supersedes` | request ID | both, optional | an open request raised by the same subject |
| `seat_label` | line, ≤ 40 | both, optional | self-declared; see [Seat label](#seat-label) |

The bounds are the shipped defaults (`captainrequest.DefaultLimits`). Lengths are counted in Unicode code points, as JSON Schema counts them. A present member is never `null` or `""`: the schema's types and `minLength` refuse both, and the Go validator refuses both before its typed decode, which would read them as absent. A member that the kind forbids is refused by presence, so an action naming `"options": []` is refused.

## Text rules

Every single-line field refuses (ADR-159 D1): `question`, `step`, option `label`, `command`, `topic`, `seat_label` and every `ref`. They refuse:

- invalid UTF-8. The raw body is checked before any decode, because decoding would replace the byte with U+FFFD;
- line breaks: `\n`, `\r`, U+0085, U+2028, U+2029;
- every other Unicode `Cc` control character, tab included;
- the backtick;
- every Unicode `Cf` format character, which includes the bidirectional controls (U+202A–U+202E, U+2066–U+2069, U+200E, U+200F) and the zero-width characters (U+200B–U+200D, U+2060, U+FEFF);
- the reserved glyphs U+2691 (⚑) and U+25B6 (▶).

`detail` follows the same rules, except that it may contain `\n` (not `\r`). The same rules apply to answer `other` text, to answer reasons and to withdrawal and dismissal notes.

`command` also refuses a run of three or more `<` or three or more `>` (rule `delimiter_run`); a heredoc `<<` and an append `>>` pass. The rule derives from ADR-159 D6, as the backtick rule does: the command code span carries its bytes unchanged, and the `CAPTAIN REQUEST` envelope neutralizes such runs, so a command carrying one is refused at raise rather than delivered altered. No other field takes this rule.

The schema expresses only the line-break and backtick part of these rules, through the `line` definition's pattern. The rest, the `command` delimiter-run rule included, are enforced only by the Go validator, so a `check-jsonschema` pass is not a valid raise. Required fields must be non-blank after trimming.

## References

| Kind or predicate | Carries | Grammar |
|---|---|---|
| block `run`, `campaign` | `ref` | a canonical hyphenated UUID |
| block `request` | `ref` | a request ID: `D<n>` or `A<n>`, letter case-insensitive, `n` ≥ 1 with no leading zero and at most 18 digits |
| block `issue`, `pull_request` | `ref` | a positive decimal string, no sign, no `#` |
| `run_merged`, `run_terminal` | `ref`, no `at` | a run UUID |
| `campaign_terminal` | `ref`, no `at` | a campaign UUID |
| `request_closed` | `ref`, no `at` | a request ID |
| `expires_at` | `at`, no `ref` | an RFC 3339 date-time |

`superseded` is the predicate a supersession records. It is never accepted in `retire_when`. The validator returns request IDs in canonical form, so `d7` becomes `D7`.

The grammar is checked here. Resolution is checked by the raise: run, campaign and request references must resolve in the request's account and repository, and `expires_at` must lie within the horizon. The issue and pull-request numbers are display references.

## Seat label

A label is refused when, trimmed and compared case-folded, it contains a crew-role name (`crewmessage.AllRoles`), `captain` or `system`. Containment is literal, so ADR-159's own example `C10 first officer` passes: the role name is `first_officer`. The label confers nothing and is displayed as self-declared. The residuals are listed in the package README.

## Replies and closes

These bodies are not part of this schema. The routes exist (#5934): `POST /v0/captain-requests/{id}/answer`, `/withdraw` and `/dismiss` (`docs/api/v0.openapi.yaml`). The rules live in `ValidateAnswer` and `ValidateClose`, and the routes add a strict member check (`backend/internal/server/docs/crew.md` § Captain-request routes).

| Request kind | Choice | Text | Reason |
|---|---|---|---|
| decision | an option key (`A`…), case-insensitive | refused | optional |
| decision | `other` | required | optional |
| action | `done` | refused | optional |
| action | `declined` | refused | required |

A withdrawal or dismissal takes a reason from `moot`, `duplicate`, `answered_elsewhere` and `misaddressed`, and a required note. Text, reasons and notes are lines of at most 500 code points.

## Validating locally

```sh
check-jsonschema --schemafile docs/spec/captain-request-v1.schema.json \
    backend/internal/captainrequest/testdata/raise-decision.json \
    backend/internal/captainrequest/testdata/raise-action.json
```
