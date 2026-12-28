---
id: ADR-180
title: "Operator publication of a human-led pull request as the app"
status: accepted
date: 2026-12-27
issue: https://github.com/kuhlman-labs/fishhawk/issues/6575
supersedes: []
superseded_by: []
amends: ["ADR-035", "ADR-146"]
applies_to: []
---

# ADR-180: Operator publication of a human-led pull request as the app

## Context

Repository citations are to main at `12be68f1`.

This repository declares `human_led_change` (`.fishhawk/workflows.yaml:1188-1219`): one human review stage that needs a pull request, with an approval gate of one listed member and `not: [author, agent]`. No Fishhawk operation opens that pull request. When the only listed member opens it, the forge refuses that member's own approval, and the change can land only by an administrator merge that skips the approval.

Several earlier pull requests avoided this by opening as the app outside any supported operation. The audit log of one of them, run 925c9e95, records no author exception at the merge, although the approver's own account had written the commit. The author rule excludes a pull request opener who is a user, and recorded vouchers (`backend/internal/server/forge_approval.go:569-592`). The app was the opener and nobody had vouched, so nobody was excluded.

ADR-146 (#5260) D2 lists "an operator-authored change (what `human_led_change` carries today)" as a candidate of its PR adoption family. Its D1 allows no product build for that family, beyond what ADR-121 (#4727) already decides, before the ADR for Direction (a) is ratified. ADR-035 A1 leaves the attribution of adopted commits to that direction. #5444 asks for a supported operation. This record decides only what that operation needs.

## Options

1. **Wait for all of Direction (a).** It also covers dependency updates, contributor pull requests and agent changes to an adopted pull request. Until then the sole-reviewer problem stays.
2. **Decide operator publication alone.** One server operation, for the operator's own commits in the run's own repository, on a one-stage human-led workflow. The rest of Direction (a) stays open.
3. **Give the operator an app token.** The calling session would hold a credential that can do far more than open one pull request.
4. **Approve from a second account of the same person.** That hides the author instead of recording them.

## Recommendation

Adopt option 2.

1. **Scope.** Fishhawk may offer one operation that publishes an operator's existing branch as a pull request opened by the app. The run's admitted workflow has exactly one stage, a human review with a required pull request input and exactly one approval gate. That gate declares a non-empty `members` list, `count: 1` and `not: [author, agent]`. The branch and its base are in the run's own repository. Anything else is refused. No agent stage, delegated approval or delegated merge is allowed on this route.
2. **Caller.** The caller passes the run's account check with a server-verified operator credential that is bound to a forge identity and carries `write:stages`, the scope a vouch needs. Anonymous, static, run-bound, agent and delegated identities are refused.
3. **Attribution.** The caller declares the exact head and every commit between the base and that head as their own change, with a reason. The server reads the complete list from the forge. It refuses any difference, a truncated or failed read, and a commit whose author the forge attributes to a bot, an app or another account. A commit the forge attributes to nobody is allowed and listed in the record. The server records one ADR-035 A1 vouch by the caller for each commit. This extends that amendment to these heads and to no other adopted head. The app as opener never replaces that author.
4. **Order.** The server records the intent, then every vouch, before it asks the forge to create the pull request, and the outcome after. If a vouch is not recorded, no pull request is created or linked. The server confirms the head again before it links the pull request. A repeated call for the same head completes the missing steps and never creates a second pull request.
5. **Merge hold.** Fishhawk merges the app-opened pull request of a run in this scope only when every commit between the base branch and the current head was declared and vouched under points 2 and 3 on that run, or is a clean advance ADR-112 R1(a) recognizes. A vouch recorded any other way does not satisfy this hold. A missing declaration, a changed base branch or a failed read holds the merge. This applies however the pull request was linked to the run. Every other new commit needs a new declaration and a new approval. A pull request this operation published stays bound to its publishing run: Fishhawk refuses to merge it through another run, or when it cannot establish whether another run published it.
6. **Approval.** ADR-112 R1 and R2 apply unchanged. The single-maintainer exception in R1(b), which ADR-121 D4.2 preserves, admits the caller's own approval only when the caller is a recorded voucher, the effective `members` are exactly the caller, the effective count is one, and no escalation raised the count or added a group. It is recorded on `merge_queue_authorized`. Otherwise the caller cannot approve. An effective count above one holds this route, because the forge check proves one qualifying approval and not a larger quorum.
7. **No further authority.** The operation opens a pull request, or links or updates one that it opened for the same run. It never approves, merges, queues a merge, arms auto-merge, closes a pull request or pushes a commit. A pull request opened by anyone else is refused. ADR-121's controls on protected changes stay independently binding, and publication is neither an authorization nor an adoption under them.
8. **Credential and evidence.** The server uses the app credential itself. No response, error, log or audit entry carries it or anything that can mint it. A verification result supplied by the caller is recorded as the caller's claim. It never counts as a runner's verification or a merge-candidate pass.

**ADR-121's rollout note.** That note says this repository's gate needs `not: [agent]` instead of `not: [author, agent]`, "so that the Captain can adopt a change he vouched" (`docs/adr/121-protected-judge.md:188`). The merge check reads its author rule from this same gate, so following the note would drop that rule for every member, while D4.2 requires it. The gate keeps `not: [author, agent]`, and the note is withdrawn. ADR-121 D5 describes a built-in adoption gate and states no author rule. The note assumed that adoption would use the review gate; this record reads D5's gate as separate from it. This record adds no author rule to D5, so the withdrawal does not stop the Captain from adopting a change the Captain vouched.

**ADR-146.** This record amends ADR-146 D1, D5 and its Decision to permit the operation in points 1 to 8 before Direction (a) is ratified, including the head binding it needs. What they already allow for building ADR-121's own decisions stands, except that every ADR-146 reference to ADR-121's instance fix, including the one in Direction (a), is read as withdrawn with the note. Every other restriction on family 2 builds and presets stands. Dependency updates, contributor pull requests, other repositories' branches, agent changes to such a pull request and isolation for untrusted content stay with Direction (a).

## Decision

Accepted by the Captain on 2026-12-27. Adopt option 2 as recommended.

## Consequences

- Human-led changes can take the ordinary Fishhawk merge path, with the required forge checks and an approval that still covers the head. An administrator merge is no longer the only route for them.
- When the only listed member publishes and approves their own change under point 6, the record says so on each merge Fishhawk makes. That is not an independent review.
- The merge hold binds Fishhawk's own merges. A merge made directly on the forge is stopped only by the repository's own rules and required checks. #6572 tracks the matching gap in the audit check.
- A process that holds the operator's credential can publish as that operator, and one that also holds the member's forge login can approve. ADR-121 D6 states this residual. Publication is an authorized action that ADR-148 does not place on a tier.
- A vouch attributes a commit and does not verify it (ADR-035 A1). Forge attribution is not proof of who wrote a commit: a process can commit under the caller's name. This workflow has no verify command, so the required forge checks are its only enforced check of content.
- Before the operation is enabled, tests must show: each refusal in points 1 to 3 and 7; a stop after each step in point 4, then a second call; two simultaneous calls; a head that moves during creation; the merge held for zero vouches, a missing vouch at the head or below it, a commit vouched only outside point 3, a second run linked to the same pull request, a changed base branch and an unreadable record, with one listed member and with two; the caller refused with two members, with a raised count and with an added group, and admitted with the recorded exception with one; and no credential in any output.
- The first real publication is watched. This repository's ruleset sets `require_extra_approval_for_unattributed_changes`, whose effect on a person's commits in an app-opened pull request is unknown. The result is recorded on #5444, and a forge refusal remains a refusal.

- **Record metadata.** amends: ["ADR-035", "ADR-121", "ADR-146"]; supersedes: []; applies_to: []
