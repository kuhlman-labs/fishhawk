import { Navigate, useParams } from 'react-router';
import { api } from '@/api/client';
import type { CampaignNextAction, CampaignRollup, OperatorAgentOverride } from '@/api/types';
import { useLive } from '@/api/use-live';
import { BackLink } from '@/components/ui/back-link';
import { Details } from '@/components/ui/details';
import { Fact } from '@/components/ui/fact';
import { FailedPage, LoadingPage } from '@/components/ui/load-state';
import { Notice } from '@/components/ui/notice';
import { Page, SectionTitle } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { Row } from '@/components/ui/row';
import { StateText } from '@/components/ui/state-text';
import { countWord, countWordCap, epicName, shortTime } from '@/lib/words';
import { issueName, itemFact, itemState } from '@/work/campaign-item';
import { workPath } from '@/work/paths';
import { Waiting } from '@/work/waiting';

const CHECK_EVERY_MS = 30_000;

/** A campaign: the pieces of work an epic was split into. */
export function CampaignPage() {
  const { campaignId } = useParams<{ campaignId: string }>();
  if (!campaignId) return <Navigate to="/campaigns" replace />;
  return <LiveCampaign key={campaignId} campaignId={campaignId} />;
}

async function loadCampaign(campaignId: string) {
  const [status, queue] = await Promise.all([
    api.getCampaignStatus(campaignId),
    api.listAttention({ limit: 500 }).catch(() => null),
  ]);
  const runs = new Set(status.items.flatMap((item) => (item.run_id ? [item.run_id] : [])));
  return {
    status,
    decisions:
      queue?.items.filter(
        (item) => item.campaign_id === campaignId || (item.run_id && runs.has(item.run_id)),
      ) ?? [],
    decisionsComplete: queue !== null && !queue.truncated && queue.degraded.length === 0,
  };
}

const PARTS: [key: keyof CampaignRollup, label: string][] = [
  ['running', 'in progress'],
  ['paused', 'paused'],
  ['replanning', 'being replanned'],
  ['eligible', 'ready to start'],
  ['human_led', 'for a person to do'],
  ['blocked', 'waiting for other work'],
  ['failed', 'failed'],
  ['cancelled', 'cancelled'],
];

function progress(rollup: CampaignRollup, total: number): string {
  const rest = PARTS.flatMap(([key, label]) => {
    const n = rollup[key]?.length ?? 0;
    return n > 0 ? [`${countWord(n)} ${label}`] : [];
  });
  return `${[`${countWordCap(rollup.done.length)} of ${countWord(total)} done`, ...rest].join(', ')}.`;
}

function nextSentence(next: CampaignNextAction): string {
  // The server can add actions before this page knows them.
  const action: string = next.action;
  switch (action) {
    case 'complete':
      return 'Every piece of work has finished.';
    case 'start_run':
      return next.issue_ref ? `Next to start: ${issueName(next.issue_ref)}.` : 'More can start.';
    case 'wait':
      return 'Nothing more can start until current work finishes.';
    case 'resume':
      return "This campaign is paused. It won't go on until someone resumes it.";
    case 'attention':
      return `${next.issue_ref ? issueName(next.issue_ref) : 'Something here'} needs a person.`;
    case 'attend_human_led':
      return `${next.issue_ref ? issueName(next.issue_ref) : 'The next issue'} is for a person to do.`;
    case 'closed':
      return 'This campaign is closed, so nothing more will start.';
    default:
      return `This page doesn't know what comes next here ("${action}").`;
  }
}

function LiveCampaign({ campaignId }: { campaignId: string }) {
  const { data, error, checkedAt } = useLive(() => loadCampaign(campaignId), CHECK_EVERY_MS);
  if (!data) {
    return error ? (
      <FailedPage what="this campaign" error={error} />
    ) : (
      <LoadingPage what="this campaign" />
    );
  }
  const { campaign, items, rollup, next_action: next } = data.status;
  // These sentences already say everything the server's explanation does.
  const explained = !['complete', 'start_run', 'wait'].includes(next.action);
  return (
    <Page>
      <header className="space-y-3">
        <BackLink to="/campaigns">All campaigns</BackLink>
        <PageTitle>{epicName(campaign.epic_ref)}</PageTitle>
        <p>
          {items.length > 0 && `${progress(rollup, items.length)} `}
          {nextSentence(next)}
        </p>
        {explained && next.detail && <p className="break-words">{next.detail}</p>}
        <p className="text-small text-muted">
          {campaign.repo}, started {shortTime(campaign.created_at)}
        </p>
      </header>

      {error && checkedAt && (
        <Notice tone="warning">
          Fishhawk isn&apos;t answering. This page shows how things were at {shortTime(checkedAt)}.
        </Notice>
      )}
      <Waiting items={data.decisions} complete={data.decisionsComplete} />

      <section>
        <SectionTitle>Pieces of work</SectionTitle>
        {items.length === 0 ? (
          <p>This campaign has no pieces of work yet.</p>
        ) : (
          <ul>
            {items.map((item) => (
              <Row
                key={item.id}
                to={item.run_id ? workPath(item.run_id) : undefined}
                name={issueName(item.issue_ref)}
                fact={itemFact(item)}
                end={<StateText state={itemState(item)} />}
              />
            ))}
          </ul>
        )}
      </section>

      <div>
        {campaign.operator_agent && (
          <Details label="Agent limits for this campaign">
            <Limits limits={campaign.operator_agent} />
          </Details>
        )}
        <Details label="Technical details">
          <dl>
            <Fact label="Campaign ID">{campaign.id}</Fact>
            <Fact label="State">{campaign.state}</Fact>
            <Fact label="Pause policy">{campaign.pause_policy}</Fact>
            <Fact label="Last change">{shortTime(campaign.updated_at)}</Fact>
          </dl>
        </Details>
      </div>
    </Page>
  );
}

const ACTIONS: [key: keyof OperatorAgentOverride, label: string][] = [
  ['may_approve', 'Approve'],
  ['may_route_fixup', 'Send work back for fixes'],
  ['may_waive', 'Waive concerns'],
  ['may_retry', 'Try failed work again'],
  ['may_merge', 'Merge'],
];

/** These replace the limits of every piece of work here. They don't add to them. */
function Limits({ limits }: { limits: OperatorAgentOverride }) {
  return (
    <>
      <p>These replace the usual limits for every piece of work in this campaign.</p>
      <dl>
        {ACTIONS.map(([key, label]) => (
          <Fact key={key} label={label}>
            {limits[key] ? `An agent may, when: ${String(limits[key])}` : 'Only a person'}
          </Fact>
        ))}
        {limits.must_page_human && limits.must_page_human.length > 0 && (
          <Fact label="Always asks a person">{limits.must_page_human.join('\n')}</Fact>
        )}
      </dl>
    </>
  );
}
