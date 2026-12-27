/*
 * A request's number is only unique within its account, so the path names the
 * repository. That can have more than two parts (`group/team/app`), so the
 * number is whatever follows the last slash.
 */
export function requestPath(repository: string, id: string): string {
  return `/requests/${[...repository.split('/'), id].map(encodeURIComponent).join('/')}`;
}

export function parseRequestPath(path: string): { repository: string; id: string } {
  const cut = path.lastIndexOf('/');
  return { repository: path.slice(0, Math.max(cut, 0)), id: path.slice(cut + 1) };
}
