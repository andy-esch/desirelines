/**
 * API Error Utilities
 *
 * Standardized error handling patterns for the API layer.
 *
 * Philosophy:
 * - Request cancellation IS handled as an error (AbortError/Cancel)
 * - API functions should re-throw cancellation errors so TanStack Query can manage state
 * - Consumers can use isCancellationError() if they need to check manually
 *
 * @see https://tanstack.com/query/latest/docs/react/guides/query-cancellation
 */

import axios, { AxiosHeaders } from "axios";
import { logger } from "../lib/logger";

/**
 * Check if an error is a request cancellation.
 *
 * Use this in catch blocks when you need to distinguish cancellation
 * from real errors.
 *
 * @example
 * ```ts
 * try {
 *   const data = await fetchData(signal);
 * } catch (err) {
 *   if (!isCancellationError(err)) {
 *     setError(err);
 *   }
 * }
 * ```
 */
export function isCancellationError(err: unknown): boolean {
  // Axios cancellation
  if (axios.isCancel(err)) {
    return true;
  }

  // Native fetch AbortError
  if (err instanceof DOMException && err.name === "AbortError") {
    return true;
  }

  // Legacy string-based check (for backwards compatibility during migration)
  if (err instanceof Error && err.message === "Request cancelled") {
    return true;
  }

  return false;
}

/**
 * Check if an HTTP error is an authentication/authorization failure.
 */
export function isAuthError(err: unknown): boolean {
  if (axios.isAxiosError(err)) {
    const status = err.response?.status;
    return status === 401 || status === 403;
  }
  return false;
}

export type AuthErrorStatus = 401 | 403;

const AUTH_ERROR_MARKER = Symbol("authError");
const AUTH_ERROR_STATUS = Symbol("authErrorStatus");

type TaggedAuthError = Error & {
  [AUTH_ERROR_MARKER]?: true;
  [AUTH_ERROR_STATUS]?: AuthErrorStatus;
};

/**
 * Create a standardized auth error with user-friendly message, tagged so UI
 * layers (like AuthErrorBanner) can distinguish it from generic failures
 * without string matching.
 */
export function createAuthError(status?: AuthErrorStatus): Error {
  const err: TaggedAuthError = new Error(
    "Access denied. Please sign in with an authorized account."
  );
  err[AUTH_ERROR_MARKER] = true;
  if (status !== undefined) {
    err[AUTH_ERROR_STATUS] = status;
  }
  return err;
}

/** Returns true if the error was created by `createAuthError()`. */
export function isAuthErrorInstance(err: unknown): boolean {
  return err instanceof Error && (err as TaggedAuthError)[AUTH_ERROR_MARKER] === true;
}

/** Returns the HTTP status (401 or 403) tagged on an auth error, if known. */
export function getAuthErrorStatus(err: unknown): AuthErrorStatus | undefined {
  return isAuthErrorInstance(err) ? (err as TaggedAuthError)[AUTH_ERROR_STATUS] : undefined;
}

/**
 * Strip the Authorization header from an Axios error config in place.
 *
 * Use this before any logging, re-throwing, or remote reporting of an
 * error so that bearer tokens never leak into loggers, crash reporters,
 * or error boundaries. Safe to call on non-Axios errors (no-op).
 */
export function redactAuthorizationHeader(err: unknown): void {
  if (!axios.isAxiosError(err) || !err.config?.headers) return;
  const headers = err.config.headers;
  // AxiosHeaders normalizes keys internally — use its case-insensitive .delete().
  // Plain objects (e.g. test fixtures, hand-built configs) need both casings stripped.
  if (headers instanceof AxiosHeaders) {
    headers.delete("Authorization");
  } else {
    const raw = headers as Record<string, unknown>;
    delete raw.Authorization;
    delete raw.authorization;
  }
}

/**
 * Log an API error with context, but skip cancellations (expected behavior).
 *
 * @param err - The error to log
 * @param context - Function name or context for the log message
 */
export function logApiError(err: unknown, context: string): void {
  // Don't log cancellations - they're expected behavior
  if (isCancellationError(err)) {
    return;
  }

  const message = err instanceof Error ? err.message : String(err);
  logger.error(`${context}:`, message);
}

/**
 * Standard error handler for API functions.
 * Logs the error and throws an appropriate exception.
 *
 * @param err - The caught error
 * @param context - Function name for logging
 * @throws Error - Always throws (auth error or original error)
 */
export function throwApiError(err: unknown, context: string): never {
  // Strip Authorization header before any logging or re-throwing
  // to prevent token leakage in error handlers, loggers, or crash reporters
  redactAuthorizationHeader(err);
  if (isAuthError(err)) {
    logApiError(err, context);
    const status = axios.isAxiosError(err) ? err.response?.status : undefined;
    throw createAuthError(status === 401 || status === 403 ? status : undefined);
  }
  logApiError(err, context);
  if (err instanceof Error) {
    throw err;
  }
  // Re-throw cancellations unwrapped. A native AbortError is a DOMException,
  // which is NOT `instanceof Error` in browsers, so it would otherwise fall to
  // the wrap below and come back as a plain Error named "Error" — failing every
  // branch of isCancellationError() above. That silently reclassifies a
  // cancellation as a real failure for any caller following the documented
  // isCancellationError pattern, contradicting the contract stated in the
  // activities.ts header.
  if (isCancellationError(err)) {
    throw err;
  }
  // Wrap non-Error values, preserving original as cause for debugging
  const wrapped = new Error(String(err));
  (wrapped as Error & { cause?: unknown }).cause = err;
  throw wrapped;
}
