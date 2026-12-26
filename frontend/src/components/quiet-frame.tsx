import type { ReactNode } from 'react';
import { Link } from 'react-router';

/** A frame with only the name, so the question is the only thing on the screen. */
export function QuietFrame({ children }: { children: ReactNode }) {
  return (
    <div className="bg-page text-body text-ink min-h-full font-sans">
      <header className="px-4 sm:px-10">
        <Link
          to="/"
          className="focus-visible:outline-ink inline-flex min-h-16 items-center font-semibold focus-visible:outline-2"
        >
          fishhawk
        </Link>
      </header>
      <main className="mx-auto max-w-[45rem] px-4 pt-4 pb-16 sm:pt-12">{children}</main>
    </div>
  );
}
