import type { ReactNode } from 'react';

/** `warning` and `failed` interrupt a screen reader; a confirmation waits its turn. */
export function Notice({
  tone = 'plain',
  children,
}: {
  tone?: 'plain' | 'warning' | 'failed';
  children: ReactNode;
}) {
  return (
    <div
      role={tone === 'plain' ? 'status' : 'alert'}
      className="bg-surface text-body text-ink flex gap-3 rounded-lg px-4 py-3"
    >
      {tone === 'warning' && (
        <span aria-hidden className="text-warning font-semibold">
          !
        </span>
      )}
      {tone === 'failed' && (
        <span aria-hidden className="text-failed font-semibold">
          ✕
        </span>
      )}
      <div>{children}</div>
    </div>
  );
}
