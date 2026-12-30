import { useEffect, useState } from 'react';
import { Link, useLocation } from 'react-router';
import { api } from '@/api/client';
import type { WorkList } from '@/api/types';
import { useLive } from '@/api/use-live';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { Page, SectionTitle } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Row } from '@/components/ui/row';
import type { DecidedState } from '@/decisions/decision-path';
import { countWord, countWordCap, shortTime, waitedFor } from '@/lib/words';
import { loadNeeds, type Need, type Needs } from '@/now/needs';
import { WorkRow } from '@/now/work-row';
import { movingTitle } from '@/now/work-state';

const CHECK_EVERY_MS = 30_000;
const SHOWN_DECISIONS = 7;

const incomplete = (list: WorkList) => list.truncated || list.degraded.length > 0;
const things = (n: number) => `${n === 1 ? 'thing needs' : 'things need'} you`;

/*
 * Now: what needs this person, what is moving, what shipped. It must never
 * show an all-clear, a total or a current time that wasn't checked.
 */
export function Now() {
  const decided = (useLocation().state as DecidedState | null)?.decided;
  return (
    <Page>
      {/* Outside the lists, so loading them doesn't announce it again. */}
      {decided && <Notice>{decided}</Notice>}
      <Lists />
    </Page>
  );
}

function Lists() {
  const decisions = useLive(loadNeeds, CHECK_EVERY_MS);
  const work = useLive(() => api.listWork(), CHECK_EVERY_MS);

  // Rows stay put while someone reads: a changed list waits for a click.
  const [shown, setShown] = useState<Needs | null>(null);
  const latest = decisions.data;
  const known = new Set(shown?.items.map((i) => i.id));
  const added = shown && latest ? latest.items.filter((i) => !known.has(i.id)).length : 0;
  // An empty list holds nothing to keep in place, so it never hides new decisions.
  const changed =
    !!shown?.items.length &&
    !!latest?.items.length &&
    (latest.items.length !== shown.items.length ||
      latest.items.some((item, i) => item.id !== shown.items[i].id));
  const list = changed ? shown : latest;
  if (!changed && latest !== shown) setShown(latest);

  // What the page claims comes from the newest answer, even while the rows wait.
  const count = latest?.items.length ?? 0;
  const partial = !latest?.parkedComplete || !!latest.inboxGap;
  useEffect(() => {
    document.title = count > 0 ? `(${count}${partial ? '+' : ''}) Fishhawk` : 'Fishhawk';
    return () => {
      document.title = 'Fishhawk';
    };
  }, [count, partial]);

  if (!list || !latest) {
    return decisions.error ? (
      <>
        <PageTitle>Couldn&apos;t check what needs you</PageTitle>
        <Notice tone="warning">
          Fishhawk didn&apos;t answer, so something may be waiting. This page will keep trying.
        </Notice>
      </>
    ) : (
      <p role="status" className="text-muted">
        Checking what needs you…
      </p>
    );
  }

  const offline = decisions.error !== null;
  const at = decisions.checkedAt ? shortTime(decisions.checkedAt) : 'an unknown time';

  const unlisted = work.data?.items.some((i) => i.state === 'needs_person') ?? false;

  let title: string;
  if (offline && partial && count === 0) title = `Couldn't check everything at ${at}`;
  else if (offline && partial)
    title = `At least ${countWord(count)} ${count === 1 ? 'thing' : 'things'} needed you at ${at}`;
  else if (offline)
    title = `${countWordCap(count)} ${count === 1 ? 'thing' : 'things'} needed you at ${at}`;
  else if (partial)
    title =
      count > 0 ? `At least ${countWord(count)} ${things(count)}` : "Couldn't check everything";
  else if (count > 0) title = `${countWordCap(count)} ${things(count)}`;
  // Work can wait for a person without having an answer to give here.
  else if (unlisted) title = 'No decision is waiting for you';
  else title = 'Nothing needs you';

  return (
    <>
      <section className="space-y-6">
        {offline && (
          <Notice tone="warning">
            Fishhawk can&apos;t be reached. This page shows what was true at {at}, and decisions
            wait until it reconnects.
          </Notice>
        )}
        {partial && !offline && (
          <Notice tone="warning">
            {latest.parkedComplete && latest.inboxGap === 'skipped' ? (
              <>
                Some entries for the captain can&apos;t be shown here yet. The list is incomplete.
              </>
            ) : (
              <>
                Part of the list didn&apos;t load, so something that needs you may be missing.{' '}
                {latest.inboxGap && (
                  <>
                    The captain&apos;s inbox is incomplete. This page checks again every 30
                    seconds.{' '}
                  </>
                )}
                {!latest.parkedComplete && (
                  <Link to="/runs" className="underline underline-offset-4">
                    See all work
                  </Link>
                )}
              </>
            )}
          </Notice>
        )}
        <PageTitle>{title}</PageTitle>
        <div aria-live="polite">
          {changed && (
            <Button variant="secondary" onClick={() => setShown(latest)}>
              {added > 0 ? `Show ${added} new` : 'Show the latest list'}
            </Button>
          )}
        </div>
        <Decisions items={list.items} linked={!offline} />
        {(list.escalation_completeness_notice || list.closed_escalation_count !== undefined) && (
          <p className="text-small text-muted wrap-anywhere">
            {list.escalation_completeness_notice}{' '}
            {list.closed_escalation_count !== undefined &&
              `Closed escalations: ${list.closed_escalation_count}.`}
          </p>
        )}
        {count === 0 && !partial && !offline && !unlisted && (
          <p className="text-muted">This page changes when something needs a decision.</p>
        )}
      </section>

      <WorkSections
        work={work.data}
        failed={work.error !== null}
        checkedAt={work.checkedAt}
        decisions={list}
        current={!offline && !partial && !changed}
      />
    </>
  );
}

function Decisions({ items, linked }: { items: Need[]; linked: boolean }) {
  const [all, setAll] = useState(false);
  if (items.length === 0) return null;
  const visible = all ? items : items.slice(0, SHOWN_DECISIONS);
  const hidden = items.length - visible.length;
  return (
    <div>
      <ol aria-label="Needs you">
        {visible.map((item) => (
          <Row
            key={item.id}
            to={linked ? item.to : undefined}
            strong
            name={
              <>
                <span
                  aria-hidden
                  className="bg-needs-you mr-3 inline-block size-2.5 rounded-full"
                />
                {item.question}
              </>
            }
            fact={
              <span className="wrap-anywhere">
                {item.kind}
                {item.repo && `, ${item.repo}`}
              </span>
            }
            end={waitedFor(item.since)}
          />
        ))}
      </ol>
      {hidden > 0 && (
        <Button variant="secondary" onClick={() => setAll(true)}>
          Show {hidden} more
        </Button>
      )}
    </div>
  );
}

function WorkSections({
  work,
  failed,
  checkedAt,
  decisions,
  current,
}: {
  work: WorkList | null;
  failed: boolean;
  checkedAt: Date | null;
  decisions: Needs;
  current: boolean;
}) {
  if (!work) {
    return failed ? (
      <Notice tone="warning">
        The list of work in progress didn&apos;t load, so this page can&apos;t say what is moving.
      </Notice>
    ) : (
      <p role="status" className="text-muted">
        Checking what is moving…
      </p>
    );
  }
  // Work with a decision above isn't listed twice.
  const needing = new Set(decisions.items.flatMap((i) => i.work ?? []));
  const moving = work.items.filter((i) => !needing.has(i.run_id));
  const complete = current && !failed && !incomplete(work);
  const total = needing.size + moving.length + work.shipped.length;
  const shipped = work.shipped.length;
  const shippedUnknown = work.degraded.some((d) => d.reason === 'shipped_read_failed');

  return (
    <>
      <section>
        <SectionTitle>{movingTitle(moving)}</SectionTitle>
        {incomplete(work) && (
          <div className="mb-4">
            <Notice tone="warning">
              Part of this list didn&apos;t load, so work may be missing.
            </Notice>
          </div>
        )}
        <ul>
          {moving.map((item) => (
            <WorkRow key={item.run_id} item={item} linked={!failed} />
          ))}
        </ul>
      </section>
      <section>
        <SectionTitle>
          {shippedUnknown
            ? 'What shipped is unknown'
            : `${work.truncated ? `At least ${countWord(shipped)}` : countWordCap(shipped)} shipped in the last 24 hours`}
        </SectionTitle>
        {shipped > 0 && <p className="text-muted">{work.shipped.map((s) => s.title).join(', ')}</p>}
      </section>
      <p className="text-small text-muted">
        {complete
          ? `${total} ${total === 1 ? 'piece' : 'pieces'} of work in all. Checked at ${checkedAt ? shortTime(checkedAt) : 'an unknown time'}.`
          : `Total unknown. ${checkedAt ? `Last answer at ${shortTime(checkedAt)}.` : ''}`}{' '}
        <Link to="/runs" className="underline underline-offset-4">
          See all work
        </Link>
      </p>
    </>
  );
}
