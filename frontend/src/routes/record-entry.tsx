import type { ReactNode } from 'react';
import { Link, useParams, useSearchParams } from 'react-router';
import { api, ApiClientError } from '@/api/client';
import type { AuditEntry, Run } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { Notice } from '@/components/ui/notice';
import { Page, SectionTitle } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Fact } from '@/decisions/parts';
import { repoPath } from '@/lib/repo-path';
import { workName } from '@/lib/words';
import { findOtherEntry, findRunEntry } from '@/record/feed';
import { recordPath } from '@/record/paths';
import { entryActor, entryReason, entrySentence, payloadOf } from '@/record/sentences';
import { exactTime } from '@/record/time';

type Found =
  | { entry: AuditEntry; run: Run | null; stageType?: string }
  | { missing: 'none' | 'not-reached' | 'bad-address' };

async function find(runId: string | undefined, sequence: string, category: string) {
  const n = /^[1-9]\d{0,14}$/.test(sequence) ? Number(sequence) : null;
  if (n === null || (!runId && !category)) return { missing: 'bad-address' } as const;
  const entry = runId
    ? await findRunEntry(runId, n, category || undefined)
    : await findOtherEntry(n, category);
  if (entry === null) return { missing: 'none' } as const;
  if (entry === 'not-reached') return { missing: 'not-reached' } as const;
  // Names only. The entry still shows when they can't be read.
  const [run, stageType] = await Promise.all([
    entry.run_id ? api.getRun(entry.run_id).catch(() => null) : null,
    entry.stage_id
      ? api.getStage(entry.stage_id).then(
          (stage) => stage.type,
          () => undefined,
        )
      : undefined,
  ]);
  return { entry, run, stageType };
}

/** One entry, at /record/runs/:runId/:sequence or /record/entries/:sequence. */
export function RecordEntry() {
  const { runId, sequence = '' } = useParams<{ runId: string; sequence: string }>();
  const category = useSearchParams()[0].get('category') ?? '';
  const state = useAsync<Found>(() => find(runId, sequence, category), [runId, sequence, category]);

  return (
    <Page>
      <div className="space-y-6">
        <p>
          <Link to={recordPath()} className="text-muted underline underline-offset-4">
            Record
          </Link>
        </p>
        {state.status === 'loading' && (
          <p role="status" className="text-muted">
            Loading the entry…
          </p>
        )}
        {state.status === 'error' && <NotLoaded error={state.error} />}
        {state.status === 'ok' &&
          ('entry' in state.data ? (
            <Entry {...state.data} />
          ) : (
            <Missing why={state.data.missing} sequence={sequence} />
          ))}
      </div>
    </Page>
  );
}

function NotLoaded({ error }: { error: Error }) {
  const gone = error instanceof ApiClientError && error.status === 404;
  return (
    <>
      <PageTitle>{gone ? 'No such piece of work' : "The entry didn't load"}</PageTitle>
      <Notice tone="failed">
        {gone
          ? "The work in this address doesn't exist, or your account can't see it."
          : 'Reload the page to try again.'}
        <span className="text-small text-muted block">{error.message}</span>
      </Notice>
    </>
  );
}

function Missing({
  why,
  sequence,
}: {
  why: 'none' | 'not-reached' | 'bad-address';
  sequence: string;
}) {
  const text = {
    none: `The record returned no entry ${sequence} here. It may not exist, or your account may not be allowed to see it.`,
    'not-reached': `Entry ${sequence} is older than the entries this page can look through. Export the record to read it.`,
    'bad-address': 'This address is incomplete. Open the entry from the record.',
  }[why];
  return (
    <>
      <PageTitle>Entry not found</PageTitle>
      <p>{text}</p>
    </>
  );
}

const Hash = ({ children }: { children: ReactNode }) => (
  <code className="text-code font-mono break-all">{children}</code>
);

function Entry({
  entry,
  run,
  stageType,
}: {
  entry: AuditEntry;
  run: Run | null;
  stageType?: string;
}) {
  const sentence = entrySentence(entry, { stageType });
  const reason = entryReason(entry);
  const payload = payloadOf(entry);
  const behalf = typeof payload.on_behalf_of === 'string' ? payload.on_behalf_of : '';
  const repo = run ? repoPath(run.repo) : null;
  return (
    <>
      <PageTitle>{sentence.text}</PageTitle>
      {!sentence.known && (
        <p>
          This page has no description for this kind of entry. The raw entry below has the facts.
        </p>
      )}
      <dl>
        <Fact label="Who">
          {entryActor(entry).label}
          {behalf && `, on behalf of ${behalf}`}
        </Fact>
        <Fact label="When">{exactTime(entry.ts)}</Fact>
        <Fact label="Work">
          {entry.run_id ? (
            <Link
              to={`/runs/${encodeURIComponent(entry.run_id)}`}
              className="underline underline-offset-4"
            >
              {run ? workName(run) : 'Open the work'}
            </Link>
          ) : (
            'None. This entry belongs to no piece of work.'
          )}
        </Fact>
        {run && (
          <Fact label="Repository">
            {repo ? (
              <Link to={repo} className="underline underline-offset-4">
                {run.repo}
              </Link>
            ) : (
              run.repo
            )}
          </Fact>
        )}
        {reason && <Fact label={reason.label}>{reason.text}</Fact>}
        <Fact label="Category">
          <Hash>{entry.category}</Hash>
        </Fact>
        <Fact label="Sequence">{entry.sequence}</Fact>
        <Fact label="Hash">
          <Hash>{entry.entry_hash}</Hash>
        </Fact>
        <Fact label="Previous hash">
          {entry.prev_hash ? (
            <Hash>{entry.prev_hash}</Hash>
          ) : (
            'None. This entry says it is the first in its chain.'
          )}
        </Fact>
      </dl>
      <section>
        <SectionTitle>Raw entry</SectionTitle>
        <p className="text-small text-muted mb-3">
          Fishhawk can withhold details of other work from this copy, so it may not match the hash.
          An export has the stored entry.
        </p>
        <pre
          tabIndex={0}
          aria-label="Raw entry"
          className="bg-surface text-code focus-visible:outline-ink overflow-x-auto rounded-lg px-4 py-3 font-mono focus-visible:outline-2 focus-visible:outline-offset-3"
        >
          {JSON.stringify(entry, null, 2)}
        </pre>
      </section>
    </>
  );
}
