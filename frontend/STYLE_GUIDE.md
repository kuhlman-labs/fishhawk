# Fishhawk Web UI style guide

Agents produce more information than a person can absorb. This UI exists to
reduce that to the few things a person must decide, with enough evidence to
decide well.

The captain chose the color palette and the layout direction on 2026-12-26.
Every screen must follow it.

Rules say **must**. Defaults say **should**, and a pull request can depart from
one by saying why. Limits marked _(starting point)_ are judgment calls to test
with real users, not measured facts.

## Principles

1. **Show what needs a person first.** Everything else is quieter.
2. **Ask one question at a time.** A decision gets its own screen.
3. **Put the deciding evidence beside the question.** Don't make someone open
   three panels to learn what could go wrong.
4. **Say what isn't known.** Missing, old or unchecked information is stated in
   words. It never looks like good news.
5. **Use plain words before system words.** IDs, hashes and model names belong
   in evidence and the record.
6. **Remove before adding.** A new element must help someone decide, find or
   understand something. If it doesn't, leave it out.

## Where things go

| Place      | Answers                         | Contains                                                             |
| ---------- | ------------------------------- | -------------------------------------------------------------------- |
| Now        | What needs me? Is work moving?  | Decisions, work in progress, recently shipped work                   |
| Record     | What happened, and who decided? | Searchable history, integrity status, export                         |
| Repository | What are the rules and results? | Captain and handover, agent limits, workflow rules, cost and results |

- The header links to Now, Record and Repositories. Repositories is quieter,
  because people open it to look something up, not to keep up.
- Now covers every repository the person can see.
- "All work" and "All campaigns" open from Now.
- Decisions, evidence and individual pieces of work open from Now. They are not
  navigation items.
- A person must reach any fact in at most two steps from the screen that raised
  the question: the decision, then its evidence.
- Don't put cost, throughput or health figures on Now. If one needs action, show
  the action as a decision.

## Color

The palette is Blackwater: tannin brown, mist and water blue. It belongs to
Fishhawk only. Other Pandion Labs products keep their own palette.

### Values

| Role        | Light     | Dark      | Use                                                      |
| ----------- | --------- | --------- | -------------------------------------------------------- |
| `page`      | `#f1f3f2` | `#2a1c13` | Page background                                          |
| `surface`   | `#e3e7e6` | `#38281d` | Recessed areas: evidence, notices, code                  |
| `ink`       | `#33241a` | `#ece7e0` | Text, links, focus rings, progress, primary button fill  |
| `muted`     | `#6a5d53` | `#b3a599` | Secondary text                                           |
| `line`      | `#cfd4d2` | `#493a2e` | Dividers and empty progress track. Decorative only       |
| `control`   | `#85807a` | `#8d7d70` | Borders of buttons, inputs and other controls            |
| `needs-you` | `#1a6a90` | `#93cfe8` | Something is waiting for this person                     |
| `failed`    | `#a3182f` | `#ff8f8a` | Something failed, or a high-severity finding             |
| `warning`   | `#855600` | `#e3b45c` | Something is quiet, incomplete or old                    |
| `success`   | `#59611c` | `#bcc48a` | A check passed, where passing is the answer being sought |

Contrast against `page`, then `surface`:

| Role        | Light      | Dark       | Required |
| ----------- | ---------- | ---------- | -------- |
| `ink`       | 13.4, 12.0 | 13.4, 11.5 | 4.5      |
| `muted`     | 5.7, 5.1   | 6.9, 5.9   | 4.5      |
| `needs-you` | 5.4, 4.8   | 9.7, 8.3   | 4.5      |
| `failed`    | 6.9, 6.2   | 7.5, 6.4   | 4.5      |
| `warning`   | 5.7, 5.1   | 8.6, 7.4   | 4.5      |
| `success`   | 6.0, 5.3   | 8.9, 7.7   | 4.5      |
| `control`   | 3.5, 3.1   | 4.2, 3.6   | 3.0      |

`line` doesn't meet 3:1, so it must never be the only thing that shows where a
control is or what state it is in.

### Rules

- `needs-you` means one thing. Never use it for links, focus, branding, charts
  or primary buttons.
- Work that is going well has no color. Don't add green to rows, badges or
  progress bars because they are healthy.
- Color never carries meaning alone. Pair it with a word, and with a symbol
  where rows are scanned: `!` for quiet and `✕` for failed.
- Links are `ink` and underlined. In lists where the whole row is a link, the
  underline appears on hover and focus.
- Use status colors on text and small marks, not as large fills.
- In diffs, show added and removed lines with `+` and `−`. Don't use `success`
  or `failed`, because a removed line is not a failure.
- Components use role names. Hex values and raw Tailwind colors such as
  `text-neutral-500` or `bg-rose-50` appear only where the tokens are defined.
- Don't add a color. Use an existing role, or change this guide first.

### Light and dark

Both themes are designed together and neither is a fallback. Follow the
operating system by default, and offer Light, Dark and System in the account
menu. Role names switch theme themselves, so components shouldn't need `dark:`
overrides.

## Type

Use **Inter** for everything people read. Use **JetBrains Mono** only for code,
file paths, branch names, IDs and hashes. Serve both from our own build, not a
third-party host.

| Style         | Size / line height               | Weight | Use                              |
| ------------- | -------------------------------- | ------ | -------------------------------- |
| Page title    | 36 / 42 px, 28 / 33 px on phones | 600    | One per page                     |
| Decision row  | 18 / 25 px                       | 600    | Questions on Now                 |
| Section title | 17 / 26 px                       | 600    | Groups within a page             |
| Body          | 16 / 25 px                       | 400    | Default                          |
| Small         | 15 / 23 px                       | 400    | Times, sources, rows of progress |
| Code          | 14 / 22 px                       | 400    | Code and identifiers             |

- Nothing is smaller than 14 px. Use `rem` so browser text settings work.
- Use only weights 400, 500 and 600. Controls use 500.
- Use sentence case everywhere. Don't use all capitals.
- Keep paragraphs to about 68 characters a line.
- Numbers that line up in a column use tabular figures.

## Space and shape

- Use multiples of 4 px: 4, 8, 12, 16, 24, 32, 48 and 72.
- Content is one left-aligned column, at most 720 px wide. Code and diffs may be
  wider when a line would otherwise wrap badly.
- Separate rows with one `line` divider. Separate groups with space and a
  section title.
- Corners are 8 px on buttons, inputs and recessed areas. Don't round rows.
- Don't put cards around content by default, and never put a card in a card.
- Only things that float above the page, such as menus and dialogs, have a
  shadow.

## Components

### Buttons

- One primary button per screen, filled with `ink`. Others have a `control`
  border. Low-emphasis actions are underlined text.
- Labels say what will happen: "Approve plan", not "Submit" or "Yes".
- Controls are at least 44 px high.
- A disabled button must have its reason in visible text nearby.
- Rejecting or denying is a normal choice. Don't color it `failed`.

### Rows

- A row holds a name, at most one supporting fact and one time or state.
- The whole row opens the item. Don't put other buttons inside it.
- On phones, supporting facts move below the name. Nothing scrolls sideways.

### Progress

- Each piece of work has one row, one thin bar and one word for its stage.
- The bar shows finished steps, not a prediction. Don't show a percentage or
  finishing time.
- Expand a work item into its four steps: plan, build, check, merge.

### Tables

Use a table only when people compare values across rows. Otherwise use rows.
Right-align numbers, and keep headers visible when the table scrolls.

### Notices

- A notice is a `surface` area at the top of the page. It says what is wrong,
  what it affects and what to do.
- Confirm a completed action in a notice, not a pop-up that disappears.
- Use a dialog only when the person can't sensibly continue without answering.

### Show and hide

- Hide supporting detail, never a known risk, failure or gap.
- The label says what is inside: "Test results", not "More".
- Never put one collapsed section inside another.

### Icons and motion

- Use Lucide icons, and only where they are quicker to recognize than a word.
  An icon-only button needs an accessible name.
- Move something only to show what changed, for at most 200 ms. Never loop an
  animation to show that an agent is working.
- With reduced motion turned on, change state at once.

## Now

In this order:

1. **What needs you.** The title gives the count: "Three things need you". Each
   decision row gives the question, kind and waiting time. Follow parked
   decisions with the captain inbox in server order.
2. **What is moving.** The heading counts problems separately: "Three moving,
   one quiet, one failed".
3. **What shipped** since yesterday, in one line.
4. **The total, and when it was last checked.** The sections must add up to the
   work total. Count requests and references only under Needs You.

- Keep the server's ranking of decisions, and don't re-sort in the browser.
- List every waiting decision. If there are more than seven _(starting point)_,
  show the first seven and a link that gives the exact number remaining.
- A failure that an agent is still handling stays under "What is moving". When a
  person has to act, it becomes a decision.
- Notify once for each new decision, not for each stage, review or retry.
- Don't move rows while someone is reading. Offer "Show 2 new" instead.

## Decisions

A parked decision screen contains, in this order:

1. **The question**, answerable by the buttons below it.
2. **What will change**, in one sentence.
3. **The deciding evidence:** the size of the change, the relevant lines, or the
   failed check.
4. **Up to four facts** _(starting point)_:
   - **Biggest risk:** the worst credible result.
   - **Not checked:** what no test or reviewer covered. If this is unknown, say
     "Unknown". Don't leave the row out.
   - **Reviewers:** what they concluded, including disagreement.
   - One more, only if it could change the answer.
5. **Every available answer**, side by side, from the most to the least
   permissive. Two to four is typical.
6. **A link to all the evidence.**

Rules:

- Use counts and fixed sentence patterns filled from real data. If a sentence
  was written by an agent, say so.
- Reviewers agreeing is information, not a recommendation. Don't preselect or
  highlight an answer because of it.
- Don't show a confidence score. State what was and wasn't checked.
- If the change is longer than about 200 lines _(starting point)_, say so in the
  evidence and suggest which files to read first.
- Never answer automatically, count down, or treat silence as approval.
- After an answer, return to Now, confirm what was recorded and offer "Next
  decision". Don't open the next one automatically.
- Offer only decisions. Restarting, retrying and dispatching work stay out of
  the UI, as `src/attention/decision-verbs.ts` enforces.
- Offer "Undo" only when the server can reverse the decision. It can't today, so
  a decision with lasting effect must say so beside its button.

### Plan decisions

- Show the agent’s summary and the consequences of the plan being answered above
  the answers. For partial delivery, warn that the issue stays open after merge
  and quote what remains in the agent’s own words. Show any new architectural
  decision the agent proposes, its rationale and related ADRs.
- Distinguish child runs from proposed issue phases. Show the count, the agent’s
  reason for the split and the ordered titles, or the agent’s reason the change
  cannot be split. Show recommended implementation models with complexity and
  rationale, keeping each child’s recommendation beside its title.
- Give exclusions, removed paths with reasons and acceptance checks separate
  counts and one click each. Show each check’s ID, statement, blocking or
  advisory status, expected skip and basis, and any live validation requirement.
  Keep expected skips, live checks and an omitted acceptance step visible even
  when the lists are closed. Show no total for an incomplete list. Keep steps,
  files, tests and rollback one click away.
- Label the latest recorded warnings for the step as possibly belonging to
  another revision. Never use them to fill in the plan. Name gaps above the
  answers and wait for the warning read to finish or time out. Withhold answers
  if the plan cannot be identified or deciding evidence is unreadable. A gap
  confined to warnings or a model recommendation leaves answers available.

### Asking for a reason

Ask "What did you check?" and require an answer when a person:

- waives or defers a concern;
- decides what to do about failed acceptance checks;
- approves against a reviewer's rejection. Until the API can store that reason
  apart from what the agent reads, the screen warns instead;
- gives agents more freedom.

This applies even when every reviewer agrees. Don't ask for a reason on routine
approvals, because a box that is always required gets filled with noise. When
someone rejects a plan or a change, require what should change, since the agent
will use it.

Say who will see the answer. A reason for deferring a concern goes into the
follow-up issue, which may be public.

## Evidence

- Start with what reviewers found, most severe first, then the plan, files and
  tests.
- Show a finding that was later marked fixed, along with who marked it.
- Plans read as documents, with headings and numbered steps. They are not chat
  messages.
- Always link back to the decision and to the matching record entries.
- Agent logs open last. Fold finished steps, and leave failures open.

## Record

- Each entry is a sentence: what happened, who did it and when. Group by day.
- Filters use plain names, not audit category names. The API can't search the
  text yet, so the page says so.
- The top of the page says whether the record has been checked for tampering, when
  and with what result. The server keeps no result, so a new visit starts "Not
  checked". Say what was compared. Never say "intact": a check can't prove that
  nothing changed.
- An entry's page shows the raw data, sequence number and hashes.
- Always make clear whether a person or an agent acted.

## Words for states

Use these labels everywhere. The API value appears only in raw data.

### Runs, stages and campaigns

| API value                  | Label                  | Role        |
| -------------------------- | ---------------------- | ----------- |
| `pending`                  | Not started            | `muted`     |
| `dispatched`               | Starting               | `muted`     |
| `running`                  | See the stage names    | `muted`     |
| `awaiting_approval`        | Needs a person         | `needs-you` |
| `awaiting_deploy_approval` | Needs a person         | `needs-you` |
| `awaiting_human`           | Needs a person         | `needs-you` |
| `awaiting_deployment`      | Deploying              | `muted`     |
| `blocked`                  | Waiting for other work | `muted`     |
| `paused`                   | Paused                 | `muted`     |
| `replanning`               | Replanning             | `muted`     |
| `succeeded`                | Done                   | `muted`     |
| `failed`                   | ✕ Failed               | `failed`    |
| `cancelled`                | Cancelled              | `muted`     |
| `superseded`               | No longer needed       | `muted`     |

- While running, name the stage: Planning, Building, Checking or Deploying.
  Review and acceptance are both "Check". Merging happens on GitHub, so its step
  reads "Not merged", "Done" or "Closed without merging".
- Say "Needs a person", not "Needs you", beside a state. The server doesn't say
  who may act, only that someone must. Titles on Now can say "needs you".
- An unknown value shows as "Unknown state" in `warning`, never as healthy.
- "! Quiet for 40 min" means no report has arrived for longer than expected. It
  doesn't mean failed. The server should decide when work counts as quiet.

### Decisions

| API value                   | Question on Now                                         | Answers                                                                           |
| --------------------------- | ------------------------------------------------------- | --------------------------------------------------------------------------------- |
| `plan_gate`                 | Approve the plan for "_title_"?                         | Approve plan, Approve with a condition, Reject plan                               |
| `clarification`             | Answer the agent's _number_ questions about "_title_"   | Send answers                                                                      |
| `scope_amendment`           | Let the agent change _number_ more files for "_title_"? | Allow these files, Deny                                                           |
| `scope_completeness`        | Accept an incomplete change for "_title_"?              | What the server allows: accept it, allow the files, or reject it                  |
| `deploy_approval`           | Deploy "_title_"?                                       | Approve deploy, Reject deploy                                                     |
| `review_gate`               | Approve the change for "_title_"?                       | Approve change, Reject change. None when GitHub decides: link to the pull request |
| `acceptance_disposition`    | Accept "_title_" with _number_ failed checks?           | None in the browser. Say what failed and where it is answered                     |
| `split_verdict`             | Waive the concern about "_title_"?                      | Waive concern, Defer to a follow-up                                               |
| `paged_concern`             | Waive the concern about "_title_"?                      | Waive concern, Defer to a follow-up                                               |
| `attend_human_led_campaign` | "_title_" needs someone to lead it                      | None. Link to the campaign                                                        |
| `captain_request`           | Kind, ID, repository and question or step               | Send answer, I did this, Decline, Dismiss                                         |
| `crew_escalation`           | `Escalation {sequence} · {role} · {anchor} · {age}s`    | None. Show read and decision instructions                                         |

For parked decisions, follow these rules.

- The server supplies the title, which can be text an agent wrote. Put it in
  quotation marks and never build a claim from it.
- The decision screen asks the same question without the title, then says what it
  is about below.
- A kind this client doesn't know reads "needs a person" and links to the work.

### Captain inbox

- Use the attention tail or the replacement paged inbox described in the
  [frontend guide](README.md#captain-requests). Keep the inbox warning separate
  from missing parked decisions. Show the closed count and omission notice as
  supporting text, even for an empty result.
- Use `/requests/<repository>/<ID>` for a question or task. Keep a repository
  with a `.` or `..` path component as text. Crew references have no destination.
  Give one wrapping fact with `fishhawk_read_crew_messages` or
  `GET /v0/crew-messages/{sequence}` to read and
  `fishhawk_decide_crew_escalation` or
  `POST /v0/crew-messages/{sequence}/escalation-decision` to decide.
- Follow ADR-159 D6. Start with **⚑ DECISION** or **▶ ACTION**, ID, repository,
  blocks in order, `from` and the authenticated subject. Mark the optional label
  `self-declared` and show `stale` when present. Only run and campaign blocks
  link. Keep the question or step as the page heading.
- Label options by key with `(recommended)` when supplied, or say `no options`.
  Never preselect one. Put an optional command in wrapping code under
  “raiser-supplied, not checked by Fishhawk:”. Preserve spaces. Use
  `request-text.ts` to neutralize control characters and reserved separators.
  Render supplied content as text throughout.
- Show `Reply:` with ID-qualified choices and “record with `fishhawk inbox answer`
  or Needs You”. Fold `retires when`, `topic`, `supersedes`, `raised` and each
  `detail:` line in that order. Keep the warning that a reply approves no work
  outside the fold.
- Other needs text. Reason is optional for a decision or completed action and
  required to decline. Dismiss needs a reason and Note. Explain disabled buttons.
  On success show the returned flags in order as “by raiser”, “non-session”
  and “not sitting captain”. Keep them on closed outcomes and on the receipt
  even if Now fails to refresh. A fresh open list has no past receipts.

### Product terms

| Say                   | Instead of                   |
| --------------------- | ---------------------------- |
| Piece of work         | Run, item                    |
| Reviewer              | Review agent, persona        |
| Concern               | Finding, advisory verdict    |
| Agent limits          | Delegation, `operator_agent` |
| Rules                 | Policy, posture, constraints |
| Checked for tampering | Chain verification           |

"Captain", "handover", "plan" and "record" keep their names. Explain "captain"
the first time a person meets it.

## Writing

Follow the voice in [brand foundations §5](../docs/BRAND_FOUNDATIONS.md). In the
UI, also:

- Start with what happened or what is needed. Leave out greetings, praise and
  apologies.
- An error says what failed, what it affects and what to do next.
- Name the action the same way from button to confirmation: "Approve plan", then
  "Approved the plan".
- Use words for counts up to nine in titles and sentences. Use digits in tables,
  measurements and times.
- Use relative times up to a day ("20 min", "2 h"), then dates. Exact times with
  their time zone appear in the record.

## Empty, loading and unreliable data

| Situation               | What to show                                                                  |
| ----------------------- | ----------------------------------------------------------------------------- |
| Nothing waiting         | "Nothing needs you", work in progress and the time of the last check          |
| Loading                 | The page structure. After one second, say what is loading                     |
| Some data missing       | "At least two things need you", a notice naming what is missing, and no total |
| Server can't be reached | The last known page with its time in the title. Decisions are turned off      |
| No search results       | "No entries match", and what to try                                           |
| No access               | What the person can't see and who can grant access                            |

**"Nothing needs you" must appear only after a complete, current check.** If the
parked list is truncated or degraded, or an inbox gap remains after recovery,
the check is incomplete.

## Accessibility

Meet WCAG 2.2 AA. In particular:

- Everything works with a keyboard. Focus shows as a 2 px `ink` outline with a
  3 px gap.
- Each page has one `h1`. On navigation, move focus to it.
- Inputs have visible labels. Placeholder text is not a label.
- Announce results and new decisions politely, without moving focus.
- Pages work at 320 px wide and at 200% zoom without sideways scrolling, except
  within code and tables.
- Now and every decision must be fully usable on a phone.

## Building it

- The foundation is Tailwind v4 theme tokens, shadcn components copied into
  `src/components/ui/`, Radix primitives and Lucide icons
  ([ADR-004](../docs/adr/004-frontend-styling-system.md)).
- Add a shared component the second time a pattern appears. Don't restyle it at
  each use.
- Labels for states come from one shared module, so two screens can't disagree.

## Review checklist

- [ ] Can someone say what this screen wants from them within a few seconds?
- [ ] Has everything that doesn't help them been removed?
- [ ] Is every known risk, failure and gap visible without expanding anything?
- [ ] Does `needs-you` mark only things waiting for this person?
- [ ] Does every state have a word as well as a color?
- [ ] Are the missing, old, empty and failed versions designed?
- [ ] Does it work in both themes, on a phone and with only a keyboard?
- [ ] Are there no raw color values or API state names?

## What this guide rests on

- **Checked by calculation:** the contrast ratios above.
- **Checked by simulation:** `needs-you` and `failed` stay distinguishable under
  common forms of color blindness. This still needs checking with people.
- **Informed by research, not proven here:** putting evidence beside the
  question, requiring written reasons for serious decisions and not treating
  reviewer agreement as proof. We found no study of one person approving the
  work of many coding agents.
- **Judgment:** every limit marked _(starting point)_, and the page layout.

Change this guide when testing shows a rule is wrong.
