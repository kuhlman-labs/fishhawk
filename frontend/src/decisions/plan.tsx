import { useState } from 'react';
import { api } from '@/api/client';
import { isStandardV1Plan, type StandardV1Plan } from '@/api/plan';
import type { Artifact, AttentionItem } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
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
import { beforeSending, OutdatedError, useAnswer } from './use-answer';

/** The plan being decided is the newest one; earlier rounds stay listed. */
function newestPlan(artifacts: Artifact[]): Artifact | undefined {
  return artifacts
    .filter((a) => a.kind === 'plan' && a.schema_version === 'standard_v1')
    .sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at))[0];
}

interface Props {
  item: AttentionItem;
  /** True when Fishhawk couldn't read everything it knows about this work. */
  incomplete: boolean;
}

export function PlanDecision({ item, incomplete }: Props) {
  if (!item.stage_id || !item.run_id) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which plan this is, so no answer can be recorded.
      </CannotAnswer>
    );
  }
  return <LoadedPlan item={item} incomplete={incomplete} stageId={item.stage_id} />;
}

function LoadedPlan({ item, incomplete, stageId }: Props & { stageId: string }) {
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
  if (stage.state !== 'awaiting_approval') {
    return (
      <CannotAnswer>
        This plan is no longer waiting. Someone may have answered it, or the work may have moved on.
      </CannotAnswer>
    );
  }
  const artifact = newestPlan(artifacts.items);
  const plan = artifact?.content;
  if (!artifact || !isStandardV1Plan(plan)) {
    return (
      <CannotAnswer>
        Fishhawk can&apos;t show this plan, so it shouldn&apos;t be approved from here.
      </CannotAnswer>
    );
  }
  return (
    <PlanQuestion
      item={item}
      incomplete={incomplete}
      stageId={stageId}
      planId={artifact.id}
      plan={plan}
    />
  );
}

function PlanQuestion({
  item,
  incomplete,
  stageId,
  planId,
  plan,
}: Props & { stageId: string; planId: string; plan: StandardV1Plan }) {
  const [message, setMessage] = useState('');
  const [earlier, setEarlier] = useState<string | null>(null);
  const { submitting, failure, send, returnToQueue } = useAnswer();

  const verdicts = latestVerdicts(item.context.review_verdicts ?? []);
  const rejections = verdicts.filter((v) => v.verdict === 'reject').length;
  const files = plan.scope.files.length;
  const text = message.trim();
  const [approve, reject] = DECISION_VERBS.plan_gate;

  const answer = (decision: 'approve' | 'reject') =>
    send(
      async () => {
        // An answer names the step, not the plan, and a revision keeps the step.
        // This narrows the gap; only the server can close it (#6529).
        const { items } = await beforeSending(() => api.listStageArtifacts(stageId));
        if (newestPlan(items)?.id !== planId) {
          throw new OutdatedError(
            'The plan was revised while this page was open. Reload the page to read the new one.',
          );
        }
        return api.submitApproval(stageId, { decision, comment: text || undefined });
      },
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
    <article className="space-y-6">
      <Question title="Approve this plan?" item={item}>
        <p>An agent will do this for &ldquo;{item.title}&rdquo;.</p>
      </Question>

      <Evidence label="The plan">{plan.summary}</Evidence>

      <dl>
        <Fact label="Changes">
          {files === 1 ? '1 file' : `${files} files`}
          {plan.scope.estimated_lines_changed !== undefined &&
            `, about ${plan.scope.estimated_lines_changed} lines`}
        </Fact>
        <Fact label="Risks it names">
          {plan.risks_and_assumptions?.length
            ? plan.risks_and_assumptions.join('\n')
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

      <details>
        <summary className="cursor-pointer underline underline-offset-4">
          Show the steps, files and tests
        </summary>
        <div className="mt-4 space-y-4">
          <ol className="list-decimal space-y-2 pl-6">
            {plan.approach.map((step) => (
              <li key={step.step} className="break-words whitespace-pre-wrap">
                {step.description}
              </li>
            ))}
          </ol>
          <ul aria-label="Planned files" className="space-y-2">
            {plan.scope.files.map((file) => (
              <li key={`${file.operation}:${file.path}`} className="flex flex-wrap gap-x-3">
                <span className="text-muted w-16">
                  {{ create: 'Add', modify: 'Change', delete: 'Delete' }[file.operation]}
                </span>
                <code className="text-code font-mono break-all">{file.path}</code>
              </li>
            ))}
          </ul>
          <dl>
            <Fact label="Tests">{plan.verification.test_strategy}</Fact>
            <Fact label="If it goes wrong">{plan.verification.rollback_plan}</Fact>
          </dl>
        </div>
      </details>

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

      {!earlier && (!failure || failure.canAnswer) && (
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
