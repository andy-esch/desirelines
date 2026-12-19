import { QueryClient } from "@tanstack/react-query";
import { isAuthErrorInstance } from "../api/errors";

const MAX_QUERY_RETRIES = 1;

/**
 * Decide whether TanStack Query should retry a failed query.
 *
 * Auth errors (401/403) are never retried here: the Axios response interceptor
 * already attempts one force-refreshed token retry on 401 before throwing a
 * tagged auth error, and 403 indicates the account is not authorized. Retrying
 * again at the query layer would double failing auth traffic and delay
 * surfacing `AuthErrorBanner`.
 */
export function shouldRetryQuery(failureCount: number, error: unknown): boolean {
  if (isAuthErrorInstance(error)) {
    return false;
  }
  return failureCount < MAX_QUERY_RETRIES;
}

/**
 * Create the application's TanStack Query client with shared defaults.
 */
export function createAppQueryClient(): QueryClient {
  return new QueryClient({
    defaultOptions: {
      queries: {
        retry: shouldRetryQuery,
        refetchOnWindowFocus: false, // Prevents excessive refetching
        staleTime: 5 * 60 * 1000, // 5 minutes stale time default
      },
    },
  });
}
