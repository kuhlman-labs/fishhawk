import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem, StageState } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { OutLink, TextLink } from '@/components/ui/text-link';
import { evidencePath } from '@/work/paths';
import { Answers, CannotAnswer, Fact, FailureNotice, Question, TextArea, WorkLink } from './parts';
import { useAnswer } from './use-answer';

/** A finished change or a deploy that waits for approval. */
export function StageApprovalDecision({ item }: { item: AttentionItem }) {
  if (!item.stage_id || !item.run_id) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which step this is, so no answer can be recorded.
      </CannotAnswer>
    );
  }
  // GitHub holds the approval of a pull request, so there is no answer to record here.
  const { answered_on: where, stage_kind: step } = item.context;
  if (item.kind === 'review_gate' && (where ? where === 'github' : step !== 'implement')) {
    return <OnGithub item={item} runId={item.run_id} />;
  }
  return <Loaded item={item} stageId={item.stage_id} runId={item.run_id} />;
}

function OnGithub({ item, runId }: { item: AttentionItem; runId: string }) {
  const url = item.context.pull_request_url;
  return (
    <article className="space-y-6">
      <Question title="Review this change on GitHub" item={item}>
        <p>
          &ldquo;{item.title}&rdquo; is finished, and no concern is open. It is approved and merged
          on GitHub, not here.
        </p>
      </Question>
      {url ? (
        <p>
          <OutLink href={url}>Open the pull request</OutLink>
        </p>
      ) : (
        <Notice tone="warning">Fishhawk has no pull request on record for this work.</Notice>
      )}
      <p>
        <TextLink to={evidencePath(runId)}>See the evidence first</TextLink>
      </p>
    </article>
  );
}

function Loaded({ item, stageId, runId }: { item: AttentionItem; stageId: string; runId: string }) {
  const stage = useAsync(() => api.getStage(stageId), [stageId]);
  const deploy = item.kind === 'deploy_approval';
  if (stage.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        Loading the {deploy ? 'deploy' : 'change'}…
      </p>
    );
  }
  if (stage.status === 'error') {
    return (
      <CannotAnswer>
        This didn&apos;t load, so nothing has been decided here. Reload the page to try again.
      </CannotAnswer>
    );
  }
  const waiting: StageState = deploy ? 'awaiting_deploy_approval' : 'awaiting_approval';
  if (stage.data.state !== waiting) {
    return (
      <CannotAnswer>
        This is no longer waiting. Someone may have answered it, or the work may have moved on.
      </CannotAnswer>
    );
  }
  return <Approval item={item} stageId={stageId} runId={runId} waiting={waiting} />;
}

function Approval({
  item,
  stageId,
  runId,
  waiting,
}: {
  item: AttentionItem;
  stageId: string;
  runId: string;
  waiting: StageState;
}) {
  const [message, setMessage] = useState('');
  const [earlier, setEarlier] = useState<string | null>(null);
  const { submitting, failure, send, returnToQueue } = useAnswer();
  const deploy = item.kind === 'deploy_approval';
  // The server refuses to approve a review step without saying what was checked.
  const mustSay = item.context.stage_kind === 'review';
  const what = deploy ? 'deploy' : 'change';
  const text = message.trim();
  const [approve, reject] = DECISION_VERBS[item.kind];

  const answer = (decision: 'approve' | 'reject') =>
    send(
      () => api.submitApproval(stageId, { decision, comment: text || undefined }),
      (result) => {
        // The server kept the earlier answer and dropped this one.
        if (result.duplicate_submission) {
          setEarlier(result.prior_decision === 'reject' ? 'rejected' : 'approved');
        } else if (decision === 'reject') {
          returnToQueue(`Rejected the ${what} for "${item.title}".`);
        } else if (result.state === waiting) {
          returnToQueue(`Recorded your approval for "${item.title}". It still needs more.`);
        } else {
          returnToQueue(`Approved the ${what} for "${item.title}".`);
        }
      },
    );

  return (
    <article className="space-y-6">
      <Question title={deploy ? 'Approve this deploy?' : 'Approve this change?'} item={item}>
        <p>
          {deploy
            ? `The change for "${item.title}" is ready to deploy.`
            : `The change for "${item.title}" is finished, and no concern is open.`}
        </p>
      </Question>
      <dl>
        {deploy && (
          <Fact label="Where it goes">
            Unknown. Fishhawk doesn&apos;t say here which environment or version this deploys.
          </Fact>
        )}
        <Fact label="Biggest risk">Unknown. Fishhawk has no risk assessment for this {what}.</Fact>
        <Fact label="Evidence">
          <TextLink to={evidencePath(runId)}>Reviews, files and tests</TextLink>
        </Fact>
        {item.context.pull_request_url && (
          <Fact label="Pull request">
            <OutLink href={item.context.pull_request_url}>Open it on GitHub</OutLink>
          </Fact>
        )}
      </dl>

      {earlier && (
        <Notice>
          You already {earlier} this {what}. That answer stands, and this one was not recorded.
        </Notice>
      )}
      <FailureNotice failure={failure} />
      {!earlier && (!failure || failure.canAnswer) && (
        <div className="space-y-4">
          <TextArea
            id="message"
            label={mustSay ? 'What did you check?' : 'Comment'}
            help={`This is kept in the record. To reject the ${what}, say why.`}
            value={message}
            onChange={setMessage}
            disabled={submitting}
          />
          <Answers
            submitting={submitting}
            hint={
              text
                ? "You can't undo this here."
                : mustSay
                  ? 'Say what you checked first.'
                  : 'To reject it, say why.'
            }
          >
            <Button
              variant="primary"
              data-decision-verb={approve}
              disabled={submitting || (mustSay && !text)}
              onClick={() => (text || !mustSay) && answer('approve')}
            >
              {approve} {what}
            </Button>
            <Button
              variant="secondary"
              data-decision-verb={reject}
              disabled={submitting || !text}
              onClick={() => text && answer('reject')}
            >
              {reject} {what}
            </Button>
          </Answers>
        </div>
      )}
      <WorkLink item={item} />
    </article>
  );
}
