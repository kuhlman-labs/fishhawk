import { Navigate, useParams } from 'react-router';
import { api } from '@/api/client';
import { isDeploymentArtifact, type DeploymentOutcome } from '@/api/deployment';
import { loadPlan, selectPlan, type PlanSelection } from '@/api/plan';
import { isPullRequestArtifact } from '@/api/pull-request';
import type { Artifact, Stage as StageRow } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { useLive } from '@/api/use-live';
import { BackLink } from '@/components/ui/back-link';
import { Details } from '@/components/ui/details';
import { Fact } from '@/components/ui/fact';
import { FailedPage, LoadingPage, PartFailed } from '@/components/ui/load-state';
import { Notice } from '@/components/ui/notice';
import { Page, SectionTitle } from '@/components/ui/page';
import { PageTitle } from '@/components/ui/page-title';
import { StateText } from '@/components/ui/state-text';
import { OutLink, TextLink } from '@/components/ui/text-link';
import { stateLabel } from '@/lib/state-labels';
import { shortTime } from '@/lib/words';
import { acceptanceLabel, acceptanceSentence, readAcceptance } from '@/work/acceptance-result';
import { AgentLog } from '@/work/agent-log';
import { GithubChecks } from '@/work/github-checks';
import { History } from '@/work/history';
import { evidencePath, workPath } from '@/work/paths';
import { usePlanWarnings } from '@/work/plan-warnings';
import { PlanDocument } from '@/work/plan-document';
import { Rules } from '@/work/rules';
import { failureSentence, stageName } from '@/work/steps';
import { Waiting } from '@/work/waiting';

const CHECK_EVERY_MS = 30_000;

/** One step of a piece of work: what it produced, and what the agent did. */
export function Stage() {
  const { runId, stageId } = useParams<{ runId: string; stageId: string }>();
  if (!runId) return <Navigate to="/runs" replace />;
  if (!stageId) return <Navigate to={workPath(runId)} replace />;
  return <LiveStage key={runId + ':' + stageId} runId={runId} stageId={stageId} />;
}

async function loadStage(runId: string, stageId: string) {
  const [stage, artifacts, acceptance, queue] = await Promise.all([
    api.getStage(stageId),
    api.listStageArtifacts(stageId),
    readAcceptance(runId),
    api.listAttention({ limit: 500 }).catch(() => null),
  ]);
  return {
    stage,
    artifacts: artifacts.items,
    acceptance,
    decisions: queue?.items.filter((item) => item.stage_id === stageId) ?? [],
    decisionsComplete: queue !== null && !queue.truncated && queue.degraded.length === 0,
  };
}

function LiveStage({ runId, stageId }: { runId: string; stageId: string }) {
  const { data, error, checkedAt } = useLive(() => loadStage(runId, stageId), CHECK_EVERY_MS);
  if (!data) {
    return error ? <FailedPage what="this step" error={error} /> : <LoadingPage what="this step" />;
  }
  const { stage, artifacts } = data;
  // The wire also carries `acceptance`, which the type doesn't list.
  const type: string = stage.type;
  const checked = type === 'acceptance' && stage.state === 'succeeded';
  const result = data.acceptance(stageId);
  const byAgent = stage.executor.kind === 'agent';

  return (
    <Page>
      <header className="space-y-3">
        <BackLink to={workPath(runId)}>Back to the work</BackLink>
        <PageTitle>{stageName(type)}</PageTitle>
        <p>
          <StateText
            state={(checked && acceptanceLabel(result)) || stateLabel(stage.state, type)}
          />
          {stage.ended_at
            ? `, ended ${shortTime(stage.ended_at)}`
            : stage.started_at && `, started ${shortTime(stage.started_at)}`}
        </p>
      </header>

      {error && checkedAt && (
        <Notice tone="warning">
          Fishhawk isn&apos;t answering. This page shows how things were at {shortTime(checkedAt)}.
        </Notice>
      )}
      {stage.state === 'failed' && (
        <Notice tone="failed">
          {failureSentence(stage)}
          {stage.failure_reason && (
            <span className="text-small mt-1 block break-words whitespace-pre-wrap">
              {stage.failure_reason}
            </span>
          )}
        </Notice>
      )}
      <Waiting items={data.decisions} complete={data.decisionsComplete} />

      {checked && (
        <section>
          <SectionTitle>Result</SectionTitle>
          <p>
            {acceptanceSentence(result)}{' '}
            <TextLink to={`${evidencePath(runId)}#tests`}>See each check</TextLink>
          </p>
        </section>
      )}
      {type === 'plan' && <Plan selection={selectPlan(artifacts, stageId, 'step')} runId={runId} />}
      {type === 'implement' && (
        <>
          <PullRequest artifact={newest(artifacts, 'pull_request')} />
          <Rules runId={runId} stageId={stageId} />
        </>
      )}
      {type === 'review' && <GithubChecks stageId={stageId} />}
      {type === 'deploy' && <Deployment artifact={newest(artifacts, 'deployment')} />}

      {byAgent && (
        <section>
          <SectionTitle>What the agent did</SectionTitle>
          <AgentLog stageId={stageId} />
        </section>
      )}
      <div>
        {byAgent && started(stage) && (
          <Details label="Instructions the agent received">
            <Prompt stageId={stageId} />
          </Details>
        )}
        <Details label="Every recorded entry for this step">
          <History runId={runId} stageId={stageId} stages={[stage]} />
        </Details>
        <Details label="Technical details">
          <dl>
            <Fact label="Step ID">{stage.id}</Fact>
            <Fact label="Done by">
              {stage.executor.kind === 'agent' ? 'Agent' : 'Person'}, {stage.executor.ref}
            </Fact>
            {stage.resolved_model && <Fact label="Model">{stage.resolved_model}</Fact>}
          </dl>
        </Details>
      </div>
    </Page>
  );
}

function started(stage: StageRow): boolean {
  return stage.state !== 'pending' && stage.state !== 'cancelled';
}

function newest(artifacts: Artifact[], kind: string): Artifact | undefined {
  return artifacts
    .filter((a) => a.kind === kind)
    .sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at))[0];
}

/** Lists of artifacts can leave the content out, so read the one that is shown. */
function useContent(artifact: Artifact) {
  return useAsync(
    async () => artifact.content ?? (await api.getArtifact<unknown>(artifact.id)).content,
    [artifact.id],
  );
}

function Unreadable({ what }: { what: string }) {
  return (
    <Notice tone="warning">
      Fishhawk can&apos;t show {what}, because it is in a form this page doesn&apos;t know.
    </Notice>
  );
}

function Plan({ selection, runId }: { selection: PlanSelection; runId: string }) {
  if (selection.status === 'empty') return <p>The agent hasn&apos;t written a plan yet.</p>;
  if (selection.status !== 'selected') return <Unreadable what="this plan" />;
  return <LoadedPlan key={selection.artifact.id} artifact={selection.artifact} runId={runId} />;
}

function LoadedPlan({ artifact, runId }: { artifact: Artifact; runId: string }) {
  const content = useAsync(() => loadPlan(artifact), [artifact.id]);
  const warnings = usePlanWarnings(runId, artifact.stage_id, artifact.id);
  if (content.status === 'loading') return <p role="status">Loading the plan…</p>;
  if (content.status === 'error') return <PartFailed what="The plan" error={content.error} />;
  if (!content.data) return <Unreadable what="this plan" />;
  return <PlanDocument plan={content.data.plan} warnings={warnings} />;
}

function PullRequest({ artifact }: { artifact?: Artifact }) {
  return (
    <section>
      <SectionTitle>Pull request</SectionTitle>
      {artifact ? (
        <LoadedPullRequest key={artifact.id} artifact={artifact} />
      ) : (
        <p>The agent hasn&apos;t opened one yet.</p>
      )}
    </section>
  );
}

function LoadedPullRequest({ artifact }: { artifact: Artifact }) {
  const content = useContent(artifact);
  if (content.status === 'loading') return <p role="status">Loading the pull request…</p>;
  if (content.status === 'error') {
    return <PartFailed what="The pull request" error={content.error} />;
  }
  if (!isPullRequestArtifact(content.data)) return <Unreadable what="this pull request" />;
  const pr = content.data;
  return (
    <dl>
      <Fact label="On GitHub">
        <OutLink href={pr.pr_url}>
          #{pr.pr_number} {pr.title}
        </OutLink>
      </Fact>
      <Fact label="Changes">
        {pr.files_changed_count === 1 ? '1 file' : `${pr.files_changed_count} files`}
      </Fact>
      <Fact label="Branch">{pr.branch}</Fact>
      <Fact label="Commit">{pr.head_sha}</Fact>
    </dl>
  );
}

const OUTCOMES: Record<DeploymentOutcome, string> = {
  succeeded: 'It worked',
  failed: '✕ It failed',
  partial: '! Only part of it was deployed',
  rolled_back: '! It was rolled back',
};

function Deployment({ artifact }: { artifact?: Artifact }) {
  return (
    <section>
      <SectionTitle>Result</SectionTitle>
      {artifact ? (
        <LoadedDeployment key={artifact.id} artifact={artifact} />
      ) : (
        <p>No result has been reported yet.</p>
      )}
    </section>
  );
}

function LoadedDeployment({ artifact }: { artifact: Artifact }) {
  const content = useContent(artifact);
  if (content.status === 'loading') return <p role="status">Loading the result…</p>;
  if (content.status === 'error') return <PartFailed what="The result" error={content.error} />;
  if (!isDeploymentArtifact(content.data)) return <Unreadable what="this result" />;
  const d = content.data;
  return (
    <dl>
      <Fact label="Result">
        {Object.hasOwn(OUTCOMES, d.outcome) ? OUTCOMES[d.outcome] : `Unknown: ${d.outcome}`}
      </Fact>
      <Fact label="Deployed to">{d.environment}</Fact>
      <Fact label="Version">{d.ref}</Fact>
      <Fact label="Deploy log">
        <OutLink href={d.external_run_url}>Open it</OutLink>
      </Fact>
      {d.rollback_action && (
        <Fact label="Rollback">{d.rollback_action === 'completed' ? 'Finished' : 'Started'}</Fact>
      )}
      {d.rollback_handle && <Fact label="Rollback reference">{d.rollback_handle}</Fact>}
    </dl>
  );
}

function Prompt({ stageId }: { stageId: string }) {
  const prompt = useAsync(() => api.getStagePromptRender(stageId), [stageId]);
  if (prompt.status === 'loading') return <p role="status">Loading the instructions…</p>;
  if (prompt.status === 'error') return <PartFailed what="The instructions" error={prompt.error} />;
  return (
    <pre
      tabIndex={0}
      className="bg-surface text-code max-h-[36rem] overflow-auto rounded-lg p-4 font-mono break-words whitespace-pre-wrap"
    >
      {prompt.data.prompt}
    </pre>
  );
}
