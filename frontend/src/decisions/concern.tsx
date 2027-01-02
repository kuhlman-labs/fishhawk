import { useState } from 'react';
import { api } from '@/api/client';
import type { AttentionItem, AttentionWaiveProposal, ConcernJudgement } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Details } from '@/components/ui/details';
import { Notice } from '@/components/ui/notice';
import { ReviewFacts } from '@/work/review-evidence';
import { resultsOf, versionText, type ReviewHistory } from '@/work/review-history';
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

// Only nested verdicts have a validated round and stage. A concern's round
// counts fix-ups, and its parked step need not be the one that ran the review.
function verdictAt(history: ReviewHistory | undefined, sequence?: number) {
  if (!history || !sequence) return;
  const matches = resultsOf(history).filter(({ verdict }) => verdict.sequence === sequence);
  if (matches.length === 1 && !history.unmatched.some((v) => v.sequence === sequence))
    return matches[0];
}

export function ConcernDecision({
  item,
  history,
}: {
  item: AttentionItem;
  history?: ReviewHistory;
}) {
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
  const concern = history?.gate?.open.find((c) => c.id === item.concern_id);
  const category = (ctx.category || concern?.category)?.replaceAll('_', ' ');
  const evidence = ctx.new_evidence || concern?.new_evidence;
  const plan = (concern?.stage_kind ?? ctx.stage_kind) === 'plan';
  const origin = fromCheck
    ? 'There is no review to link to this automatic check.'
    : plan
      ? 'A plan review raised this concern. It did not review the change.'
      : (verdictAt(history, concern?.origin_review_sequence) ??
        'The review that raised this concern is unknown.');

  // Attention and the gate can straddle a new verdict. Even identical prose
  // from attention cannot identify the version a confirmation refers to.
  const confirmation =
    disputed &&
    concern?.resolutions
      ?.filter((r) => r.resolution === 'confirmed')
      .sort((a, b) => b.sequence - a.sequence)[0];
  const note = confirmation && confirmation.note?.trim();
  const review =
    confirmation && note && !plan && !fromCheck
      ? verdictAt(history, confirmation.sequence)
      : undefined;
  const version = review && versionText(review);
  const facts = disputed ? (
    <>
      <Fact label="Says it's fixed">
        <p>
          {note || ctx.confirmation_note?.trim() || 'A later review did, without explaining why.'}
        </p>
        {history && (
          <p>
            {version && version !== 'unknown' ? `Version: ${version}.` : 'The version is unknown.'}
          </p>
        )}
      </Fact>
      <Fact label="Says it isn't">
        {ctx.dispute_reasons?.length ? ctx.dispute_reasons.join('\n') : 'No reason recorded.'}
      </Fact>
    </>
  ) : (
    <>
      {category && <Fact label="About">{category}</Fact>}
      {evidence && <Fact label="New evidence">{evidence}</Fact>}
    </>
  );

  return (
    <>
      <Question
        title={disputed ? `Reviewers disagree. Waive ${subject}?` : `Waive ${subject}?`}
        item={item}
      >
        <p>
          {fromCheck ? 'An automatic check' : 'A reviewer'} raised it about ‘{item.title}’.
        </p>
      </Question>

      <Evidence label="The concern">
        {disputed && category && <p>{category}</p>}
        <p>{ctx.note || concern?.note || 'No explanation was recorded.'}</p>
        {disputed && evidence && <p>New evidence: {evidence}</p>}
        {concern?.severity_clamped_from && (
          <p>
            {`Fishhawk lowered the severity from ${concern.severity_clamped_from} to ${concern.severity}.`}
          </p>
        )}
        {concern?.quote_unverified && <p>Fishhawk could not verify the quoted passage.</p>}
        {concern?.has_suggested_patch === true && (
          <Details label="Concern details">
            <p>The reviewer suggested a patch.</p>
          </Details>
        )}
      </Evidence>

      {history ? (
        <ReviewFacts history={history} origin={origin}>
          {facts}
        </ReviewFacts>
      ) : (
        <dl>{facts}</dl>
      )}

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
          pending={!history}
          onRejected={() => setProposalRejected(true)}
        />
      )}
      {history &&
        (proposal ? (
          <Details label="Answer without the suggestion">
            <OwnAnswer item={item} concernId={item.concern_id} />
          </Details>
        ) : (
          <OwnAnswer item={item} concernId={item.concern_id} />
        ))}
    </>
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
              data-decision-verb={waive}
              disabled={submitting || !ready}
              onClick={submitWaive}
            >
              {waive} concern
            </Button>
            <Button
              variant="secondary"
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
  pending,
  onRejected,
}: {
  concernId: string;
  proposal: AttentionWaiveProposal;
  title: string;
  pending: boolean;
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
      <div className="space-y-2 whitespace-pre-wrap">
        <p>Its judgement: {judgementLabel(proposal.judgement)}</p>
        {proposal.tradeoff_cost && <p>Cost: {proposal.tradeoff_cost}</p>}
        <p>Its reason: {proposal.reason}</p>
        <p>Its evidence: {proposal.evidence}</p>
      </div>
      <Details label="Who suggested this and which check it covers">
        <p>
          Suggested by <code className="text-code font-mono break-all">{proposal.proposed_by}</code>
        </p>
        <p>
          Applies to{' '}
          <code className="text-code font-mono break-all">
            {proposal.check_key} at {proposal.head_sha.slice(0, 12)}
          </code>
        </p>
      </Details>
      <FailureNotice failure={failure} />
      {!pending && (!failure || failure.canAnswer) && (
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
