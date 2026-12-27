import type { ReactNode } from 'react';

/** One left-aligned column, 720 px at most. Every rebuilt page sits in one. */
export function Page({ children }: { children: ReactNode }) {
  return <div className="text-body text-ink mx-auto max-w-[45rem] space-y-10">{children}</div>;
}

export function SectionTitle({ children }: { children: ReactNode }) {
  return <h2 className="text-section mb-3 font-semibold">{children}</h2>;
}
