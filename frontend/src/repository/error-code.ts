import { ApiClientError } from '@/api/client';

/** The server's own code for a refusal, when it gave one. */
export function errorCode(error: unknown): string | undefined {
  return error instanceof ApiClientError ? error.body?.error : undefined;
}
