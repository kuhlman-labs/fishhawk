import { Link, NavLink, Outlet } from 'react-router';
import { useAuth } from '@/auth/use-auth';
import { ThemePicker } from '@/components/theme-picker';
import { STILL_SIGNED_IN, useSignOut } from '@/auth/use-sign-out';
import { Button } from '@/components/ui/button';

const FOCUS =
  'focus-visible:outline-2 focus-visible:outline-offset-3 focus-visible:outline-ink rounded-sm';

const NAV = [
  { to: '/', label: 'Now', end: true },
  { to: '/record', label: 'Record', end: false },
  { to: '/repos', label: 'Repositories', end: false },
];

export function Root() {
  const { user } = useAuth();

  const { leave, failed } = useSignOut();

  return (
    <div className="bg-page text-body text-ink min-h-full font-sans">
      <a
        href="#content"
        className="focus:bg-page sr-only focus:not-sr-only focus:absolute focus:top-2 focus:left-2 focus:p-3"
      >
        Skip to content
      </a>
      <header className="flex flex-wrap items-center gap-x-6 px-4 sm:px-10">
        <Link to="/" className={`${FOCUS} inline-flex min-h-16 items-center font-semibold`}>
          fishhawk
        </Link>
        <nav aria-label="Main" className="order-last flex gap-x-6 sm:order-none">
          {NAV.map(({ to, label, end }) => (
            <NavLink
              key={to}
              to={to}
              end={end}
              className={({ isActive }) =>
                `${FOCUS} inline-flex min-h-11 items-center underline-offset-8 ${
                  isActive ? 'font-medium underline' : 'text-muted hover:text-ink'
                }`
              }
            >
              {label}
            </NavLink>
          ))}
        </nav>
        <details className="relative ml-auto">
          <summary className={`${FOCUS} text-muted flex min-h-11 cursor-pointer items-center`}>
            Account
          </summary>
          <div className="border-control bg-page absolute right-0 z-10 w-64 space-y-3 rounded-lg border p-4 shadow-lg">
            {user && (
              <p className="break-words">
                {user.name || user.github_login}
                <span className="text-small text-muted block">@{user.github_login}</span>
              </p>
            )}
            <ThemePicker />
            <Button variant="secondary" className="w-full" onClick={() => void leave()}>
              Sign out
            </Button>
            {failed && <p role="alert">{STILL_SIGNED_IN}</p>}
          </div>
        </details>
      </header>
      <main id="content" tabIndex={-1} className="px-4 pt-6 pb-20 outline-none sm:px-10 sm:pt-12">
        <Outlet />
      </main>
    </div>
  );
}
