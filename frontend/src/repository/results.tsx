import type { ReactNode } from 'react';
import type {
  RepoBudgetBurn,
  RepoEconomics,
  RepoEconomicsResponse,
  RepoHealth,
  RepoThroughput,
} from '@/api/types';
import type { AsyncState } from '@/api/use-async';
import { Details } from '@/components/ui/details';
import { Notice } from '@/components/ui/notice';
import { SectionTitle } from '@/components/ui/page';
import { Fact } from '@/decisions/parts';
import { durationWords, listWords, plainId } from '@/lib/words';

export interface ResultReads {
  throughput: AsyncState<RepoThroughput>;
  economics: AsyncState<RepoEconomicsResponse>;
  health: AsyncState<RepoHealth>;
}

const usd = (amount: number) =>
  amount.toLocaleString('en-US', { style: 'currency', currency: 'USD' });

/** The server answers `{}` when it has no cost records. That isn't a cost of zero. */
const hasCost = (data: RepoEconomicsResponse): data is RepoEconomics => 'weeks' in data;

/** One figure from one read. A missing one is named, never shown as a number. */
function value<T>(state: AsyncState<T>, read: (data: T) => string): string {
  if (state.status === 'loading') return 'Loading…';
  if (state.status === 'error') return 'Unknown';
  return read(state.data);
}

const atLeast = (truncated: boolean | undefined, text: string) =>
  truncated ? `At least ${text}` : text;

/** Weeks start on Monday in UTC, so the date is read in UTC too. */
function periodStart(reads: ResultReads): string | null {
  for (const state of [reads.throughput, reads.health, reads.economics]) {
    if (state.status !== 'ok' || !('window_start' in state.data)) continue;
    const start = new Date(state.data.window_start);
    if (Number.isNaN(start.getTime())) continue;
    return start.toLocaleDateString(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' });
  }
  return null;
}

export function Results(reads: ResultReads) {
  const { throughput, economics, health } = reads;
  const start = periodStart(reads);
  const unread = [
    throughput.status === 'error' && 'shipped work and waiting times',
    health.status === 'error' && 'checks',
    economics.status === 'error' && 'spending',
  ].filter((what) => what !== false);
  const truncated = [throughput, economics, health].some(
    (state) => state.status === 'ok' && state.data.truncated,
  );
  const budgets =
    economics.status === 'ok' && hasCost(economics.data) ? (economics.data.budgets ?? []) : [];

  return (
    <section className="space-y-4">
      <SectionTitle>{start ? `Results since ${start}` : 'Results'}</SectionTitle>
      {!start && (
        <p className="text-muted">Fishhawk hasn&apos;t said which period these results cover.</p>
      )}
      {unread.length > 0 && (
        <Notice tone="warning">
          {`Figures for ${listWords(unread)} didn't load. Reload the page to try again.`}
        </Notice>
      )}
      {truncated && (
        <Notice tone="warning">
          There was too much work to count all of it, so these figures are incomplete.
        </Notice>
      )}
      {budgets
        .filter((b) => b.tier !== 'ok')
        .map((b) => (
          <Notice key={`${b.workflow_id}:${b.period}`} tone="warning">
            {b.spent_usd >= b.limit_usd ? 'Over budget' : 'Close to the budget'}: {spent(b)}
          </Notice>
        ))}
      <dl className="grid grid-cols-2 gap-x-6 gap-y-4 sm:grid-cols-4">
        <Figure
          label="Changes shipped"
          value={value(throughput, (d) => atLeast(d.truncated, String(d.merged_changes)))}
        />
        <Figure
          label="Usual wait for people"
          value={value(throughput, (d) =>
            d.wait_on_human && d.wait_on_human.runs > 0
              ? durationWords(d.wait_on_human.median_total_wait_seconds)
              : 'Not recorded',
          )}
        />
        <Figure
          label="Passed acceptance checks"
          value={value(health, (d) =>
            d.acceptance_samples > 0
              ? `${d.acceptance_passed} of ${d.acceptance_samples}`
              : 'None checked',
          )}
        />
        <Figure
          label="Spent"
          value={value(economics, (d) =>
            hasCost(d) ? atLeast(d.truncated, usd(d.total_cost_usd)) : 'Not recorded',
          )}
        />
      </dl>
      <Details label="Plans, fixes, failures and budgets">
        <MoreResults {...reads} budgets={budgets} />
      </Details>
    </section>
  );
}

function Figure({ label, value }: { label: string; value: string }) {
  return (
    <div className="flex flex-col-reverse justify-end">
      <dt className="text-small text-muted">{label}</dt>
      <dd className="text-decision font-semibold tabular-nums">{value}</dd>
    </div>
  );
}

function spent(b: RepoBudgetBurn): string {
  const period = b.period === 'weekly' ? 'this week' : 'this month';
  return `${usd(b.spent_usd)} of ${usd(b.limit_usd)} spent on ${plainId(b.workflow_id)} ${period}.`;
}

function MoreResults({
  throughput,
  economics,
  health,
  budgets,
}: ResultReads & { budgets: RepoBudgetBurn[] }) {
  const ofPlans = (d: RepoHealth) =>
    d.plan_approval_samples > 0
      ? `${d.plan_first_shot_approvals} of ${d.plan_approval_samples}`
      : 'No plans were approved.';
  const acceptance = (d: RepoHealth) =>
    d.acceptance_samples > 0
      ? `${d.acceptance_passed} passed, ${d.acceptance_failed} failed, ${d.acceptance_undecidable} couldn't be decided, ${d.acceptance_not_validated} had nothing checked`
      : 'None checked';
  const failures = (d: RepoHealth) =>
    String(Object.values(d.failure_categories).reduce((sum, n) => sum + n, 0));
  const mergeTime = (d: RepoThroughput) => {
    const left =
      d.cycle_time_excluded > 0
        ? ` ${d.cycle_time_excluded} left out: no merge time recorded.`
        : '';
    return d.cycle_time_samples > 0
      ? `${durationWords(d.median_cycle_time_seconds)}, from ${d.cycle_time_samples} of the changes.${left}`
      : `Not recorded.${left}`;
  };
  const rows: [string, ReactNode][] = [
    ['Usual time from start to merge', value(throughput, mergeTime)],
    ['Plans approved the first time', value(health, ofPlans)],
    [
      'Work that needed a fix',
      value(health, (d) =>
        d.runs_considered > 0 ? `${d.fixup_runs} of ${d.runs_considered}` : 'No work to count.',
      ),
    ],
    ['Acceptance checks', value(health, acceptance)],
    ['Steps that failed', value(health, failures)],
    [
      'Cost per shipped change',
      value(economics, (d) =>
        hasCost(d) && d.merged_changes > 0 ? usd(d.cost_per_merged_change_usd) : 'Not recorded',
      ),
    ],
    [
      'Budgets',
      value(economics, (d) => {
        if (!hasCost(d)) return 'Not recorded';
        return budgets.length > 0 ? budgets.map(spent).join('\n') : 'None set';
      }),
    ],
  ];
  return (
    <dl>
      {rows.map(([label, content]) => (
        <Fact key={label} label={label}>
          {content}
        </Fact>
      ))}
    </dl>
  );
}
