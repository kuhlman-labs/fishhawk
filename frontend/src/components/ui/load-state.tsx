import type { ReactNode } from 'react';
import { BackLink } from './back-link';
import { Notice } from './notice';
import { Page } from './page';
import { PageTitle } from './page-title';

export function LoadingPage({ what }: { what: string }) {
  return (
    <Page>
      <p role="status" className="text-muted">
        Loading {what}…
      </p>
    </Page>
  );
}

export function FailedPage({ what, error }: { what: string; error: Error }) {
  return (
    <Page>
      <div className="space-y-4">
        <PageTitle>Couldn&apos;t load {what}</PageTitle>
        <Notice tone="failed">
          Reload the page to try again.
          <span className="text-small text-muted block">{error.message}</span>
        </Notice>
        <BackLink to="/runs">All work</BackLink>
      </div>
    </Page>
  );
}

/** For one part of a page, so the rest stays usable. */
export function PartFailed({ what, error }: { what: ReactNode; error: Error }) {
  return (
    <Notice tone="warning">
      {what} didn&apos;t load. Reload the page to try again.
      <span className="text-small text-muted block">{error.message}</span>
    </Notice>
  );
}
