import type { ReactNode } from 'react';
import { Link } from 'react-router';
import type {
  DigestItem,
  HandoverBrief,
  HandoverBriefInFlight,
  HandoverBriefPart,
  HandoverBriefPartKind,
  HandoverBriefSectionKind,
  HandoverBriefWorkflow,
} from '@/api/captain';
import type { AsyncState } from '@/api/use-async';
import { Details } from '@/components/ui/details';
import { Notice } from '@/components/ui/notice';
import { SectionTitle } from '@/components/ui/page';
import { StateText } from '@/components/ui/state-text';
import { TextLink } from '@/components/ui/text-link';
import { Fact } from '@/decisions/parts';
import { stateLabel } from '@/lib/state-labels';
import {
  capitalized,
  countWord,
  countWordCap,
  epicName,
  plainId,
  shortTime,
  workName,
} from '@/lib/words';
import { eventName } from './limit-words';
import { errorCode } from './error-code';
import { Loaded } from './loaded';

/*
 * What the next captain should know. Each part of the server's brief is one
 * row with a count. A part that failed, or that the server left out, says so:
 * only a part that was read can say "None".
 */
const PARTS: { section: HandoverBriefSectionKind; kind: HandoverBriefPartKind; label: string }[] = [
  { section: 'needs_decision', kind: 'open_decisions', label: 'Waiting for a decision' },
  { section: 'needs_decision', kind: 'unanswered_pages', label: 'Calls not answered' },
  { section: 'in_flight', kind: 'runs', label: 'Work in progress' },
  { section: 'in_flight', kind: 'campaigns', label: 'Campaigns in progress' },
  { section: 'what_changed', kind: 'merges', label: 'Merged' },
  { section: 'what_changed', kind: 'waivers_and_deferrals', label: 'Concerns set aside' },
  { section: 'delegation_in_force', kind: 'workflows', label: 'Kinds of work' },
];

const SINCE: Record<HandoverBrief['window']['basis'], string> = {
  since_last_handover: 'since the last handover',
  first_captain: 'since the record began, because there has been no handover',
  requested: 'for the period that was asked for',
};

const BRIEF_FAILED =
  "The summary for the next captain didn't load. Decisions may be waiting that this page can't show.";

export function HandoverBriefSummary({
  state,
  repo,
}: {
  state: AsyncState<HandoverBrief>;
  repo: string;
}) {
  return (
    <section>
      <SectionTitle>What the next captain should know</SectionTitle>
      {errorCode(state.status === 'error' ? state.error : null) ===
      'handover_brief_unconfigured' ? (
        <Notice tone="warning">
          This Fishhawk server isn&apos;t set up to make a summary, so check open decisions and work
          yourself.
        </Notice>
      ) : (
        <Loaded state={state} loading="Loading the summary…" failed={BRIEF_FAILED}>
          {(brief) => <BriefBody brief={brief} repo={repo} />}
        </Loaded>
      )}
    </section>
  );
}

function BriefBody({ brief, repo }: { brief: HandoverBrief; repo: string }) {
  const known = new Set<string>(PARTS.map((p) => p.kind));
  const parts = brief.sections.flatMap((s) => s.parts);
  const extra = parts.filter((p) => !known.has(p.kind));
  return (
    <div className="space-y-4">
      <p className="text-muted">
        {`This covers changes ${SINCE[brief.window.basis] ?? 'for an unknown period'}.`}
      </p>
      <Missing brief={brief} repo={repo} />
      <dl>
        {PARTS.map(({ kind, label }) => (
          <PartRow key={kind} label={label} part={parts.find((p) => p.kind === kind)} />
        ))}
        {extra.map((part) => (
          <PartRow key={part.kind} label={capitalized(plainId(part.kind))} part={part} />
        ))}
      </dl>
    </div>
  );
}

function PartRow({ label, part }: { label: string; part: HandoverBriefPart | undefined }) {
  if (!part) return <Fact label={label}>Unknown. The summary left it out.</Fact>;
  if (part.unavailable) {
    return (
      <Fact label={label}>
        Unknown. It couldn&apos;t be read.
        {part.unavailable_reason && (
          <code className="text-code text-muted block font-mono">{part.unavailable_reason}</code>
        )}
      </Fact>
    );
  }
  const entries = [
    ...(part.items ?? []).map((item) => (
      <Entry key={`${item.source_sequence}-${item.category}`} {...digestEntry(item)} />
    )),
    ...(part.in_flight ?? []).map((item) => <Entry key={item.id} {...workEntry(item)} />),
    ...(part.workflows ?? []).map((w) => <Entry key={w.workflow_id} {...workflowEntry(w)} />),
  ];
  const total = entries.length + part.omitted_count;
  // Something was cut, but the server didn't say how much.
  const more = part.omitted_count === 0 && (part.truncated || !part.complete);
  let count = total === 0 ? 'None' : countWordCap(total);
  if (more)
    count = total === 0 ? 'Unknown. The list is incomplete.' : `At least ${countWord(total)}`;
  return (
    <Fact label={label}>
      {entries.length === 0 ? (
        count
      ) : (
        // The link is taller than a line of text, so this keeps it level with its label.
        <div className="-my-2.5">
          <Details label={`${count}: show the list`}>
            <ul>{entries}</ul>
            {part.omitted_count > 0 && (
              <p className="text-small text-muted">
                {countWordCap(part.omitted_count)} more {part.omitted_count === 1 ? 'is' : 'are'}{' '}
                not in this list.
              </p>
            )}
          </Details>
        </div>
      )}
    </Fact>
  );
}

interface EntryProps {
  name: string;
  to?: string;
  fact?: ReactNode;
}

/** Names may come from an agent, so they are only ever rendered as text. */
function Entry({ name, to, fact }: EntryProps) {
  return (
    <li className="py-2">
      {to ? (
        <Link
          to={to}
          className="focus-visible:outline-ink underline underline-offset-4 focus-visible:outline-2 focus-visible:outline-offset-3"
        >
          {name}
        </Link>
      ) : (
        name
      )}
      {fact && <span className="text-small text-muted block">{fact}</span>}
    </li>
  );
}

function digestEntry(item: DigestItem): EntryProps {
  return {
    name: item.headline?.trim() || `Record entry ${item.source_sequence}`,
    to: `/runs/${encodeURIComponent(item.run_id)}`,
    fact: item.source_missing
      ? `${shortTime(item.at)}. Its record entry is missing.`
      : shortTime(item.at),
  };
}

function workEntry(item: HandoverBriefInFlight): EntryProps {
  const campaign = item.kind === 'campaign';
  return {
    name:
      campaign && item.ref
        ? epicName(item.ref)
        : campaign
          ? `Campaign started ${shortTime(item.created_at)}`
          : workName({ trigger_ref: item.ref, created_at: item.created_at }),
    to: `/${campaign ? 'campaigns' : 'runs'}/${encodeURIComponent(item.id)}`,
    fact: <StateText state={stateLabel(item.state)} />,
  };
}

function workflowEntry(w: HandoverBriefWorkflow): EntryProps {
  const calls = w.must_page_human?.length
    ? ` Always calls a person for ${w.must_page_human.map(eventName).join(', ')}.`
    : '';
  return {
    name: capitalized(plainId(w.workflow_id)),
    fact: `${w.autonomy ? `Agent level: ${w.autonomy}.` : 'No overall agent level set.'}${calls}`,
  };
}

function Missing({ brief, repo }: { brief: HandoverBrief; repo: string }) {
  const gaps = brief.gaps.length + brief.gaps_omitted_count;
  const reasons = [
    ...brief.degradations.map((d) =>
      [plainId(d.kind), d.part && `(${plainId(d.part)})`, d.detail].filter(Boolean).join(' '),
    ),
    ...brief.gaps.map((g) =>
      [plainId(g.kind), `at record entry ${g.sequence}`, g.detail].filter(Boolean).join(' '),
    ),
    ...brief.absent.map((a) => `${plainId(a.section)}: ${a.reason}`),
  ];
  const cut = brief.truncated || brief.gaps_truncated || !!brief.uncited_next;
  if (reasons.length === 0 && gaps === 0 && !cut) return null;
  return (
    <>
      <Notice tone="warning">
        This summary is incomplete.
        {brief.degradations.length > 0 && ' Part of it could not be read.'}
        {gaps > 0 &&
          ` ${countWordCap(gaps)} record ${gaps === 1 ? 'entry' : 'entries'} could not be matched.`}
        {cut && ' It was too long to show in full.'}{' '}
        <TextLink to={{ pathname: '/record', search: `?repo=${encodeURIComponent(repo)}` }}>
          Check the record
        </TextLink>
      </Notice>
      {reasons.length > 0 && (
        <Details label="What is missing">
          <ul className="list-disc space-y-1 pl-5 break-words">
            {reasons.map((reason, i) => (
              <li key={i}>{reason}</li>
            ))}
          </ul>
        </Details>
      )}
    </>
  );
}
