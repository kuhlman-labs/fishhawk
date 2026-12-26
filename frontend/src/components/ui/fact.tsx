import type { ReactNode } from 'react';

/** Text here may come from an agent, so it is always rendered as text. */
export function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="border-line grid gap-x-4 border-t py-3 sm:grid-cols-[9rem_1fr]">
      <dt className="text-muted">{label}</dt>
      <dd className="min-w-0 break-words whitespace-pre-wrap">{children}</dd>
    </div>
  );
}
