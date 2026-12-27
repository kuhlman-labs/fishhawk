/*
 * The page to return to after signing in, or null when it isn't a path on this
 * site. The same rule as isSafeRelativeRedirect in the backend, which checks
 * again: "//host" and "/\host" read as another site in some browsers, and
 * browsers drop tabs and line breaks before they look.
 */
export function safeNext(next: string | null): string | null {
  return next && /^\/(?![/\\])/.test(next) && !/[\t\n\r]/.test(next) ? next : null;
}
