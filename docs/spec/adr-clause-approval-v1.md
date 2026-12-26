# ADR clause approval bytes, version 1

This offline pilot defines the immutable preimages for manual approval of
[clause declarations](adr-clauses-v1.md) under
[ADR-170](https://github.com/kuhlman-labs/fishhawk/issues/6354)
([ratification receipt](https://github.com/kuhlman-labs/fishhawk/issues/6354#issuecomment-7672984634)).
The encodings carry evidence outside the candidate record, index and
declaration. They introduce no repository configuration.
A digest identifies bytes. Establishing authority also requires an independent
authenticated snapshot of the applicable acts, their locations and the
historical Captain. A candidate receipt, a matching digest or approval of
the source record alone cannot supply that evidence. Issue roles confer
no authority. Product approval leaves declaration authority `INCOMPLETE`.

The Captain must explicitly approve the statement digest on its source
issue or the manifest digest on the independently designated batch issue.
Check both locations when a designation exists. For `github` on `github.com`
with repository ID `1225682426`, the sole batch issue is
[#6347](https://github.com/kuhlman-labs/fishhawk/issues/6347).

Both formats use UTF-8 without a BOM, LF between lines and exactly one final
LF. Hash the entire preimage with SHA-256, including the version and final LF.
Every SHA-256 value below is exactly 64 lowercase hexadecimal digits. Reject
padding, blank lines, CR, extra data and any alternative spelling of a key
or version. Changes to either encoding require a new version.

## Statement

Line 1 is `adr-clause-statement-v1`. Each following line is exactly
`key=value`, once in the order shown. Values are nonempty and single-line.

| Key | Value |
| --- | --- |
| `provider` | Forge provider identifier (`^[a-z][a-z0-9_-]*$`) from the independent [ADR-105 D1](../adr/105-repository-identity-forge-id.md) identity. |
| `host` | That identity's forge host, including any explicit port (1 through 65535 in unpadded decimal). |
| `repo_id` | Immutable numeric forge repository ID in positive decimal without a sign or leading zeros. |
| `adr_id` | Record ID matching `^ADR-[0-9]{3,}$`. Preserve every digit. |
| `issue` | Exact front-matter HTTPS issue URL on that host, with one or more nonempty repository path segments followed by `/issues/` and an unpadded positive decimal number. Reject credentials, whitespace, query and fragment. |
| `region_sha256` | H of the [ADR-113 D3](../adr/113-forge-verified-adr-ratification.md) region after the H1 and blank line. Convert CRLF to LF, strip only trailing document whitespace and append one LF before hashing. |
| `declaration_sha256` | SHA-256 of the complete original declaration file. Include whitespace, member order, exclusions and explicit empty lists. Never reserialize JSON for this hash. |

The following statement binds the [tools example](examples/adr-clauses-v1/004-tools.md)
and [its declaration](examples/adr-clauses-v1/clauses/004.json) in a synthetic
repository. Its digest is `ae30bafb13b76ff7dfa95c6b0d62899c8cdfd88919d5557afd320b6f20cadeb6`.

```text
adr-clause-statement-v1
provider=github
host=forge.example
repo_id=42
adr_id=ADR-004
issue=https://forge.example/orchard/archive/issues/104
region_sha256=be03ba72d77c73e4c0386cf3d103c83e1d30fbf055285090e6cdd3fc21074ec4
declaration_sha256=c4e077fc8f57b550a71c427e5ad4d7944666a826a7254790c5a92098db077422
```

## Manifest

Line 1 is `adr-clause-manifest-v1`. Follow it with 1 through 64 distinct
statement digests, one per line, in strictly ascending byte order. A member
must resolve to a statement. Nesting is invalid. Even a singleton manifest
has its own digest and requires the designated batch location.

The digest of this example is `d71aef8f49c2687e95e9c69e1be4b30eb2b602f061eb8674a38493fe8dd1da51`.

```text
adr-clause-manifest-v1
ae30bafb13b76ff7dfa95c6b0d62899c8cdfd88919d5557afd320b6f20cadeb6
```

The four statements for the [example archive](examples/adr-clauses-v1/index.json)
use the same repository identity as the tools statement. In digest order they
produce this manifest with SHA-256
`01feedba0dc28a04c809b69acca058d97af32033425ce784adee3c4992854231`.

```text
adr-clause-manifest-v1
3e777653a29ecb97fe6d5d423fbe932d6941e85a9ee55d866159248d2e240042
a87d49a7442c205cbcc5bba4bec07154d90d9d294a67f948a35f47fc4dabbb49
ae30bafb13b76ff7dfa95c6b0d62899c8cdfd88919d5557afd320b6f20cadeb6
b43afef4b19eb8825803433d6645622502e7a5f0a78f58cb2744fdc45c6384ec
```

## Verification and comparison

For each named digest, including both sides of a replacement, obtain the
preimage from the independent snapshot. Recompute the digest, decode strictly
and require byte equality with the canonical encoding. Repeat for every
manifest member. Never fill gaps from candidate bytes. Retain the enclosing
digest for displacement, its verified version, the individual digest for
comparison and each reason with its cause. A missing,
substituted or invalid preimage leaves membership or relevance unknown.
Leave the version and member unset for an unverified envelope. A verified
manifest retains both even for a missing member. Report that uncertainty
alongside independently verified members.

Compare each statement to the independently identified repository and one
pinned record. The binding key is the first six fields. A different ADR is
unrelated to this record. A different repository or source issue is an
identity mismatch. A different H on the same identity is stale. For a current
key, a matching declaration digest is exact. A different digest is a
competitor and cannot authorize the candidate. Keep all such alternatives,
even within a single batch. Where comparison lacks required facts, retain
an unknown use unless other evidence establishes irrelevance. Neither a
changed declaration nor a stale member invalidates exact siblings.

These classifications supply evidence for reconciliation. They grant no
authority, infer no source status and change no product gate or reviewer input.
