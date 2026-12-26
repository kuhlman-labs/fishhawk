import { useState } from 'react';
import { ApiClientError } from '@/api/client';

/*
 * Shared submit state and fields for the campaign bridge panels. The decision
 * screens use src/decisions/ instead. `onResolved` is called only after the
 * server confirms the write.
 */

type SubmitPhase = { kind: 'idle' } | { kind: 'submitting' } | { kind: 'errored'; message: string };

// formatDecisionError renders a thrown error the same way approval-panel.tsx's
// formatApprovalError does: `{status} · {body.error}` for an ApiClientError.
function formatDecisionError(err: unknown): string {
  if (err instanceof ApiClientError) {
    return `${err.status} · ${err.body?.error ?? err.message}`;
  }
  if (err instanceof Error) {
    return err.message;
  }
  return 'unknown error';
}

export interface DecisionSubmit {
  submitting: boolean;
  error: string | null;
  submit: (run: () => Promise<unknown>) => Promise<void>;
}

// The shared submit hook is deliberately co-located with the form primitives
// it drives (E40.2); Fast Refresh's one-export rule does not apply to a hook.
// eslint-disable-next-line react-refresh/only-export-components
export function useDecisionSubmit(onResolved: () => void): DecisionSubmit {
  const [phase, setPhase] = useState<SubmitPhase>({ kind: 'idle' });

  async function submit(run: () => Promise<unknown>) {
    setPhase({ kind: 'submitting' });
    try {
      await run();
      // Remove-only-on-success: onResolved fires on the resolution path ONLY,
      // never in a catch or finally, so a non-2xx leaves the item in the list.
      onResolved();
      setPhase({ kind: 'idle' });
    } catch (err) {
      setPhase({ kind: 'errored', message: formatDecisionError(err) });
    }
  }

  return {
    submitting: phase.kind === 'submitting',
    error: phase.kind === 'errored' ? phase.message : null,
    submit,
  };
}

export function ReasonField({
  label,
  value,
  onChange,
  disabled,
}: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  disabled?: boolean;
}) {
  return (
    <label className="block">
      <span className="text-xs tracking-wide text-neutral-500 uppercase">{label}</span>
      <textarea
        value={value}
        onChange={(e) => onChange(e.target.value)}
        disabled={disabled}
        rows={2}
        className="mt-1 w-full rounded-md border border-neutral-300 bg-white px-2 py-1 font-mono text-xs disabled:opacity-50 dark:border-neutral-700 dark:bg-neutral-950"
        aria-label={label}
      />
    </label>
  );
}

export function TextField({
  label,
  value,
  onChange,
  disabled,
}: {
  label: string;
  value: string;
  onChange: (v: string) => void;
  disabled?: boolean;
}) {
  return (
    <label className="block">
      <span className="text-xs tracking-wide text-neutral-500 uppercase">{label}</span>
      <input
        type="text"
        value={value}
        onChange={(e) => onChange(e.target.value)}
        disabled={disabled}
        className="mt-1 w-full rounded-md border border-neutral-300 bg-white px-2 py-1 font-mono text-xs disabled:opacity-50 dark:border-neutral-700 dark:bg-neutral-950"
        aria-label={label}
      />
    </label>
  );
}

export function DecisionError({ message }: { message: string }) {
  return (
    <p role="alert" className="font-mono text-xs text-rose-700 dark:text-rose-300">
      {message}
    </p>
  );
}
