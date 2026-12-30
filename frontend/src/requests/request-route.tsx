import { useParams } from 'react-router';
import { api, ApiClientError } from '@/api/client';
import { useAsync } from '@/api/use-async';
import { PageTitle } from '@/components/ui/page-title';
import { TextLink } from '@/components/ui/text-link';
import { parseRequestPath } from './request-path';
import { RequestScreen } from './request-screen';

function Message({ title, children }: { title: string; children: string }) {
  return (
    <div className="space-y-4">
      <PageTitle>{title}</PageTitle>
      <p>{children}</p>
      <p>
        <TextLink to="/">See what needs you</TextLink>
      </p>
    </div>
  );
}

/** One question or task for the captain, read by its repository and number. */
export function RequestRoute() {
  const { repository, id } = parseRequestPath(useParams()['*'] ?? '');
  const state = useAsync(() => api.getCaptainRequest(repository, id), [repository, id]);

  if (state.status === 'loading') {
    return (
      <p role="status" className="text-muted">
        Loading the request…
      </p>
    );
  }
  if (state.status === 'error') {
    const missing = state.error instanceof ApiClientError && state.error.status === 404;
    return missing ? (
      <Message title="There is no such request">
        It may belong to a repository or workspace that you can&apos;t see.
      </Message>
    ) : (
      <Message title="Couldn't load this request">
        Fishhawk didn&apos;t answer, so nothing has been sent. Reload the page to try again.
      </Message>
    );
  }
  const request = state.data;
  return <RequestScreen key={request.reference} request={request} />;
}
