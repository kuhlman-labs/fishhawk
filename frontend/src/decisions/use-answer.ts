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

/** What a server refusal means, by error code. */
export type Refusals = Record<string, string>;

function describeFailure(error: unknown, final: Refusals, retryable: Refusals): Failure {
  if (!(error instanceof ApiClientError)) {
    // The request may have reached the server before the connection failed.
    return {
      message:
        "Couldn't confirm that your answer was recorded. Reload the page to see whether this is still waiting.",
      canAnswer: false,
    };
  }
  const code = error.body?.error;
  const filed = error.body?.details?.filed_ref;
  if (typeof filed === 'string' && filed) {
    return {
      message: `An issue was filed (${filed}), but Fishhawk couldn't record it as your request. Use that issue instead of sending this again.`,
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
