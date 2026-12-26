import { useState, type ReactNode } from 'react';
import { api } from '@/api/client';
import type { CaptainRequest, CaptainRequestCloseReason } from '@/api/types';
import { Button } from '@/components/ui/button';
import { Details } from '@/components/ui/details';
import { PageTitle } from '@/components/ui/page-title';
import { TextLink } from '@/components/ui/text-link';
import { Answers, Fact, FailureNotice, Select, TextInput } from '@/decisions/parts';
import { useAnswer } from '@/decisions/use-answer';
import { personName, waitedFor } from '@/lib/words';
import { campaignPath, workPath } from '@/work/paths';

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

/** What waits for this. The server checks run and campaign references, not the others. */
function Blocked({ kind, reference }: { kind: string; reference: string }) {
  if (kind === 'run') return <TextLink to={workPath(reference)}>A piece of work</TextLink>;
  if (kind === 'campaign') return <TextLink to={campaignPath(reference)}>A campaign</TextLink>;
  const names: Record<string, string> = {
    issue: 'Issue',
    pull_request: 'Pull request',
    request: 'Request',
  };
  const number = kind === 'request' ? reference : `#${reference.replace(/^#/, '')}`;
  return `${names[kind] ?? kind} ${number}`;
}

export function RequestScreen({ request }: { request: CaptainRequest }) {
  const answer = useAnswer(FINAL);
  const decision = request.kind === 'decision';
  const waited = waitedFor(request.raised_at);
  const blocks = request.blocks ?? [];
  const name = request.seat_label?.value;
  const open = !answer.failure || answer.failure.canAnswer;

  return (
    <article className="space-y-6">
      <div className="space-y-3">
        <PageTitle>{(decision ? request.question : request.step) ?? request.reference}</PageTitle>
        <p>
          {personName(request.raised_by)} asks the captain{name && `, and calls itself "${name}"`}.
        </p>
        <p className="text-small text-muted">
          {request.reference}
          {waited && `, waiting ${waited}`}
        </p>
      </div>

      {(request.command || blocks.length > 0) && (
        <dl>
          {request.command && (
            <Fact label="Command">
              <code className="text-code font-mono break-all">{request.command}</code>
              <span className="text-small text-muted mt-1 block">
                The asker wrote this. Fishhawk never runs it.
              </span>
            </Fact>
          )}
          {blocks.length > 0 && (
            <Fact label="Holds up">
              {blocks.map((b) => (
                <span key={`${b.kind} ${b.ref}`} className="block">
                  <Blocked kind={b.kind} reference={b.ref} />
                </span>
              ))}
            </Fact>
          )}
        </dl>
      )}
      {request.detail && (
        <Details label="Read the details">
          <p className="break-words whitespace-pre-wrap">{request.detail}</p>
        </Details>
      )}

      <FailureNotice failure={answer.failure} />
      {open &&
        (decision ? (
          <Choose request={request} answer={answer} />
        ) : (
          <Finish request={request} answer={answer} />
        ))}
      {open && (
        <Details label="This doesn't need an answer">
          <Dismiss request={request} answer={answer} />
        </Details>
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

function Choose({ request, answer }: FormProps) {
  const [choice, setChoice] = useState('');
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
      () => returnToQueue(`Sent your answer to ${request.id}.`),
    );
  const option = (value: string, label: ReactNode, note?: string) => (
    <label key={value} className="flex min-h-11 cursor-pointer items-baseline gap-3 py-2">
      <input
        type="radio"
        name="choice"
        value={value}
        checked={choice === value}
        onChange={() => setChoice(value)}
        disabled={submitting}
        className="accent-ink"
      />
      <span className="min-w-0 break-words">
        {label}
        {note && <span className="text-small text-muted block">{note}</span>}
      </span>
    </label>
  );

  return (
    <div className="space-y-4">
      <fieldset>
        <legend className="mb-2">Your answer</legend>
        {(request.options ?? []).map((o) =>
          option(o.key, o.label, o.recommended ? 'The asker recommends this' : undefined),
        )}
        {option(OTHER, 'Something else')}
      </fieldset>
      {choice === OTHER && (
        <TextInput
          id="own"
          label="What instead?"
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
              ? "This tells the asker what to do. It doesn't approve any work, and you can't undo it."
              : choice === OTHER
                ? 'Write your answer first.'
                : 'Choose an answer first.'
        }
      >
        <Button variant="primary" disabled={submitting || !ready} onClick={submit}>
          Send answer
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
      () => returnToQueue(`${said} ${request.id}.`),
    );
  return (
    <div className="space-y-4">
      <TextInput
        id="reason"
        label="Note for the asker"
        value={reason}
        onChange={setReason}
        disabled={submitting}
      />
      <Answers
        submitting={submitting}
        hint={!short ? TOO_LONG : text ? "You can't undo this here." : 'To decline it, say why.'}
      >
        <Button
          variant="primary"
          disabled={submitting || !short}
          onClick={() => submit('done', 'Marked as done:')}
        >
          I did this
        </Button>
        <Button
          variant="secondary"
          disabled={submitting || !text || !short}
          onClick={() => text && submit('declined', 'Declined')}
        >
          Decline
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
        label="Why not?"
        value={why}
        onChange={setWhy}
        disabled={submitting}
        options={DISMISS_REASONS}
        placeholder="Choose a reason"
      />
      <TextInput
        id="note"
        label="Note for the record"
        value={note}
        onChange={setNote}
        disabled={submitting}
      />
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
              () => returnToQueue(`Dismissed ${request.id}.`),
            )
          }
        >
          Dismiss
        </Button>
      </Answers>
    </>
  );
}
