import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem, StageState } from '@/api/types';
import { useAsync } from '@/api/use-async';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import { OutLink, TextLink } from '@/components/ui/text-link';
import { evidencePath } from '@/work/paths';
import { ReviewFacts } from '@/work/review-evidence';
import type { ReviewHistory } from '@/work/review-history';
import { Answers, CannotAnswer, Fact, FailureNotice, Question, TextArea, WorkLink } from './parts';
import { useAnswer } from './use-answer';

export function StageApprovalDecision({
  item,
  history,
}: {
  item: AttentionItem;
  history?: ReviewHistory;
}) {
  if (!item.stage_id || !item.run_id) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which step this is, so no answer can be recorded.
      </CannotAnswer>
    );
  }
  const local = (
    <Loaded item={item} stageId={item.stage_id} runId={item.run_id} history={history} />
  );
  if (item.kind === 'deploy_approval') return local;

  const { answered_on: where, stage_kind: step, pull_request_url: url } = item.context;
  const github = where ? where === 'github' : step !== 'implement';
  const concerns = history?.gate?.open.filter((c) => c.stage_kind === 'implement' && c.note.trim());
  const risk = ['critical', 'high', 'medium', 'low']
    .map((severity) => concerns?.find((c) => c.severity === severity))
    .find(Boolean);
  return (
    <>
      <Question
        title={github ? 'Review this change on GitHub' : 'Approve this change?'}
        item={item}
      >
        <p>The change is for ‘{item.title}’.</p>
      </Question>
      {!github && url && (
        <p>
          <OutLink href={url}>Open it on GitHub</OutLink>
        </p>
      )}
      {history && (
        <ReviewFacts history={history}>
          {risk && <Fact label="Biggest risk">{risk.note}</Fact>}
        </ReviewFacts>
      )}
      {github ? history && <OnGithub url={url} /> : local}
    </>
  );
}

function OnGithub({ url }: { url?: string }) {
  return url ? (
    <p>
      <OutLink href={url}>Open the pull request</OutLink>
    </p>
  ) : (
    <Notice tone="warning">Fishhawk has no pull request on record for this work.</Notice>
  );
}

function Loaded({
  item,
  stageId,
  runId,
  history,
}: {
  item: AttentionItem;
  stageId: string;
  runId: string;
  history?: ReviewHistory;
}) {
  const stage = useAsync(() => api.getStage(stageId), [stageId]);
  const deploy = item.kind === 'deploy_approval';
  if (stage.status === 'loading') {
    return deploy || history ? (
      <p role="status" className="text-muted">
        Loading the {deploy ? 'deploy' : 'change'}…
      </p>
    ) : null;
  }
  const waiting: StageState = deploy ? 'awaiting_deploy_approval' : 'awaiting_approval';
  const state = stage.status === 'ok' ? stage.data?.state : undefined;
  if (state !== waiting) {
    const reason = !state
      ? "This didn't load, so nothing has been decided here. Reload the page to try again."
      : 'This is no longer waiting. Someone may have answered it, or the work may have moved on.';
    return deploy ? (
      <CannotAnswer>{reason}</CannotAnswer>
    ) : (
      <Notice tone="warning">{reason}</Notice>
    );
  }
  const form = <Approval item={item} stageId={stageId} waiting={waiting} />;
  if (!deploy) return history ? form : null;
  return (
    <article className="space-y-6">
      <Question title="Approve this deploy?" item={item}>
        <p>{`The change for "${item.title}" is ready to deploy.`}</p>
      </Question>
      <dl>
        <Fact label="Where it goes">
          Unknown. Fishhawk doesn&apos;t say here which environment or version this deploys.
        </Fact>
        <Fact label="Biggest risk">Unknown. Fishhawk has no risk assessment for this deploy.</Fact>
        <Fact label="Evidence">
          <TextLink to={evidencePath(runId)}>Reviews, files and tests</TextLink>
        </Fact>
        {item.context.pull_request_url && (
          <Fact label="Pull request">
            <OutLink href={item.context.pull_request_url}>Open it on GitHub</OutLink>
          </Fact>
        )}
      </dl>
      {form}
      <WorkLink item={item} />
    </article>
  );
}

function Approval({
  item,
  stageId,
  waiting,
}: {
  item: AttentionItem;
  stageId: string;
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
    <>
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
    </>
  );
}
