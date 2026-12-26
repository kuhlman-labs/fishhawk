import type { ReactNode } from 'react';
import { Link } from 'react-router';

const ROW =
  'group grid grid-cols-[1fr_auto] items-baseline gap-x-6 gap-y-1 border-t border-line py-4';

/*
 * A list row: a name, at most one supporting fact, and one time or state. The
 * whole row is the link, so nothing else inside it may be interactive. Without
 * `to` it is plain text, for a page that can't open anything right now.
 */
export function Row({
  to,
  name,
  fact,
  end,
  strong = false,
}: {
  to?: string;
  name: ReactNode;
  fact?: ReactNode;
  end?: ReactNode;
  strong?: boolean;
}) {
  const body = (
    <>
      <span
        className={`${strong ? 'text-decision font-semibold' : ''} min-w-0 break-words underline-offset-4 group-hover:underline group-focus-visible:underline`}
      >
        {name}
      </span>
      <span className="text-small text-muted tabular-nums">{end}</span>
      {fact && <span className="text-small text-muted col-span-2">{fact}</span>}
    </>
  );
  return (
    <li>
      {to ? (
        <Link
          to={to}
          className={`${ROW} focus-visible:outline-ink focus-visible:outline-2 focus-visible:outline-offset-3`}
        >
          {body}
        </Link>
      ) : (
        <div className={ROW}>{body}</div>
      )}
    </li>
  );
}
