import { Link, Outlet } from 'react-router';

/** A quiet frame, so the question is the only thing on the screen. */
export function DecisionShell() {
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
      <main className="mx-auto max-w-[45rem] px-4 pt-4 pb-16 sm:pt-12">
        <Outlet />
      </main>
    </div>
  );
}
