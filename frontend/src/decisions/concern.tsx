import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem, AttentionWaiveProposal, ConcernJudgement } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Notice } from '@/components/ui/notice';
import {
  Answers,
  CannotAnswer,
  Evidence,
  Fact,
  FailureNotice,
  Question,
  Select,
  TextArea,
  TextInput,
  WorkLink,
} from './parts';
import { useAnswer } from './use-answer';

/*
 * The server's closed set of human judgements (ADR-117 D1), in its order.
 * `unlabelled` means nobody has judged the concern, so it is never offered.
 */
const JUDGEMENTS: readonly { value: ConcernJudgement; label: string }[] = [
  { value: 'defect', label: 'A real problem in this change' },
  { value: 'defect_pre_existing', label: 'A real problem, but older than this change' },
  { value: 'no_defect', label: 'Not a problem' },
  { value: 'tradeoff', label: 'A real cost that we accept' },
  { value: 'preference', label: 'A matter of taste' },
  { value: 'stale', label: 'No longer applies to the current code' },
  { value: 'insufficient_evidence', label: "Can't be judged from what was given" },
];

function judgementLabel(value: string): string {
  return JUDGEMENTS.find((j) => j.value === value)?.label ?? value;
}

export function ConcernDecision({ item }: { item: AttentionItem }) {
  const [proposalRejected, setProposalRejected] = useState(false);
  if (!item.concern_id) {
    return (
      <CannotAnswer>
        Fishhawk didn&apos;t say which concern this is, so no answer can be recorded.
      </CannotAnswer>
    );
  }
  const { context: ctx } = item;
  const fromCheck = ctx.provenance === 'server_check';
  const disputed = item.kind === 'split_verdict';
  const subject = ctx.severity ? `this ${ctx.severity}-severity concern` : 'this concern';
  const proposal = proposalRejected ? undefined : ctx.waive_proposal;

  return (
    <article className="space-y-6">
      <Question
        title={disputed ? `Reviewers disagree. Waive ${subject}?` : `Waive ${subject}?`}
        item={item}
      >
        <p>
          {fromCheck ? 'An automatic check' : 'A reviewer'} raised it about &ldquo;{item.title}
          &rdquo;.
        </p>
      </Question>

      <Evidence label="The concern">{ctx.note || 'No explanation was recorded.'}</Evidence>

      <dl>
        {ctx.category && <Fact label="About">{ctx.category.replaceAll('_', ' ')}</Fact>}
        {ctx.new_evidence && <Fact label="New evidence">{ctx.new_evidence}</Fact>}
        {disputed && (
          <Fact label="Says it's fixed">
            {ctx.confirmation_note || 'A later review did, without explaining why.'}
          </Fact>
        )}
        {disputed && (
          <Fact label="Says it isn't">
            {ctx.dispute_reasons?.length ? ctx.dispute_reasons.join('\n') : 'No reason recorded.'}
          </Fact>
        )}
        <Fact label="Not checked">
          Unknown. Fishhawk doesn&apos;t record what reviews left out.
        </Fact>
      </dl>

      {fromCheck && (
        <Notice>
          Only a person signed in here can waive or defer this concern. Agents and API tokens
          can&apos;t.
        </Notice>
      )}
      {proposalRejected && (
        <Notice>Rejected the agent&apos;s suggestion. The concern is still open.</Notice>
      )}
      {proposal && (
        <ProposedWaive
          concernId={item.concern_id}
          proposal={proposal}
          title={item.title}
          onRejected={() => setProposalRejected(true)}
        />
      )}
      {proposal ? (
        <details>
          <summary className="cursor-pointer underline underline-offset-4">
            Answer without the suggestion
          </summary>
          <div className="mt-4">
            <OwnAnswer item={item} concernId={item.concern_id} />
          </div>
        </details>
      ) : (
        <OwnAnswer item={item} concernId={item.concern_id} />
      )}
      <WorkLink item={item} />
    </article>
  );
}

function OwnAnswer({ item, concernId }: { item: AttentionItem; concernId: string }) {
  const [judgement, setJudgement] = useState<ConcernJudgement | ''>('');
  const [cost, setCost] = useState('');
  const [checked, setChecked] = useState('');
  const [deferring, setDeferring] = useState(false);
  const [epic, setEpic] = useState('');
  const { submitting, failure, send, returnToQueue } = useAnswer();

  const isTradeoff = judgement === 'tradeoff';
  const ready = judgement !== '' && !!checked.trim() && (!isTradeoff || !!cost.trim());
  const [waive, defer] =
    item.kind === 'split_verdict' ? DECISION_VERBS.split_verdict : DECISION_VERBS.paged_concern;

  // The cost goes only with a trade-off: the server refuses a leftover one.
  const judged = () => ({
    judgement: judgement as ConcernJudgement,
    tradeoff_cost: isTradeoff ? cost.trim() : undefined,
  });

  function submitWaive() {
    if (!ready) return;
    void send(
      () => api.waiveConcern(concernId, { reason: checked.trim(), ...judged() }),
      () => returnToQueue(`Waived the concern about "${item.title}".`),
    );
  }

  function submitDefer() {
    if (!ready) return;
    if (!deferring) {
      setDeferring(true);
      return;
    }
    if (!epic.trim()) return;
    void send(
      () =>
        api.deferConcern(concernId, {
          ...judged(),
          parent_epic: epic.trim(),
          note: checked.trim(),
        }),
      () => returnToQueue(`Deferred the concern about "${item.title}" to a follow-up issue.`),
    );
  }

  let hint = "You can't undo this here.";
  if (!ready) hint = 'Choose a judgement and say what you checked first.';
  else if (deferring) {
    hint = epic.trim()
      ? 'Deferring files a GitHub issue that includes what you checked.'
      : 'To defer, say which epic the follow-up belongs to.';
  }

  return (
    <section aria-label="Your answer" className="space-y-4">
      <FailureNotice failure={failure} />
      {(!failure || failure.canAnswer) && (
        <>
          <Select
            id="judgement"
            label="What is it?"
            placeholder="Choose a judgement"
            options={JUDGEMENTS}
            value={judgement}
            onChange={(value) =>
              setJudgement(JUDGEMENTS.find((j) => j.value === value)?.value ?? '')
            }
            disabled={submitting}
          />
          {isTradeoff && (
            <TextInput
              id="cost"
              label="What does it cost?"
              value={cost}
              onChange={setCost}
              disabled={submitting}
            />
          )}
          <TextArea
            id="checked"
            label="What did you check?"
            value={checked}
            onChange={setChecked}
            disabled={submitting}
          />
          {deferring && (
            <TextInput
              id="epic"
              label="Which epic should the follow-up go under? For example, #1196"
              value={epic}
              onChange={setEpic}
              disabled={submitting}
              autoFocus
            />
          )}
          <Answers submitting={submitting} hint={hint}>
            <Button
              variant="primary"
              size="touch"
              data-decision-verb={waive}
              disabled={submitting || !ready}
              onClick={submitWaive}
            >
              {waive} concern
            </Button>
            <Button
              variant="secondary"
              size="touch"
              data-decision-verb={defer}
              disabled={submitting || !ready || (deferring && !epic.trim())}
              onClick={submitDefer}
            >
              {defer} to a follow-up
            </Button>
          </Answers>
        </>
      )}
    </section>
  );
}

const PROPOSAL_FINAL = {
  waive_proposal_stale:
    'The code changed after the agent made this suggestion, so it no longer applies.',
};

/*
 * An agent's pending suggestion to waive an automatic check's concern (ADR-143
 * A1). It has cleared nothing. Everything the agent wrote is shown as text,
 * and none of it is ever sent as the person's reason.
 */
function ProposedWaive({
  concernId,
  proposal,
  title,
  onRejected,
}: {
  concernId: string;
  proposal: AttentionWaiveProposal;
  title: string;
  onRejected: () => void;
}) {
  const [checked, setChecked] = useState('');
  const { submitting, failure, send, returnToQueue } = useAnswer(PROPOSAL_FINAL);
  const ready = !!checked.trim();
  const body = () => ({ proposal_sequence: proposal.proposal_sequence, reason: checked.trim() });

  return (
    <section aria-label="Suggested waive" className="space-y-4">
      <div>
        <h2 className="text-section font-semibold">An agent suggests waiving it</h2>
        <p className="text-muted">The agent wrote this. Check it before you accept it.</p>
      </div>
      <dl>
        <Fact label="Its judgement">{judgementLabel(proposal.judgement)}</Fact>
        {proposal.tradeoff_cost && <Fact label="Cost">{proposal.tradeoff_cost}</Fact>}
        <Fact label="Its reason">{proposal.reason}</Fact>
        <Fact label="Its evidence">{proposal.evidence}</Fact>
        <Fact label="Applies to">
          <code className="text-code font-mono break-all">
            {proposal.check_key} at {proposal.head_sha.slice(0, 12)}
          </code>
        </Fact>
        <Fact label="Suggested by">
          <code className="text-code font-mono break-all">{proposal.proposed_by}</code>
        </Fact>
      </dl>
      <FailureNotice failure={failure} />
      {(!failure || failure.canAnswer) && (
        <>
          <TextArea
            id="proposal-checked"
            label="What did you check about the suggestion?"
            value={checked}
            onChange={setChecked}
            disabled={submitting}
          />
          <Answers
            submitting={submitting}
            hint={ready ? 'Rejecting leaves the concern open.' : 'Say what you checked first.'}
          >
            <Button
              variant="primary"
              size="touch"
              disabled={submitting || !ready}
              onClick={() =>
                ready &&
                send(
                  () => api.confirmWaiveProposal(concernId, body()),
                  () => returnToQueue(`Waived the concern about "${title}".`),
                )
              }
            >
              Accept suggestion
            </Button>
            <Button
              variant="secondary"
              size="touch"
              disabled={submitting || !ready}
              onClick={() =>
                ready && send(() => api.rejectWaiveProposal(concernId, body()), onRejected)
              }
            >
              Reject suggestion
            </Button>
          </Answers>
        </>
      )}
    </section>
  );
}
