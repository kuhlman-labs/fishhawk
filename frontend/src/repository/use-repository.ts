import { useParams } from 'react-router';

export interface Repository {
  owner: string;
  name: string;
  /** `owner/name`, as the API names it. */
  repo: string;
  path: string;
  commandPath: string;
  limitsPath: string;
}

/** The repository named in the address, and the addresses of its three pages. */
export function useRepository(): Repository {
  const { owner = '', name = '' } = useParams<{ owner: string; name: string }>();
  const path = `/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}`;
  return {
    owner,
    name,
    repo: `${owner}/${name}`,
    path,
    commandPath: `${path}/command`,
    limitsPath: `${path}/limits`,
  };
}
