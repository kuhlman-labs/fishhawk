import { useState } from 'react';
import { api } from '@/api/client';
import { loadPlan, selectPlan, type DisplayPlan } from '@/api/plan';
import type { Artifact, AttentionItem } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Details } from '@/components/ui/details';
import { Notice } from '@/components/ui/notice';
import { PlanEvidence } from '@/work/plan-evidence';
import { usePlanWarnings } from '@/work/plan-warnings';
import { latestVerdicts, verdictText } from './latest-verdicts';
import {
  Answers,
  CannotAnswer,
  Evidence,
  Fact,
  FailureNotice,
  Question,
  TextArea,
  WorkLink,
} from './parts';
import { useAnswer } from './use-answer';

interface Props {
  item: AttentionItem;
  /** True when Fishhawk couldn't read everything it knows about this work. */
  incomplete: boolean;
}

export function PlanDecision({ item, incomplete }: Props) {
  if (!item.stage_id?.trim() || !item.run_id?.trim()) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which plan this is, so no answer can be recorded.
      </CannotAnswer>
    );
  }
  return (
    <LoadedPlan
      key={item.id}
      runId={item.run_id}
      item={item}
      incomplete={incomplete}
      stageId={item.stage_id}
    />
  );
}

type Addressed = Props & { stageId: string; runId: string };

function LoadedPlan({ item, incomplete, stageId, runId }: Addressed) {
  const state = useAsync(
    () => Promise.all([api.getStage(stageId), api.listStageArtifacts(stageId)]),
    [stageId],
  );
  if (state.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        Loading the plan…
      </p>
    );
  }
  // Never offer an answer to a plan that couldn't be read.
  if (state.status === 'error') {
    return (
      <CannotAnswer>
        The plan didn&apos;t load, so nothing has been decided here. Reload the page to try again.
      </CannotAnswer>
    );
  }
  const [stage, artifacts] = state.data;
  if (stage?.state !== 'awaiting_approval') {
    return (
      <CannotAnswer>
        This plan is no longer waiting. Someone may have answered it, or the work may have moved on.
      </CannotAnswer>
    );
  }
  const selected = selectPlan(artifacts?.items, stageId, 'decision');
  if (
    stage.id !== stageId ||
    stage.run_id !== runId ||
    stage.type !== 'plan' ||
    selected.status !== 'selected'
  ) {
    return (
      <CannotAnswer>
        Fishhawk can&apos;t identify this plan. Reload the page to try again.
      </CannotAnswer>
    );
  }
  return (
    <ReadPlan
      key={selected.artifact.id}
      artifact={selected.artifact}
      item={item}
      incomplete={incomplete}
      runId={runId}
      stageId={stageId}
    />
  );
}

function ReadPlan({ artifact, ...props }: Addressed & { artifact: Artifact }) {
  const content = useAsync(() => loadPlan(artifact), [artifact.id]);
  const warnings = usePlanWarnings(props.runId, props.stageId, artifact.id);
  if (content.status === 'loading') return <p role="status">Loading the plan…</p>;
  if (content.status === 'error' || !content.data) {
    return (
      <CannotAnswer>
        Fishhawk can&apos;t show this plan, so it shouldn&apos;t be approved from here.
      </CannotAnswer>
    );
  }
  return (
    <PlanQuestion
      {...props}
      warnings={warnings}
      planId={content.data.id}
      plan={content.data.plan}
    />
  );
}

function PlanQuestion({
  item,
  incomplete,
  stageId,
  planId,
  plan,
  warnings,
}: Addressed & {
  planId: string;
  plan: DisplayPlan;
  warnings: ReturnType<typeof usePlanWarnings>;
}) {
  const [message, setMessage] = useState('');
  const [earlier, setEarlier] = useState<string | null>(null);
  const { submitting, failure, send, returnToQueue } = useAnswer({
    plan_changed:
      'The plan was revised while this page was open. Reload the page to read the new one.',
  });

  const verdicts = latestVerdicts(item.context.review_verdicts ?? []);
  const rejections = verdicts.filter((v) => v.verdict === 'reject').length;
  const files = plan.files.length;
  const text = message.trim();
  const [approve, reject] = DECISION_VERBS.plan_gate;

  const answer = (decision: 'approve' | 'reject') =>
    send(
      () =>
        api.submitApproval(stageId, {
          decision,
          comment: text || undefined,
          plan_artifact_id: planId,
        }),
      (result) => {
        // The server kept the earlier answer and dropped this one.
        if (result.duplicate_submission) {
          setEarlier(result.prior_decision === 'reject' ? 'rejected' : 'approved');
          return;
        }
        if (decision === 'reject') {
          returnToQueue(`Rejected the plan for "${item.title}".`);
        } else if (result.state === 'awaiting_approval') {
          returnToQueue(`Recorded your approval for "${item.title}". It still needs more.`);
        } else {
          returnToQueue(
            `Approved the plan for "${item.title}"${text ? ' with your condition' : ''}.`,
          );
        }
      },
    );

  return (
    <article className="space-y-6 [overflow-wrap:anywhere]">
      {plan.canAnswer ? (
        <Question title="Approve this plan?" item={item}>
          <p>The agent proposes this plan for &ldquo;{item.title}&rdquo;.</p>
        </Question>
      ) : (
        <CannotAnswer>Some of the agent’s plan is unreadable.</CannotAnswer>
      )}

      {plan.summary && <Evidence label="The plan">{plan.summary}</Evidence>}
      <PlanEvidence plan={plan} warnings={warnings} />

      <dl>
        <Fact label="Changes">
          {plan.gaps.has('files')
            ? 'File count unknown'
            : files === 1
              ? '1 file'
              : `${files} files`}
          {plan.lines !== undefined && `, about ${plan.lines} lines`}
        </Fact>
        <Fact label="Risks it names">
          {plan.risks.length
            ? plan.risks.join('\n')
            : plan.gaps.has('risks')
              ? 'Unknown'
              : 'None. The plan names no risks or assumptions.'}
        </Fact>
        <Fact label="Reviews">
          {[
            ...verdicts.map(verdictText),
            incomplete
              ? "Unknown whether there are more. Part of this work's record couldn't be read."
              : verdicts.length === 0 && 'No review is recorded.',
          ]
            .filter(Boolean)
            .join('\n')}
        </Fact>
        <Fact label="Not checked">The code. None has been written yet.</Fact>
      </dl>

      <Details label="Show the steps, files and tests">
        <ol className="list-decimal space-y-2 pl-6">
          {plan.steps.map((step) => (
            <li key={step.step} value={step.step} className="break-words whitespace-pre-wrap">
              {step.description}
            </li>
          ))}
        </ol>
        <ul aria-label="Planned files" className="space-y-2">
          {plan.files.map((file) => (
            <li key={`${file.operation}:${file.path}`} className="flex flex-wrap gap-x-3">
              <span className="text-muted w-16">
                {{ create: 'Add', modify: 'Change', delete: 'Delete' }[file.operation]}
              </span>
              <code className="text-code font-mono break-all">{file.path}</code>
            </li>
          ))}
        </ul>
        <dl>
          <Fact label="Tests">{plan.tests ?? 'Unknown'}</Fact>
          <Fact label="If it goes wrong">{plan.rollback ?? 'Unknown'}</Fact>
        </dl>
      </Details>

      {rejections > 0 && (
        <Notice tone="warning">
          {rejections === 1 ? 'A reviewer' : `${rejections} reviewers`} rejected this plan.
          Approving it overrules {rejections === 1 ? 'that review' : 'those reviews'}.
        </Notice>
      )}
      {earlier && (
        <Notice>
          You already {earlier} this plan. That answer stands, and this one was not recorded.
        </Notice>
      )}
      <FailureNotice failure={failure} />

      {plan.canAnswer &&
        warnings.status !== 'loading' &&
        !earlier &&
        (!failure || failure.canAnswer) && (
          <div className="space-y-4">
            <TextArea
              id="message"
              label="Condition or change"
              help="If you approve, the agent must follow this. If you reject, say what should change."
              value={message}
              onChange={setMessage}
              disabled={submitting}
            />
            <Answers
              submitting={submitting}
              hint={text ? "You can't undo this here." : 'To reject it, say what should change.'}
            >
              <Button
                variant="primary"
                data-decision-verb={approve}
                disabled={submitting}
                onClick={() => answer('approve')}
              >
                {approve} {text ? 'with this condition' : 'plan'}
              </Button>
              <Button
                variant="secondary"
                data-decision-verb={reject}
                disabled={submitting || !text}
                onClick={() => text && answer('reject')}
              >
                {reject} plan
              </Button>
            </Answers>
          </div>
        )}
      <WorkLink item={item} />
    </article>
  );
}
