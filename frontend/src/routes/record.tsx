import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Link, useSearchParams } from 'react-router';
import type { AuditEntry } from '@/api/types';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { Page, SectionTitle } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Row } from '@/components/ui/row';
import { Select } from '@/decisions/parts';
import { RecordFeed, WorkLookup } from '@/record/feed';
import { filterFrom, withFilter } from '@/record/filters';
import { IntegrityCheck } from '@/record/integrity-check';
import { entryPath, recordExportPath } from '@/record/paths';
import { entryActor, entrySentence } from '@/record/sentences';
import { clockTime, dayAndTime, dayName, zoneName } from '@/record/time';

interface Item {
  entry: AuditEntry;
  /** The work the entry belongs to, when it could be read. */
  work?: string;
  stageType?: string;
}

interface List {
  items: Item[];
  done: boolean;
  readTo: Date | null;
  undecided: number;
}

const EMPTY: List = { items: [], done: false, readTo: null, undecided: 0 };

// These sentences name the step, and the entry holds only its id.
const NAMES_A_STEP = new Set(['approval_submitted', 'approval_granted', 'approval_rejected']);

/** What happened, who did it and when. */
export function RecordPage() {
  const [params, setParams] = useSearchParams();
  const repo = params.get('repo')?.trim() ?? '';
  const filter = useMemo(() => filterFrom(params), [params]);

  const [work] = useState(() => new WorkLookup());
  const [repos, setRepos] = useState<string[]>([]);
  useEffect(() => {
    let current = true;
    void work.readRecent().then((runs) => {
      if (current) setRepos([...new Set(runs.map((run) => run.repo))].sort());
    });
    return () => {
      current = false;
    };
  }, [work]);
  const repoOptions = [...new Set([...repos, ...(repo ? [repo] : [])])].map((r) => ({
    value: r,
    label: r,
  }));

  function setRepo(value: string) {
    const next = new URLSearchParams(params);
    if (value) next.set('repo', value);
    else next.delete('repo');
    setParams(next);
  }

  return (
    <Page>
      <header className="space-y-4">
        <PageTitle>Record</PageTitle>
        <p className="text-muted">What happened, who did it and when.</p>
        <IntegrityCheck key={repo} repo={repo || undefined} />
        <p>
          <Link to={recordExportPath(repo)} className="underline underline-offset-4">
            Export the record
          </Link>
        </p>
      </header>

      <section aria-label="Entries" className="space-y-6">
        <div className="space-y-2">
          <div className="grid gap-4 sm:grid-cols-2">
            <Select
              id="record-show"
              label="Show"
              value={filter.value}
              onChange={(value) => setParams(withFilter(params, value))}
              options={filter.options}
              placeholder="Main events"
            />
            <Select
              id="record-repo"
              label="Repository"
              value={repo}
              onChange={setRepo}
              options={repoOptions}
              placeholder="All repositories"
            />
          </div>
          <p className="text-small text-muted">
            {filter.covers && `${filter.covers} `}
            {repo && 'Entries that name no repository, such as sign-ins, are left out. '}
            You can&apos;t search the text here. To do that, export the record.
          </p>
        </div>
        <Entries key={`${filter.value}|${repo}`} filter={filter} repo={repo} work={work} />
      </section>
    </Page>
  );
}

function Entries({
  filter,
  repo,
  work,
}: {
  filter: ReturnType<typeof filterFrom>;
  repo: string;
  work: WorkLookup;
}) {
  // The parent gives this component a new key when the filter changes.
  const [list, setList] = useState<List>(EMPTY);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const feed = useRef<RecordFeed | null>(null);

  const load = useCallback(
    async (from: RecordFeed) => {
      setLoading(true);
      setError(null);
      try {
        const page = await from.next();
        const items = await Promise.all(
          page.entries.map(async (entry): Promise<Item> => {
            const [name, stageType] = await Promise.all([
              entry.run_id ? work.name(entry.run_id) : undefined,
              entry.stage_id && NAMES_A_STEP.has(entry.category)
                ? work.stageType(entry.stage_id)
                : undefined,
            ]);
            return { entry, work: name, stageType };
          }),
        );
        if (feed.current !== from) return;
        setList((before) => ({
          items: [...before.items, ...items],
          done: page.done,
          readTo: page.readTo,
          undecided: before.undecided + page.undecided,
        }));
      } catch (e) {
        if (feed.current !== from) return;
        setError(e instanceof Error ? e.message : String(e));
      }
      setLoading(false);
    },
    [work],
  );

  useEffect(() => {
    const started = new RecordFeed(filter, repo, work);
    feed.current = started;
    setList(EMPTY);
    void load(started);
    return () => {
      feed.current = null;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [filter.value, repo, work, load]);

  const { items, done, readTo, undecided } = list;
  const zone = zoneName();
  const filtered = filter.value !== 'all' || repo !== '';
  return (
    <div className="space-y-6">
      {undecided > 0 && (
        <Notice tone="warning">
          {undecided === 1
            ? "One entry isn't listed, because its repository couldn't be looked up."
            : `${undecided} entries aren't listed, because their repository couldn't be looked up.`}{' '}
          Choose All repositories to include them.
        </Notice>
      )}
      <Days items={items} />
      {items.length === 0 && done && (
        <p>
          {filtered
            ? 'No entries match. Try Everything, or All repositories.'
            : 'Nothing has been recorded yet.'}
        </p>
      )}
      {error && (
        <Notice tone="failed">
          {items.length > 0
            ? "Earlier entries didn't load, so this list stops too soon."
            : "The record didn't load."}
          <span className="text-small text-muted block">{error}</span>
        </Notice>
      )}
      <div className="space-y-3">
        <p role="status" className="text-small text-muted">
          {loading && (items.length > 0 ? 'Loading earlier entries…' : 'Loading the record…')}
          {!loading && !error && !done && readTo && (
            <>
              {items.length === 0 ? 'No entries match' : 'No more entries match'} back to{' '}
              {dayAndTime(readTo)}. Older ones haven&apos;t been read.
            </>
          )}
          {!loading && !error && done && items.length > 0 && 'There are no earlier entries.'}
        </p>
        {!done && !(loading && items.length === 0) && (
          <Button
            variant="secondary"
            size="touch"
            disabled={loading}
            onClick={() => feed.current && void load(feed.current)}
          >
            {error ? 'Try again' : readTo ? 'Look further back' : 'Show earlier entries'}
          </Button>
        )}
        {items.length > 0 && zone && (
          <p className="text-small text-muted">Times are in your time zone, {zone}.</p>
        )}
      </div>
    </div>
  );
}

function Days({ items }: { items: Item[] }) {
  const days: { name: string; items: Item[] }[] = [];
  for (const item of items) {
    const name = dayName(item.entry.ts);
    if (days.at(-1)?.name === name) days.at(-1)!.items.push(item);
    else days.push({ name, items: [item] });
  }
  return days.map((day) => (
    <section key={day.items[0].entry.id}>
      <SectionTitle>{day.name}</SectionTitle>
      <ol>
        {day.items.map(({ entry, work, stageType }) => {
          const sentence = entrySentence(entry, { stageType });
          return (
            <Row
              key={entry.id}
              to={entryPath(entry)}
              name={
                <>
                  {sentence.failed && (
                    <span aria-hidden className="text-failed font-semibold">
                      ✕{' '}
                    </span>
                  )}
                  {sentence.text}
                </>
              }
              fact={[entryActor(entry).label, work].filter(Boolean).join(', ')}
              end={clockTime(entry.ts)}
            />
          );
        })}
      </ol>
    </section>
  ));
}
