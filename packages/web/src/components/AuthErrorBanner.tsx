import { useCallback, useState, useSyncExternalStore } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { getAuthErrorStatus, isAuthErrorInstance } from "../api/errors";
import { useAuth } from "../hooks/useAuth";
import { CloseIcon, WarningIcon } from "./icons";
import { Alert } from "./ui/alert";
import { Button } from "./ui/button";

type AuthBannerKind = "expired" | "forbidden";

const SERVER_SNAPSHOT = "";

/**
 * Scan the TanStack Query cache for tagged auth errors and encode as a primitive
 * snapshot (`""` or `"<kind>:<maxErrorUpdatedAt>"`) so `useSyncExternalStore`
 * compares by value without allocating cached objects.
 *
 * When both 401 and 403 appear in the cache, the most recent failure wins; on a
 * tie (or untagged `createAuthError()`), default to `"expired"`.
 */
function readAuthErrorKey(queryClient: QueryClient): string {
  let latestExpiredAt = -1;
  let latestForbiddenAt = -1;

  for (const query of queryClient.getQueryCache().getAll()) {
    const err = query.state.error;
    if (!isAuthErrorInstance(err)) continue;
    const errorAt = query.state.errorUpdatedAt;
    if (getAuthErrorStatus(err) === 403) {
      if (errorAt > latestForbiddenAt) latestForbiddenAt = errorAt;
    } else if (errorAt > latestExpiredAt) {
      latestExpiredAt = errorAt;
    }
  }

  if (latestExpiredAt < 0 && latestForbiddenAt < 0) return "";
  if (latestForbiddenAt > latestExpiredAt) return `forbidden:${latestForbiddenAt}`;
  return `expired:${latestExpiredAt}`;
}

/**
 * Sticky global banner surfaced at the top of `<main>` when any TanStack Query
 * fails with a tagged auth error (after the Axios 401 retry has been exhausted).
 *
 * Distinguishes 401 (session expired → offer reload) from 403 (this login has no
 * access, which reloading can't fix → offer sign out), hides immediately when
 * signed out, and keys dismissal on the latest error timestamp so unrelated
 * query cache events don't re-open it while a genuinely new auth failure does.
 */
export function AuthErrorBanner() {
  const { user, signOut } = useAuth();
  const queryClient = useQueryClient();

  const subscribe = useCallback(
    (onStoreChange: () => void) => queryClient.getQueryCache().subscribe(onStoreChange),
    [queryClient]
  );
  const getSnapshot = useCallback(() => readAuthErrorKey(queryClient), [queryClient]);

  const errorKey = useSyncExternalStore(subscribe, getSnapshot, () => SERVER_SNAPSHOT);
  const [dismissedKey, setDismissedKey] = useState<string | null>(null);

  // Clear dismissal once all auth errors leave the cache so a future failure
  // surfaces cleanly even if it lands on an identical timestamp.
  if (errorKey === "" && dismissedKey !== null) {
    setDismissedKey(null);
  }

  if (!user || errorKey === "" || errorKey === dismissedKey) {
    return null;
  }

  const kind: AuthBannerKind = errorKey.startsWith("forbidden:") ? "forbidden" : "expired";
  const message =
    kind === "forbidden"
      ? "This sign-in no longer has access. Sign out, then sign in again."
      : "Your session has expired and data cannot be loaded.";

  return (
    <div
      role="alert"
      className="sticky top-(--header-height) z-39 bg-bg-body border-b border-warning/40"
    >
      <Alert
        variant="warning"
        className="rounded-none border-0 px-4 py-2 md:px-6 flex items-center justify-between gap-3 text-sm text-body-text"
      >
        <div className="flex items-center gap-2.5 flex-wrap">
          <span aria-hidden="true" className="shrink-0 text-warning inline-flex">
            <WarningIcon size={16} />
          </span>
          <span>{message}</span>
          <Button
            type="button"
            variant="outline-warning"
            size="sm"
            onClick={() => {
              if (kind === "expired") window.location.reload();
              // AuthProvider logs a failure, and the banner stays up to try again.
              else void signOut().catch(() => {});
            }}
          >
            {kind === "expired" ? "Reload page" : "Sign out"}
          </Button>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="shrink-0 h-7 w-7 text-body-text hover:bg-warning/20"
          aria-label="Dismiss"
          onClick={() => setDismissedKey(errorKey)}
        >
          <CloseIcon />
        </Button>
      </Alert>
    </div>
  );
}
