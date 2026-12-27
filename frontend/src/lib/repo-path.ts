/** The page for a repository, or null when its name isn't `owner/name`. */
export function repoPath(repo: string): string | null {
  const parts = repo.split('/');
  if (parts.length !== 2 || !parts[0] || !parts[1]) return null;
  return `/repos/${encodeURIComponent(parts[0])}/${encodeURIComponent(parts[1])}`;
}
