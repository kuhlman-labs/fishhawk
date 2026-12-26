import { useState, type FormEvent } from 'react';
import { Link, useSearchParams } from 'react-router';
import { api, ApiClientError, type ExportKind, type ExportSelection } from '@/api/client';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { Page } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { TextInput } from '@/decisions/parts';
import { recordPath } from '@/record/paths';

/** Pieces of work in one file. The server's default. */
const PART_SIZE = 50;
const EXPORT_SCOPE = 'read:audit-export';

const KINDS: { value: ExportKind; label: string; help: string; file: string }[] = [
  {
    value: 'record',
    label: 'Full record (JSON)',
    help: 'Every entry with its hashes. The fishhawk-verify program checks this file for tampering.',
    file: 'audit-export.json',
  },
  {
    value: 'spreadsheet',
    label: 'Spreadsheet (CSV)',
    help: "One row for each entry. Long details are shortened, so this file can't be used to check for tampering.",
    file: 'audit-export.csv',
  },
  {
    value: 'report',
    label: 'Report of changes (Markdown)',
    help: 'Each change agents and people made, with its approvals, reviews and merge.',
    file: 'agent-changes.md',
  },
  {
    value: 'report-data',
    label: 'Report of changes (JSON)',
    help: 'The same report, for other programs to read.',
    file: 'agent-changes.json',
  },
];

interface Part {
  kind: ExportKind;
  selection: ExportSelection;
  number: number;
}

interface Saved extends Part {
  complete: boolean;
  nextCursor: string | null;
}

/** Reads `filename="…"` out of a Content-Disposition header, if present. */
function filenameFrom(header: string | null): string | null {
  return header?.match(/filename="?([^";]+)"?/)?.[1] ?? null;
}

function fallbackName({ kind, selection, number }: Part): string {
  const repo = selection.repo ? `-${selection.repo.replaceAll('/', '-')}` : '';
  const [base, extension] = KINDS.find((k) => k.value === kind)!.file.split('.');
  return `fishhawk-${base}${repo}${number > 1 ? `-part-${number}` : ''}.${extension}`;
}

function save(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  try {
    anchor.href = url;
    anchor.download = name;
    document.body.appendChild(anchor);
    anchor.click();
  } finally {
    anchor.remove();
    URL.revokeObjectURL(url);
  }
}

/** The reader's own day, as the instant it starts or ends. */
function dayEdge(day: string, edge: 'start' | 'end'): string | undefined {
  if (!day) return undefined;
  const date = new Date(`${day}T${edge === 'start' ? '00:00:00.000' : '23:59:59.999'}`);
  return Number.isNaN(date.getTime()) ? undefined : date.toISOString();
}

export function RecordExport() {
  const repo = useSearchParams()[0].get('repo')?.trim() ?? '';
  const [kind, setKind] = useState<ExportKind>('record');
  const [repository, setRepository] = useState(repo);
  const [from, setFrom] = useState('');
  const [to, setTo] = useState('');
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState<Saved | null>(null);
  const [error, setError] = useState<unknown>(null);

  const backwards = from !== '' && to !== '' && from > to;

  async function download(part: Part) {
    setBusy(true);
    setError(null);
    try {
      const res = await api.getAuditExportDownload({ kind: part.kind, ...part.selection });
      const name = filenameFrom(res.headers.get('Content-Disposition')) ?? fallbackName(part);
      save(await res.blob(), name);
      setSaved({
        ...part,
        // Only an exact "true" means there is no more.
        complete: res.headers.get('X-Fishhawk-Export-Complete') === 'true',
        nextCursor: res.headers.get('X-Fishhawk-Export-Next-Cursor'),
      });
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  function submit(event: FormEvent) {
    event.preventDefault();
    if (busy || backwards) return;
    setSaved(null);
    void download({
      kind,
      number: 1,
      selection: {
        repo: repository.trim() || undefined,
        from: dayEdge(from, 'start'),
        to: dayEdge(to, 'end'),
        limit: PART_SIZE,
      },
    });
  }

  return (
    <Page>
      <div className="space-y-6">
        <p>
          <Link to={recordPath(repo)} className="text-muted underline underline-offset-4">
            Record
          </Link>
        </p>
        <header className="space-y-3">
          <PageTitle>Export the record</PageTitle>
          <p>
            Each file covers up to {PART_SIZE} pieces of work, newest first. If more match, you can
            download the next part.
          </p>
        </header>
        <form onSubmit={submit} className="space-y-6">
          <fieldset>
            <legend className="text-section mb-3 font-semibold">What to export</legend>
            {KINDS.map(({ value, label, help }) => (
              <label
                key={value}
                className="border-line flex min-h-11 cursor-pointer items-baseline gap-3 border-t py-3"
              >
                <input
                  type="radio"
                  name="kind"
                  value={value}
                  checked={kind === value}
                  onChange={() => setKind(value)}
                  className="accent-ink focus-visible:outline-ink size-4 shrink-0 translate-y-0.5 focus-visible:outline-2 focus-visible:outline-offset-3"
                />
                <span className="min-w-0">
                  {label}
                  <span className="text-small text-muted block">{help}</span>
                </span>
              </label>
            ))}
          </fieldset>
          <TextInput
            id="export-repo"
            label="Repository, as owner/name. Leave empty for all."
            value={repository}
            onChange={setRepository}
          />
          <div className="grid gap-4 sm:grid-cols-2">
            <TextInput
              id="export-from"
              type="date"
              label="Work started on or after"
              value={from}
              onChange={setFrom}
            />
            <TextInput
              id="export-to"
              type="date"
              label="Work started on or before"
              value={to}
              onChange={setTo}
            />
          </div>
          {(kind === 'record' || kind === 'spreadsheet') && (
            <p className="text-small text-muted">
              The first file also has entries that belong to no piece of work, such as sign-ins,
              whatever you choose above.
            </p>
          )}
          <div className="flex flex-wrap items-center gap-3">
            <Button type="submit" variant="primary" size="touch" disabled={busy || backwards}>
              Download
            </Button>
            <span role="status" className="text-small text-muted">
              {busy && 'Preparing the file…'}
              {backwards && 'The first date is after the second.'}
            </span>
          </div>
        </form>
        {error !== null && <ExportFailed error={error} />}
        {saved && !busy && error === null && (
          <Notice tone={saved.complete || saved.nextCursor ? 'plain' : 'warning'}>
            {saved.complete ? (
              <p>
                {saved.number === 1
                  ? 'Downloaded everything that matched.'
                  : `Downloaded part ${saved.number}, the last one.`}
              </p>
            ) : saved.nextCursor ? (
              <p>Downloaded part {saved.number}. Older work isn&apos;t in this file.</p>
            ) : (
              <p>
                Downloaded a file, but Fishhawk didn&apos;t confirm that it holds everything that
                matched. Treat it as incomplete.
              </p>
            )}
          </Notice>
        )}
        {saved && !saved.complete && saved.nextCursor && (
          <Button
            variant="secondary"
            size="touch"
            disabled={busy}
            onClick={() =>
              void download({
                kind: saved.kind,
                number: saved.number + 1,
                selection: { ...saved.selection, cursor: saved.nextCursor! },
              })
            }
          >
            Download part {saved.number + 1}
          </Button>
        )}
      </div>
    </Page>
  );
}

function ExportFailed({ error }: { error: unknown }) {
  if (error instanceof ApiClientError && error.status === 403) {
    if (error.body?.error === 'audit_export_requires_human') {
      return (
        <Notice tone="failed">
          Nothing was downloaded. Only a person can export the record, and this session belongs to
          an agent.
        </Notice>
      );
    }
    const named = error.body?.details?.required_scope;
    return (
      <Notice tone="failed">
        Nothing was downloaded. You need the permission{' '}
        <code className="text-code font-mono break-all">
          {typeof named === 'string' && named ? named : EXPORT_SCOPE}
        </code>
        . Sign in with an account or token that has it, then try again.
      </Notice>
    );
  }
  return (
    <Notice tone="failed">
      The download didn&apos;t finish. Try again.
      <span className="text-small text-muted block">
        {error instanceof Error ? error.message : String(error)}
      </span>
    </Notice>
  );
}
