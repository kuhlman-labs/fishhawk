import type { ReactNode } from 'react';
import { Link } from 'react-router';

export function BackLink({ to, children }: { to: string; children: ReactNode }) {
  return (
    <Link
      to={to}
      className="text-muted focus-visible:outline-ink inline-flex min-h-11 items-center underline underline-offset-4 focus-visible:outline-2"
    >
      {children}
    </Link>
  );
}
