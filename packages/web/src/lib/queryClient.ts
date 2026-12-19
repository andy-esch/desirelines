import { QueryClient } from "@tanstack/react-query";
import { isAuthErrorInstance } from "../api/errors";

const MAX_QUERY_RETRIES = 1;
const DEFAULT_STALE_TIME_MS = 5 * 60 * 1000;

/**
 * Auth errors (401/403) are never retried at the query layer: the Axios
 * response interceptor already retries 401 once with a force-refreshed token
 * before `throwApiError` tags and throws it, and 403 means the account is not
 * authorized. Retrying again here would double failing auth traffic and delay
 * surfacing `AuthErrorBanner`.
 */
function shouldRetryQuery(failureCount: number, error: unknown): boolean {
  if (isAuthErrorInstance(error)) {
    return false;
  }
  return failureCount < MAX_QUERY_RETRIES;
}

export function createAppQueryClient(): QueryClient {
  return new QueryClient({
    defaultOptions: {
      queries: {
        retry: shouldRetryQuery,
        refetchOnWindowFocus: false, // Prevents excessive refetching
        staleTime: DEFAULT_STALE_TIME_MS,
      },
    },
  });
}
