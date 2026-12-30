import { useState } from 'react';
import { api } from '@/api/client';
import type { CaptainRequest, CaptainRequestCloseReason } from '@/api/types';
import { DECISION_VERBS } from '@/attention/decision-verbs';
import { Button } from '@/components/ui/button';
import { Details } from '@/components/ui/details';
import { PageTitle } from '@/components/ui/page-title';
import { TextLink } from '@/components/ui/text-link';
import { Answers, FailureNotice, Select, TextInput } from '@/decisions/parts';
import { useAnswer } from '@/decisions/use-answer';
import { campaignPath, workPath } from '@/work/paths';
import { headerValue, neutralizeInline, segmentValue } from './request-text';

const [SEND, DONE, DECLINE, DISMISS] = DECISION_VERBS.captain_request;

const FINAL = {
  captain_request_closed: 'This is no longer open. Someone may have answered it.',
  captain_request_not_found: 'This request is gone.',
};

const DISMISS_REASONS: readonly { value: CaptainRequestCloseReason; label: string }[] = [
  { value: 'moot', label: 'It no longer matters' },
  { value: 'answered_elsewhere', label: 'I answered it somewhere else' },
  { value: 'duplicate', label: 'It repeats another request' },
  { value: 'misaddressed', label: 'It is for someone else' },
];

function Blocked({ kind, reference }: { kind: string; reference: string }) {
  const short = headerValue([...reference].slice(0, 8).join(''));
  if (kind === 'run') return <TextLink to={workPath(reference)}>run {short}</TextLink>;
  if (kind === 'campaign')
    return <TextLink to={campaignPath(reference)}>campaign {short}</TextLink>;
  const prefix =
    kind === 'issue' ? '#' : kind === 'pull_request' ? 'PR #' : headerValue(kind) + ' ';
  return prefix + headerValue(reference);
}

// The open list cannot recover flags. Carry the server's receipt through navigation.
function flags(request: CaptainRequest) {
  const f = request.answer?.flags ?? request.dismissal?.flags;
  const labels = [
    f?.answered_by_raiser && 'by raiser',
    f?.non_session_credential && 'non-session',
    f?.not_sitting_captain && 'not sitting captain',
  ].filter(Boolean);
  return labels.length ? ' · flagged: ' + labels.join(', ') : '';
}

function receipt(message: string, result: CaptainRequest) {
  return message + flags(result) + '.';
}

function outcome(request: CaptainRequest) {
  const { answer, dismissal, withdrawal, retirement, closed_by } = request;
  const close = dismissal ?? withdrawal;
  const parts = ['Outcome: ' + neutralizeInline(request.state)];
  if (answer) {
    if (answer.choice === OTHER) parts.push('other: ' + neutralizeInline(answer.text ?? ''));
    else if (request.kind === 'decision') parts.push('choice ' + neutralizeInline(answer.choice));
    if (answer.reason) parts.push('reason: ' + neutralizeInline(answer.reason));
  } else if (close) {
    parts.push('reason ' + neutralizeInline(close.reason), 'note: ' + neutralizeInline(close.note));
  } else if (retirement) {
    parts.push(
      retirement.superseded_by
        ? 'superseded by ' + neutralizeInline(retirement.superseded_by)
        : 'predicate ' + neutralizeInline(retirement.predicate),
    );
  }
  if (closed_by) parts.push('closed by ' + neutralizeInline(closed_by));
  return parts.join(' · ') + flags(request);
}

function Expanded({ request }: { request: CaptainRequest }) {
  const { retire_when, topic, supersedes, raised_at, detail } = request;
  const lines = [];
  if (retire_when?.length) {
    lines.push(
      'retires when: ' +
        retire_when
          .map((w) => neutralizeInline(w.predicate + ' ' + (w.at || w.ref || '')))
          .join(', '),
    );
  }
  if (topic) lines.push('topic: ' + neutralizeInline(topic));
  if (supersedes) lines.push('supersedes: ' + neutralizeInline(supersedes));
  if (raised_at) lines.push('raised: ' + neutralizeInline(raised_at.replace(/\.\d+Z$/, 'Z')));
  if (detail) {
    for (const line of detail.split('\n'))
      lines.push(line ? 'detail: ' + neutralizeInline(line) : 'detail:');
  }
  return (
    <Details label="Read the details">
      <p className="whitespace-pre-wrap">{lines.join('\n')}</p>
    </Details>
  );
}

export function RequestScreen({ request }: { request: CaptainRequest }) {
  const answer = useAnswer(FINAL);
  const [choice, setChoice] = useState('');
  const decision = request.kind === 'decision';
  const blocks = request.blocks ?? [];
  const name = request.seat_label?.value;
  const open = request.state === 'open';
  const editable = open && (!answer.failure || answer.failure.canAnswer);
  const id = headerValue(request.id);
  // Like OptionKey in render.go, derive the displayed and submitted key by position.
  const options = (request.options ?? []).map((option, i) => {
    const key = String.fromCharCode('A'.charCodeAt(0) + i);
    return {
      key,
      label:
        key + (option.recommended ? ' (recommended)' : '') + ' — ' + segmentValue(option.label),
    };
  });
  const replies = decision
    ? [...options.map((o) => o.key), 'other: <text>']
    : ['done', 'declined: <reason>'];

  return (
    <article className="space-y-6 wrap-anywhere">
      <div className="space-y-3">
        <p className="text-small">
          <strong>
            {decision ? '⚑ DECISION' : '▶ ACTION'} {id}
          </strong>
          {' · '}
          {headerValue(request.repository)}
          {blocks.map((b, i) => (
            <span key={i}>
              {i ? ', ' : ' · blocks '}
              <Blocked kind={b.kind} reference={b.ref} />
            </span>
          ))}
          {' · from '}
          {headerValue(request.raised_by || 'unknown subject')}
          {name && ' (self-declared "' + headerValue(name) + '")'}
          {request.stale && <span className="text-warning"> · stale</span>}
        </p>
        <PageTitle>
          {neutralizeInline((decision ? request.question : request.step) ?? request.reference)}
        </PageTitle>
        {decision && !options.length && <p>no options</p>}
        {decision && !editable && options.length > 0 && (
          <p>{options.map((o) => o.label).join(' · ')}</p>
        )}
        {decision && editable && (
          <fieldset className="min-w-0">
            <legend className="sr-only">Your answer</legend>
            {[...options, { key: OTHER, label: 'Other' }].map((o) => (
              <label key={o.key} className="flex min-h-11 cursor-pointer items-baseline gap-3 py-2">
                <input
                  type="radio"
                  name="choice"
                  value={o.key}
                  checked={choice === o.key}
                  onChange={() => setChoice(o.key)}
                  disabled={answer.submitting}
                  className="accent-ink focus-visible:outline-ink focus-visible:outline-2 focus-visible:outline-offset-3"
                />
                <span className="min-w-0">{o.label}</span>
              </label>
            ))}
          </fieldset>
        )}
        {!decision && request.command && (
          <p>
            raiser-supplied, not checked by Fishhawk:{' '}
            <code className="bg-surface text-code mt-1 block rounded-lg p-3 font-mono whitespace-pre-wrap">
              {neutralizeInline(request.command)}
            </code>
          </p>
        )}
        {editable && (
          <p className="text-small">
            Reply:{' '}
            {replies.map((token, index) => (
              <span key={token}>
                {index > 0 && ' | '}
                <code>
                  {id} {token}
                </code>
              </span>
            ))}{' '}
            — record with <code>fishhawk inbox answer</code> or Needs You
          </p>
        )}
        {!open && <p>{outcome(request)}</p>}
      </div>
      <FailureNotice failure={answer.failure} />
      <Expanded request={request} />
      {!open && (
        <p>
          This isn&apos;t waiting for an answer. <TextLink to="/">See what needs you</TextLink>
        </p>
      )}
      {editable && (
        <>
          <p>A reply approves no work and changes no step.</p>
          {decision ? (
            <Choose request={request} answer={answer} choice={choice} />
          ) : (
            <Finish request={request} answer={answer} />
          )}
          <Details label="This doesn't need an answer">
            <Dismiss request={request} answer={answer} />
          </Details>
        </>
      )}
    </article>
  );
}

interface FormProps {
  request: CaptainRequest;
  answer: ReturnType<typeof useAnswer>;
}

const OTHER = 'other';

// The server refuses more, without saying which field.
const TEXT_LIMIT = 500;
const fits = (text: string) => [...text.trim()].length <= TEXT_LIMIT;
const TOO_LONG = `Shorten your text to ${TEXT_LIMIT} characters.`;

function Choose({ request, answer, choice }: FormProps & { choice: string }) {
  const [own, setOwn] = useState('');
  const [reason, setReason] = useState('');
  const { submitting, send, returnToQueue } = answer;
  const short = fits(reason) && (choice !== OTHER || fits(own));
  const ready = short && choice !== '' && (choice !== OTHER || own.trim() !== '');

  const submit = () =>
    ready &&
    send(
      () =>
        api.answerCaptainRequest(request.repository, request.id, {
          choice,
          ...(choice === OTHER && { text: own.trim() }),
          ...(reason.trim() && { reason: reason.trim() }),
        }),
      (result) => returnToQueue(receipt(`Sent your answer to ${headerValue(request.id)}`, result)),
    );
  return (
    <div className="space-y-4">
      {choice === OTHER && (
        <TextInput
          id="own"
          label="Other answer"
          value={own}
          onChange={setOwn}
          disabled={submitting}
          autoFocus
        />
      )}
      <TextInput
        id="reason"
        label="Reason (optional)"
        value={reason}
        onChange={setReason}
        disabled={submitting}
      />
      <Answers
        submitting={submitting}
        hint={
          !short
            ? TOO_LONG
            : ready
              ? "You can't undo this here."
              : choice === OTHER
                ? 'Write your answer first.'
                : 'Choose an answer first.'
        }
      >
        <Button variant="primary" disabled={submitting || !ready} onClick={submit}>
          {SEND}
        </Button>
      </Answers>
    </div>
  );
}

function Finish({ request, answer }: FormProps) {
  const [reason, setReason] = useState('');
  const { submitting, send, returnToQueue } = answer;
  const text = reason.trim();
  const short = fits(text);
  const submit = (choice: 'done' | 'declined', said: string) =>
    send(
      () =>
        api.answerCaptainRequest(request.repository, request.id, {
          choice,
          ...(text && { reason: text }),
        }),
      (result) => returnToQueue(receipt(`${said} ${headerValue(request.id)}`, result)),
    );
  return (
    <div className="space-y-4">
      <TextInput
        id="reason"
        label="Reason"
        value={reason}
        onChange={setReason}
        disabled={submitting}
      />
      <Answers
        submitting={submitting}
        hint={
          !short
            ? TOO_LONG
            : text
              ? "You can't undo this here."
              : "You can't undo this here. To decline it, say why."
        }
      >
        <Button
          variant="primary"
          disabled={submitting || !short}
          onClick={() => submit('done', 'Marked as done:')}
        >
          {DONE}
        </Button>
        <Button
          variant="secondary"
          disabled={submitting || !text || !short}
          onClick={() => text && submit('declined', 'Declined')}
        >
          {DECLINE}
        </Button>
      </Answers>
    </div>
  );
}

function Dismiss({ request, answer }: FormProps) {
  const [why, setWhy] = useState('');
  const [note, setNote] = useState('');
  const { submitting, send, returnToQueue } = answer;
  const reason = DISMISS_REASONS.find((r) => r.value === why)?.value;
  const text = note.trim();
  const short = fits(text);
  return (
    <>
      <Select
        id="why"
        label="Dismiss"
        value={why}
        onChange={setWhy}
        disabled={submitting}
        options={DISMISS_REASONS}
        placeholder="Choose a reason"
      />
      <TextInput id="note" label="Note" value={note} onChange={setNote} disabled={submitting} />
      <Answers
        submitting={submitting}
        hint={
          !short
            ? TOO_LONG
            : reason && text
              ? "You can't undo this here."
              : 'Choose a reason and write a note.'
        }
      >
        <Button
          variant="secondary"
          disabled={submitting || !reason || !text || !short}
          onClick={() =>
            reason &&
            text &&
            send(
              () =>
                api.dismissCaptainRequest(request.repository, request.id, { reason, note: text }),
              (result) => returnToQueue(receipt(`Dismissed ${headerValue(request.id)}`, result)),
            )
          }
        >
          {DISMISS}
        </Button>
      </Answers>
    </>
  );
}
