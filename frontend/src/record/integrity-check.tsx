import { useState } from 'react';
import { Link } from 'react-router';
import { api } from '@/api/client';
import type { AuditExport } from '@/api/types';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { countWord, shortTime } from '@/lib/words';
import { entryPath, recordExportPath } from '@/record/paths';
import {
  verifyExportChain,
  type ChainIssue,
  type ChainIssueKind,
  type ChainVerification,
} from '@/repo/chain-verification';

/** Pieces of work read per request. The server never splits one across parts. */
export const CHECK_SIZE = 25;
const SHOWN_ISSUES = 5;

const BROKEN: Partial<Record<ChainIssueKind, string>> = {
  chain_broken: "doesn't link to the entry before it",
  first_entry_has_prev_hash: 'is the first one read, but it links to an earlier entry',
  sequence_not_monotonic: 'is out of order',
};

const NOT_CONFIRMED =
  "Fishhawk didn't confirm that this is everything, so some work may not have been checked.";

/** A broken link, and the page of the entry that has it. */
interface Broken {
  issue: ChainIssue;
  to: string;
}

interface Check {
  result: ChainVerification;
  broken: Broken[];
  nextCursor: string | null;
  startedAt: Date;
}

/*
 * The export files entries without a run under an account's id, so the link has
 * to come from the entry itself.
 */
function findBroken(data: AuditExport, { issues }: ChainVerification): Broken[] {
  return issues
    .filter((issue) => issue.kind in BROKEN)
    .map((issue) => {
      const entry = data.runs[issue.runId].audit_entries.find(
        (e) => e.sequence === issue.sequence,
      )!;
      return { issue, to: entryPath(entry) };
    });
}

/** A later part can only make the result worse. */
function addPart(before: ChainVerification, part: ChainVerification): ChainVerification {
  const worst = (['fail', 'unverifiable', 'pass'] as const).find(
    (s) => before.status === s || part.status === s,
  )!;
  return {
    status: worst,
    runsVerified: before.runsVerified + part.runsVerified,
    entriesChecked: before.entriesChecked + part.entriesChecked,
    issues: [...before.issues, ...part.issues],
    complete: part.complete,
  };
}

const things = (n: number, one: string, many: string) =>
  `${n < 10 ? countWord(n) : n.toLocaleString()} ${n === 1 ? one : many}`;

/*
 * Says when the record was checked, what was read and what was found. The
 * browser can compare links between entries, but it can't recompute a hash or
 * verify a signature (see chain-verification.ts), so nothing here may say that
 * the record is unchanged.
 */
export function IntegrityCheck({ repo }: { repo?: string }) {
  const [check, setCheck] = useState<Check | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function run(from: Check | null) {
    setBusy(true);
    setError(null);
    const startedAt = from?.startedAt ?? new Date();
    try {
      const page = await api.getAuditExportPage({
        repo,
        limit: CHECK_SIZE,
        cursor: from?.nextCursor ?? undefined,
      });
      const part = verifyExportChain(page.data, { complete: page.complete });
      setCheck({
        result: from ? addPart(from.result, part) : part,
        broken: [...(from?.broken ?? []), ...findBroken(page.data, part)],
        nextCursor: page.nextCursor,
        startedAt,
      });
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  const canContinue = check !== null && !check.result.complete && check.nextCursor !== null;
  return (
    <section aria-label="Check for tampering" className="space-y-3">
      <div aria-live="polite" className="space-y-3">
        {!check && !error && (
          <p className="text-muted">Not checked for tampering since you opened this page.</p>
        )}
        {check && <Result check={check} repo={repo} />}
        {error && (
          <Notice tone="warning">
            {check
              ? "The next part couldn't be read, so it wasn't checked."
              : "The check didn't finish, so nothing is known about tampering."}
            <span className="text-small text-muted block">{error}</span>
          </Notice>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-3">
        {canContinue && (
          <Button variant="secondary" size="touch" disabled={busy} onClick={() => void run(check)}>
            Check older work
          </Button>
        )}
        <Button variant="secondary" size="touch" disabled={busy} onClick={() => void run(null)}>
          {check || error ? 'Check again' : 'Check for tampering'}
        </Button>
        <span role="status" className="text-small text-muted">
          {busy && 'Reading and comparing entries…'}
        </span>
      </div>
    </section>
  );
}

function Result({ check, repo }: { check: Check; repo?: string }) {
  const { result, broken, startedAt } = check;
  const { issues, entriesChecked, runsVerified, complete } = result;
  const of = (...kinds: ChainIssueKind[]) => issues.filter((i) => kinds.includes(i.kind));
  const unreadable = of('malformed_export');
  const missing = of('missing_signing_key').length;
  const early = of('signing_key_not_yet_valid').length;
  const expired = of('signing_key_expired').length;
  const at = shortTime(startedAt);
  const where = repo ? ` in ${repo}` : '';

  let headline = null;
  if (broken.length === 0 && unreadable.length === 0) {
    headline =
      entriesChecked === 0
        ? `Checked at ${at}, but there were no entries to compare.`
        : `Checked for tampering at ${at}: no broken links between entries.`;
  }

  return (
    <>
      {broken.length > 0 && (
        <Notice tone="failed">
          <p>
            Checked for tampering at {at}: {things(broken.length, 'broken link', 'broken links')}{' '}
            found. Don&apos;t rely on these entries until someone finds out why.
          </p>
          <ul className="mt-2 space-y-1">
            {broken.slice(0, SHOWN_ISSUES).map(({ issue, to }) => (
              <li key={`${issue.kind}-${issue.runId}-${issue.sequence}`} className="break-words">
                <Link to={to} className="underline underline-offset-4">
                  Entry {issue.sequence}
                </Link>{' '}
                {BROKEN[issue.kind]}.
              </li>
            ))}
            {broken.length > SHOWN_ISSUES && <li>…and {broken.length - SHOWN_ISSUES} more.</li>}
          </ul>
        </Notice>
      )}
      {unreadable.length > 0 && (
        <Notice tone="warning">
          Part of the record came back in a form this page can&apos;t read, so that part was not
          checked.
          <span className="text-small text-muted block">{unreadable[0].detail}</span>
        </Notice>
      )}
      {headline && <p>{headline}</p>}
      {entriesChecked > 0 && (
        <p>
          Compared {things(entriesChecked, 'entry', 'entries')} in{' '}
          {things(runsVerified, 'chain', 'chains')}
          {where}. Each piece of work has its own chain.{' '}
          {complete
            ? 'That is everything your account can export.'
            : check.nextCursor
              ? 'Older work was not checked.'
              : NOT_CONFIRMED}
        </p>
      )}
      {entriesChecked === 0 && !complete && (
        <p>{check.nextCursor ? 'Older work was not checked.' : NOT_CONFIRMED}</p>
      )}
      {missing + early > 0 && (
        <p>
          <span aria-hidden className="text-warning font-semibold">
            !{' '}
          </span>
          {missing > 0 && `Chains without a signing key: ${missing}. `}
          {early > 0 && `Chains with a key issued after the check: ${early}. `}
          Their logs can&apos;t be confirmed as signed.
        </p>
      )}
      {expired > 0 && (
        <p className="text-muted">
          Chains whose signing key has expired: {expired}. Keys last a short time, so this is normal
          for finished work.
        </p>
      )}
      <p className="text-small text-muted">
        This compares each entry with the one before it. It doesn&apos;t recompute hashes or verify
        signatures, so it can&apos;t prove that nothing was changed. For proof,{' '}
        <Link to={recordExportPath(repo)} className="underline underline-offset-4">
          export the record
        </Link>{' '}
        and run <code className="text-code font-mono">fishhawk-verify</code> on the file.
      </p>
    </>
  );
}
