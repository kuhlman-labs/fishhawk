import { Navigate, useSearchParams } from 'react-router';
import { safeNext } from '@/auth/safe-next';
import { useAuth } from '@/auth/use-auth';
import { GithubIcon } from '@/components/github-icon';
import { QuietFrame } from '@/components/quiet-frame';
import { Button } from '@/components/ui/button';
import { PageTitle } from '@/components/ui/page-title';

/*
 * Sign-in is a plain link, because the server answers with a redirect to
 * GitHub that the browser has to follow. `next` is the page a person was
 * opening. It goes through sign-in and back, and the server checks it again.
 */
export function Login() {
  const { status } = useAuth();
  const next = safeNext(useSearchParams()[0].get('next'));

  if (status === 'authenticated') return <Navigate to={next ?? '/'} replace />;

  const start = '/v0/auth/github/login';
  return (
    <QuietFrame>
      <div className="space-y-6">
        <PageTitle>Sign in to Fishhawk</PageTitle>
        <p>
          You need a GitHub account that has been given access here.
          {next && ' After you sign in, the page you were opening comes back.'}
        </p>
        <Button asChild variant="primary" size="touch">
          <a href={next ? `${start}?next=${encodeURIComponent(next)}` : start}>
            <GithubIcon className="size-4" aria-hidden />
            <span>Continue with GitHub</span>
          </a>
        </Button>
      </div>
    </QuietFrame>
  );
}
