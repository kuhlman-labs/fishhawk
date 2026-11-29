---
id: ADR-153
title: "Watch and fleet vocabulary: officer of the watch, and reserved fleet titles"
status: accepted
date: 2026-11-29
issue: https://github.com/kuhlman-labs/fishhawk/issues/5698
supersedes: []
superseded_by: []
amends: ["ADR-080", "ADR-099"]
amended_by: ["ADR-155"]
applies_to: []
---

# ADR-153: Watch and fleet vocabulary: officer of the watch, and reserved fleet titles

## Context

ADR-080 (#3693) defines the crew vocabulary in its Vocabulary table.

ADR-099 (#4331) replaced the table's First officer row and set the naming rule:
- the operator drives runs and campaigns;
- the first officer is the read-only seat;
- nautical titles are reserved for command and oversight (captain and first officer), plus the framing nouns crew, bridge, log and standing orders;
- working roles take functional names;
- identifiers are always the functional lowercase name.

ADR-130 (#4883) reads the table's Fleet row against charter §2 D9 and §3 N9. Charter N7 is retired.

ADR-151 (#5697) adds a repository-level seat. It watches every campaign on one repository and holds a closed set of traffic verbs. The table does not name that role, and the naming rule reserves no title for it.

The improvised sessions that did this work were called "overseer" or "coordinator". Two other roles will also need names: the human across several captains, and the seat across several repositories' watches. Neither is an alpha concern. But an informal name drifts into product vocabulary, which is how one title came to name two roles before ADR-099.

This record decides names only. ADR-151 (#5697) decides the watch seat. The fleet roles have no decided behaviour.

## Options

- **A. A functional name only**, for example "coordinator". That fits ADR-099 D2's rule for working roles. But the role is oversight with bounded authority, the class the nautical titles explain, and the name collides with ADR-130's project coordination.
- **B. A nautical title for the watch, and reserved titles for the fleet roles,** under the rule that already governs captain and first officer (recommended).
- **C. Defer every name until the fleet is built.** The informal terms keep drifting meanwhile.

## Recommendation

**Option B.**

**D1. New vocabulary rows.** The ADR-080 Vocabulary table gains these rows:

| Term | Meaning in Fishhawk |
|---|---|
| Officer of the watch | The crew seat that stands the watch over every campaign on one repository, on the captain's delegation, with a closed traffic grant and no gate decision. One per repository. Governed by ADR-151 (#5697). |
| Commodore | Reserved. The human role across several captains. A commodore takes no repository's gate decision and is not that repository's captain. Its authority is undecided; it needs its own ADR, bounded by ADR-130 D1. Post-alpha. |
| Fleet watch | Reserved. A crew seat across the repositories' watches. What it covers is undecided; it needs its own ADR under ADR-130 D4. Post-alpha. |
| Signal | Reserved. A message between watches. Its form is undecided; it needs its own ADR under ADR-130 D4. Post-alpha. |

The Fleet row ("Many repositories, each with a captain.") and ADR-130's reading of it are unchanged.

**D2. The naming rule (amends ADR-099 D2).**
- **Command titles:** captain. Commodore is reserved.
- **Oversight titles:**
  - first officer: read-only;
  - officer of the watch: bounded traffic authority (ADR-151 (#5697));
  - fleet watch: reserved.
- **Unchanged:** the framing nouns, and the functional names of the working roles.
- **Identifiers** follow the existing form: `watch`. The reserved roles take identifiers when they are decided.
- **Informal terms.** "Overseer" and "coordinator" are informal and are not product terms.

**D3. Product copy.**
- The new titles in D1 are internal vocabulary.
- The watch's product surfaces describe what an act does, in plain words: "watch status", "all stop", "resume", "maintenance window".
- The existing rule for captain and first officer in product copy is unchanged (`docs/BRAND_FOUNDATIONS.md` § Product vocabulary).

**D4. Boundaries.**
- This record names roles and grants none.
- A reserved term carries no authority until an ADR decides it.
- Naming a commodore creates no authority above a repository (ADR-130 D1).

**D5. Where it lives.**
- **`docs/BRAND_FOUNDATIONS.md` § Product vocabulary** gains, with the change that records this ADR:
  - the D2 rule;
  - the officer of the watch, marked internal: its product surfaces use D3's plain descriptions;
  - a separate line headed "Reserved, not product copy" for commodore, fleet watch and signal.

  The section's existing captain and first-officer copy rule is unchanged.
- **`docs/MVP_SPEC.md` §1's crew sentence** gains the watch.
- **No charter text changes.** Whether the watch joins the charter's crew table is the maintainer's own charter amendment, and the reserved terms do not enter it.

## Decision

**Accepted 2026-11-29** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, erratum and hashes in the ratification comment). **Option B**, i.e. D1–D5 as stated in the Recommendation. The record adds the officer of the watch to the ADR-080 Vocabulary table and reserves commodore, fleet watch and signal. It amends ADR-099 D2's list of reserved titles. It names roles and grants none.

## Consequences

- One title per role. The watch has a name before it ships, and the fleet terms are reserved before they drift.
- No behaviour changes.
- **Relationships:**
  - this record amends ADR-080 only by adding the D1 rows;
  - it amends ADR-099 only in D2's list of reserved titles and identifiers;
  - it leaves ADR-099's First officer row and ADR-130's reading of the Fleet row unchanged;
  - it supersedes nothing.

**Relations.**

Amends ADR-080 (#3693) and ADR-099 (#4331). Related: ADR-151 (#5697), ADR-089 (#4149), ADR-097 (#4299), ADR-130 (#4883).

- **Record metadata.** amends: ["ADR-080", "ADR-099"]; supersedes: []; applies_to: []
