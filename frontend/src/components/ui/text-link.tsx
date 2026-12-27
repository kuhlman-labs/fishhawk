import type { ReactNode } from 'react';
import { Link, type To } from 'react-router';
import { safeExternalHref } from '@/run-narrative/narrative';

const STYLE =
  'underline underline-offset-4 focus-visible:outline-2 focus-visible:outline-offset-3 focus-visible:outline-ink';

export function TextLink({ to, children }: { to: To; children: ReactNode }) {
  return (
    <Link to={to} className={STYLE}>
      {children}
    </Link>
  );
}

/** A link out. An address that isn't http or https is shown as text, never as a link. */
export function OutLink({ href, children }: { href: string; children: ReactNode }) {
  const safe = safeExternalHref(href);
  if (!safe) {
    return (
      <span className="break-all">
        {children} ({href})
      </span>
    );
  }
  return (
    <a href={safe} target="_blank" rel="noopener noreferrer" className={STYLE}>
      {children}
    </a>
  );
}
