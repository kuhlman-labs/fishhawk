# ADR ratification statement v2

This text contract defines the bytes of one approval challenge. The codec
is inert. It enables no ratification method, route, audit write or decision.

## Authority

[ADR-113 D2 and D6](../adr/113-forge-verified-adr-ratification.md) define
the statement and editorial mode. ADR-169, ratified on
[#6353](https://github.com/kuhlman-labs/fishhawk/issues/6353), amends D2
before first release. The [receipt](https://github.com/kuhlman-labs/fishhawk/issues/6353#issuecomment-7672981915)
records the accepted body with H
`fa4c32727814648147e3c33c4726d209aeb4ecda9b7e49b5493c67c3b9995b1c`.
The First Officer checked item 6 against that text. The following 664 bytes
(excluding the terminating LF) have SHA-256
`2e70af64fdbe643958d7385b05529bc3dfc5a2fd17b3131325f83fba535eb710`.

```text
6. From first release replace the statement header with `fishhawk-adr-ratification v2`. Immediately before `repo`, insert three lines in order, `account: <lowercase hyphenated workspace UUID>`, `forge: <provider>:<forge_host>` and `forge_repo_id: <immutable numeric repository ID>`, using ADR-105 D1’s identity. Insert `subject_id: <immutable decimal forge user ID>` immediately after `subject`, matching the authenticated subject on that forge. Define v2 in `docs/spec/` before release. Keep the remaining D2 format. Reject v1 for new approvals. Replace D2’s global-chain instruction with the workspace partition of the run-less chain for all four categories.
```

## Wire grammar

D2 as amended requires UTF-8, the literal first line
`fishhawk-adr-ratification v2`, then the fields below in order. Each field
is its exact key, a colon, one ASCII space and its value. Every line ends
in LF, including the last. No CR, blank lines, extra fields, duplicates or
reordering. The only optional line is `prior_final_body_sha256`.
`Parse` rejects v1 and unknown headers with `ErrLegacyStatement`, then
checks layout before values. Other errors identify the field and reason
(`FieldError`). Re-encoding must reproduce the input byte for byte.

The table includes the issuer's supported spellings. Canonical decimal,
host and path restrictions and character safety are local codec choices.
The issuer must establish the actual identities and bind the challenge to
those bytes. Parsing alone establishes neither identity nor authority.

| Key | Required value |
|---|---|
| `account` | Non-nil workspace UUID in lowercase hexadecimal, hyphenated 8-4-4-4-12. |
| `forge` | `github:` or `gitlab:` followed by a supported host. |
| `forge_repo_id` | Immutable numeric repository ID on that forge. |
| `repo` | Slash-separated path. Exactly two segments for GitHub, at least two for GitLab. Preserve nested owners. No empty, `.` or `..` segments. |
| `issue` | Decimal issue number. |
| `adr` | `ADR-` and at least three ASCII digits. |
| `verdict` | `accept` or `reject`. |
| `subject` | The same provider as `forge`, a colon and a nonempty login. |
| `subject_id` | Immutable numeric user ID for that authenticated subject on the forge. |
| `approvals_sha256` | Digest supplied by the caller. The codec never re-marshals an approvals block. |
| `base_body_sha256` | H of the base tracker body. |
| `final_body_sha256` | H of the final tracker body. |
| `prior_final_body_sha256` | Editorial only. H of the prior ratified body. |
| `date` | Approver's own UTC date, a real calendar date in `YYYY-MM-DD`. |
| `nonce` | Nonempty base64url as issued, raw or correctly padded. No size or entropy policy here. |
| `expires` | RFC 3339 UTC as issued, `YYYY-MM-DDTHH:MM:SS`, optional decimal point and one or more fractional digits, then `Z` or `+00:00`. Preserve all digits and offset. Refuse `-00:00`. |

All values are nonempty valid UTF-8. Reject Unicode White_Space, controls
(Cc), format characters (Cf), U+2028, U+2029 and the substring `<!--`.
No trimming, case folding or normalization. Decimal numbers match
`[1-9][0-9]*` in full, with no integer-width limit. Each digest is exactly
64 lowercase hexadecimal digits. #6357 owns approvals blob SHA and digest
handling, nonce consumption and expiry enforcement.

Host labels are nonempty lowercase ASCII letters, digits or hyphens, separated
by dots. No edge hyphens or all-digit final label. Refuse unsupported hosts
as `unsupported_forge_host`, including ports, dotted-decimal and bracketed IP
literals and Unicode labels. Hex-form labels such as `0x7f000001` are accepted.
[#5327 offline identity](../../backend/internal/repoidentity/README.md)
preserves ports. Never strip a port or treat an allow-list as identity.
#5329 must settle serving authority and host compatibility before activation.

## Body hashes and compatibility

H takes SHA-256 after converting CRLF to LF, trimming Unicode White_Space
only at the document end and appending one LF. Preserve all other bytes,
including a trailing U+001F. `RegionSHA256` in
[backend/internal/adrclause/source.go](../../backend/internal/adrclause/source.go)
is a second implementation of H. #4637 owns a shared conformance test over
the same vectors.

Only presence of the prior digest selects editorial mode. It must be valid
and the base and final digests must match. Equal digests without a prior are
ordinary. D6 preserves the Recommendation, Decision and record-metadata line
byte for byte, with no re-rendering. Equal H cannot prove those bytes or a
prior application.

The body checks are **STRICTER than ADR-113** and refuse ADR-113's own body,
which contains indented fences. The campaign coordinator accepted this subset
on 2026-12-25 for inert code only. Activation is blocked until the Captain
rules on these stricter checks under #6358.

- Incidental headings containing “decision” can trigger `decision_alias`.
- Indented and container fences, setext headings and line-start HTML can
  prevent rendering.
- Editorial comparison also refuses a decorated Recommendation heading such
  as `## Recommendation (decided now)`.
- Control, format and bidi characters in the **base body** are hashed but
  are not refused as a character class. #6358 must settle this and body
  compatibility, including mid-line HTML, before activation.

## Synthetic examples

Each example includes the LF immediately before the closing fence.

### Ordinary

```text
fishhawk-adr-ratification v2
account: 3f2a6c1e-8b4d-4e7a-9c5f-1d2e3f4a5b6c
forge: github:github.com
forge_repo_id: 123456789
repo: octo-example/decisions
issue: 4242
adr: ADR-999
verdict: accept
subject: github:octo-approver
subject_id: 583231
approvals_sha256: 01ba4719c80b6fe911b091a7c05124b64eeece964e09c058ef8f9805daca546b
base_body_sha256: 911169ddaaf146aff539f58c26c489af3b892dff0fe283c1c264c65ae5aa59a2
final_body_sha256: 12df02156625bc3e04c2cfcb5460807a07fd50199a41abf30aa1bf78abd444fe
date: 2026-12-13
nonce: Zm9yZ2UtdmVyaWZpZWQtcmF0aWZpY2F0aW9u
expires: 2026-12-13T14:15:00Z
```

### Editorial

```text
fishhawk-adr-ratification v2
account: 0b9c8d7e-6f5a-4b3c-8d2e-1f0a9b8c7d6e
forge: gitlab:gitlab.example.com
forge_repo_id: 4711
repo: platform/governance/adrs
issue: 17
adr: ADR-999
verdict: accept
subject: gitlab:jdoe
subject_id: 4096
approvals_sha256: 01ba4719c80b6fe911b091a7c05124b64eeece964e09c058ef8f9805daca546b
base_body_sha256: 770423513bd0765c18e500000baec91976bcd8267a245437b32572665c6ac370
final_body_sha256: 770423513bd0765c18e500000baec91976bcd8267a245437b32572665c6ac370
prior_final_body_sha256: 9f2e813b5986f8c130d12544d87c621a1d0c12ecb5ab0120c88f448e4e36ab2d
date: 2026-12-13
nonce: ZWRpdG9yaWFsLXBhc3M=
expires: 2026-12-13T14:15:00.5+00:00
```
