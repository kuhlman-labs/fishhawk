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

/** Server refusals that end the question, by error code. */
export type FinalRefusals = Record<string, string>;

function describeFailure(error: unknown, final: FinalRefusals): Failure {
  if (!(error instanceof ApiClientError)) {
    // The request may have reached the server before the connection failed.
    return {
      message:
        "Couldn't confirm that your answer was recorded. Reload the page to see whether this is still waiting.",
      canAnswer: false,
    };
  }
  const code = error.body?.error;
  if (code && Object.hasOwn(final, code)) {
    return { message: `${final[code]} Your answer was not recorded.`, canAnswer: false, code };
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
 */
export function useAnswer(final: FinalRefusals = {}) {
  const navigate = useNavigate();
  const [submitting, setSubmitting] = useState(false);
  const [failure, setFailure] = useState<Failure | null>(null);

  async function send<T>(request: () => Promise<T>, done: (result: T) => void) {
    if (submitting) return;
    setSubmitting(true);
    setFailure(null);
    let result: T;
    try {
      result = await request();
    } catch (error) {
      setFailure(describeFailure(error, final));
      setSubmitting(false);
      return;
    }
    setSubmitting(false);
    done(result);
  }

  function returnToQueue(decided: string) {
    const state: DecidedState = { decided };
    navigate('/', { state });
  }

  return { submitting, failure, send, returnToQueue };
}
