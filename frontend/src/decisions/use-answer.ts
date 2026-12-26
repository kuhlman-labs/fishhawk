import { useState } from 'react';
import { useNavigate } from 'react-router';
import { ApiClientError } from '@/api/client';
import type { DecidedState } from './decision-path';

export interface Failure {
  message: string;
  /** False when another answer can't succeed, so the buttons go away. */
  canAnswer: boolean;
  code?: string;
}

/** Thrown before sending, when what the person read is no longer what waits. */
export class OutdatedError extends Error {}

/** Runs a check before sending. When it fails, nothing was sent, so say that. */
export async function beforeSending<T>(check: () => Promise<T>): Promise<T> {
  try {
    return await check();
  } catch (error) {
    throw new NotSentError('', { cause: error });
  }
}

class NotSentError extends Error {}

/** What a server refusal means, by error code. */
export type Refusals = Record<string, string>;

const UNCONFIRMED =
  "Couldn't confirm that your answer was recorded. Reload the page to see whether this is still waiting.";

const UNFILED =
  "Couldn't confirm that the issue was filed. Look for it on GitHub. If it isn't there, reload the page and try again.";

function describeFailure(error: unknown, final: Refusals, retryable: Refusals): Failure {
  if (error instanceof OutdatedError) {
    return { message: `${error.message} Your answer was not sent.`, canAnswer: false };
  }
  if (error instanceof NotSentError) {
    return {
      message:
        "Couldn't check that this is still what waits for you, so your answer was not sent. Try again.",
      canAnswer: true,
    };
  }
  if (!(error instanceof ApiClientError)) {
    // The request may have reached the server before the connection failed.
    return { message: UNCONFIRMED, canAnswer: false };
  }
  const code = error.body?.error;
  const details = error.body?.details;
  const filed = details?.filed_ref ?? details?.filed_issue;
  if (typeof filed === 'string' && filed) {
    return {
      message: `An issue was filed (${filed}), but Fishhawk couldn't record your answer with it. Use that issue instead of sending this again.`,
      canAnswer: false,
      code,
    };
  }
  if (code && Object.hasOwn(final, code)) {
    return { message: `${final[code]} Your answer was not recorded.`, canAnswer: false, code };
  }
  if (code && Object.hasOwn(retryable, code)) {
    return { message: `${retryable[code]} Your answer was not recorded.`, canAnswer: true, code };
  }
  // The same code covers a refusal by GitHub and an answer that got lost on the way.
  if (code === 'work_item_filing_failed') return { message: UNFILED, canAnswer: false, code };
  // An approval is stored before the step moves on, so either of these can follow
  // a recorded answer. These codes mean that nothing was stored.
  const nothingStored = code?.endsWith('_unconfigured');
  const lostRace = code === 'invalid_state_transition';
  if (lostRace || (error.status >= 500 && !nothingStored)) {
    return { message: UNCONFIRMED, canAnswer: false, code };
  }
  return {
    message: `Your answer was not recorded. ${error.body?.message ?? 'The server gave no reason.'}`,
    canAnswer: true,
    code: code ?? String(error.status),
  };
}

/*
 * Sends one answer at a time. `done` runs only after the server confirms the
 * write, so nothing is ever shown as decided because a button was pressed.
 * `final` refusals end the question; `retryable` ones leave the buttons, because
 * another answer or another person's session could still succeed.
 */
export function useAnswer(final: Refusals = {}, retryable: Refusals = {}) {
  const navigate = useNavigate();
  const [submitting, setSubmitting] = useState(false);
  const [failure, setFailure] = useState<Failure | null>(null);

  async function send<T>(
    request: () => Promise<T>,
    done: (result: T) => void,
    refused?: (code: string | undefined) => void,
  ) {
    if (submitting) return;
    setSubmitting(true);
    setFailure(null);
    let result: T;
    try {
      result = await request();
    } catch (error) {
      setFailure(describeFailure(error, final, retryable));
      setSubmitting(false);
      if (error instanceof ApiClientError) refused?.(error.body?.error);
      return;
    }
    setSubmitting(false);
    done(result);
  }

  function returnTo(path: string, decided: string) {
    const state: DecidedState = { decided };
    navigate(path, { state });
  }

  const returnToQueue = (decided: string) => returnTo('/', decided);

  return { submitting, failure, send, returnTo, returnToQueue };
}
