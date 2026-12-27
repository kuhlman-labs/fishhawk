import { Navigate, useParams, useSearchParams } from 'react-router';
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
import { OutLink, TextLink } from '@/components/ui/text-link';
import { shortTime, workName } from '@/lib/words';
import { ENTRY_QUERY_PARAM, parseEntryParam } from '@/run-narrative/narrative';
import { acceptanceSentence } from '@/work/acceptance-result';
import { Attempts } from '@/work/attempts';
import { History } from '@/work/history';
import { loadWork } from '@/work/load-work';
import { entryPath, evidencePath, stagePath, workPath } from '@/work/paths';
import { failureSentence, inOrder, progressSentence, stepsOf } from '@/work/steps';
import { Waiting } from '@/work/waiting';

const CHECK_EVERY_MS = 30_000;

/** One piece of work: how it is going, and what it needs. */
export function Work() {
  const { runId } = useParams<{ runId: string }>();
  const [params] = useSearchParams();
  if (!runId) return <Navigate to="/runs" replace />;
  // Published links name one entry as ?entry=N.
  const entry = parseEntryParam(params.get(ENTRY_QUERY_PARAM));
  if (entry !== null) return <Navigate to={entryPath(runId, entry)} replace />;
  return <LiveWork key={runId} runId={runId} />;
}

function LiveWork({ runId }: { runId: string }) {
  const { data, error, checkedAt } = useLive(() => loadWork(runId), CHECK_EVERY_MS);
  if (!data) {
    return error ? <FailedPage what="this work" error={error} /> : <LoadingPage what="this work" />;
  }

  const { run, stages, merge, acceptance } = data;
  const steps = stages && stepsOf(stages, merge, acceptance);
  const failed = stages ? inOrder(stages).filter((s) => s.state === 'failed') : [];
  // While the checks run again, an earlier failure is no longer where things stand.
  const checksFailed = stages
    ? stages.some(
        (s) =>
          (s.type as string) === 'acceptance' &&
          s.state === 'succeeded' &&
          acceptance(s.id) === 'failed',
      )
    : acceptance() === 'failed';
  const name = workName(run);

  return (
    <Page>
      <header className="space-y-3">
        <BackLink to="/">Now</BackLink>
        <PageTitle>{name}</PageTitle>
        {failed.length === 0 && !checksFailed && <p>{progressSentence(run, steps, merge)}</p>}
        <p className="text-small text-muted">
          {run.repo}, started {shortTime(run.created_at)}
        </p>
      </header>

      {error && checkedAt && (
        <Notice tone="warning">
          Fishhawk isn&apos;t answering. This page shows how things were at {shortTime(checkedAt)}.
        </Notice>
      )}

      {failed.map((stage) => (
        <Notice key={stage.id} tone="failed">
          {failureSentence(stage)}
          {stage.failure_reason && (
            <span className="text-small mt-1 block break-words whitespace-pre-wrap">
              {stage.failure_reason}
            </span>
          )}
        </Notice>
      ))}

      {checksFailed && (
        <Notice tone="failed">
          {acceptanceSentence('failed')}{' '}
          <TextLink to={`${evidencePath(run.id)}#tests`}>See which ones</TextLink>
        </Notice>
      )}

      <Waiting items={data.decisions} complete={data.decisionsComplete} />

      <section>
        <SectionTitle>Steps</SectionTitle>
        {steps === null ? (
          <Notice tone="warning">
            The steps didn&apos;t load. This page checks again every 30 seconds.
          </Notice>
        ) : steps.length === 0 ? (
          <p>No steps yet.</p>
        ) : (
          <ol>
            {steps.map((step) => (
              <Row
                key={step.stage?.id ?? step.name}
                to={step.stage && stagePath(run.id, step.stage.id)}
                name={step.name}
                end={<StateText state={step.state} />}
              />
            ))}
          </ol>
        )}
      </section>

      <ul className="space-y-3">
        <li>
          <TextLink to={evidencePath(run.id)}>See the evidence</TextLink>
        </li>
        {run.pull_request_url && (
          <li>
            <OutLink href={run.pull_request_url}>Pull request on GitHub</OutLink>
          </li>
        )}
        {run.issue_context?.url && (
          <li>
            <OutLink href={run.issue_context.url}>Issue on GitHub</OutLink>
          </li>
        )}
      </ul>

      <Attempts run={run} />

      <div>
        <Details id="audit" label="Every recorded entry">
          <History runId={run.id} stages={stages ?? []} />
        </Details>
        <Details label="Technical details">
          <dl>
            <Fact label="Run ID">{run.id}</Fact>
            <Fact label="Workflow">{run.workflow_id}</Fact>
            <Fact label="Workflow version">{run.workflow_sha}</Fact>
            <Fact label="Started by">
              {run.trigger_source}
              {run.trigger_ref && `, ${run.trigger_ref}`}
            </Fact>
            {run.retry_attempt > 0 && (
              <Fact label="Attempt">
                Retry {run.retry_attempt} of {run.max_retries_snapshot}
              </Fact>
            )}
            {run.parent_run_id && (
              <Fact label="Follows">
                <TextLink to={workPath(run.parent_run_id)}>{run.parent_run_id}</TextLink>
              </Fact>
            )}
            {run.cost_usd_total !== undefined && (
              <Fact label="Cost so far">${run.cost_usd_total.toFixed(2)}</Fact>
            )}
          </dl>
        </Details>
      </div>
    </Page>
  );
}
