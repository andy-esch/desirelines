import { useContext, useEffect, useRef, useState } from "react";
import { useNavigate } from "@tanstack/react-router";
import { requestAccountDeletion, type DeletionProblem } from "../../api/identity";
import { useAuthService } from "../../contexts/ServiceContext";
import { useToast } from "../../contexts/ToastContext";
import { UserConfigContext } from "../../contexts/UserConfigProvider";
import { InlineAlert } from "../InlineAlert";
import { Button } from "../ui/button";

type Notice = DeletionProblem | "started";

const NOTICES: Record<Notice, string> = {
  sign_in:
    "For your security, sign in again first. Then come back here within five minutes to delete your account.",
  connected: "Disconnect Desirelines in your Strava settings first, then try again.",
  review: "We can't delete this account automatically. Contact the person who invited you.",
  off: "Deleting your account here isn't available yet. Contact the person who invited you.",
  limited: "Too many attempts. Please wait a while, then try again.",
  unfinished:
    "We couldn't confirm that deletion started. You may already have lost access. Please try again.",
  started: "Your account is being deleted. If you're still signed in, please sign out.",
};

/** Delete an account that signed in by email, after a second confirmation. */
export function DeleteAccount({ uid }: { uid: string }) {
  const authService = useAuthService();
  const navigate = useNavigate();
  const { showToast } = useToast();
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<Notice | null>(null);
  const keepRef = useRef<HTMLButtonElement>(null);
  const pauseSync = useContext(UserConfigContext)?.pauseSync;

  // The server ends access before it answers, so a listener would report a sync error.
  const accessEnding = busy || notice === "started" || notice === "unfinished";
  useEffect(() => (accessEnding ? pauseSync?.() : undefined), [accessEnding, pauseSync]);

  useEffect(() => {
    // The button that had focus is gone. Land on the safe choice.
    if (confirming) keepRef.current?.focus();
  }, [confirming]);

  const leave = async (to: "/auth/deleted" | "/auth/email") => {
    try {
      await authService.signOut();
      void navigate({ to, replace: true });
    } catch {
      showToast("We couldn't sign you out. Please sign out yourself.", "warning");
    }
  };

  const remove = async () => {
    setBusy(true);
    setNotice(null);
    const reason = await requestAccountDeletion(uid);
    setNotice(reason ?? "started");
    if (!reason) await leave("/auth/deleted");
    setBusy(false);
  };

  if (!confirming) {
    return (
      <Button type="button" variant="outline-danger" size="sm" onClick={() => setConfirming(true)}>
        Delete my account
      </Button>
    );
  }

  return (
    <div>
      <p className="mt-0 mb-4 text-body-text">
        This deletes your account and everything saved in it, and signs you out. It can&apos;t be
        undone.
      </p>
      {notice && <InlineAlert className="mb-4">{NOTICES[notice]}</InlineAlert>}
      <div className="flex flex-wrap gap-3">
        {notice === "sign_in" ? (
          <Button type="button" size="sm" onClick={() => void leave("/auth/email")}>
            Sign in again
          </Button>
        ) : notice === "started" ? (
          <Button type="button" size="sm" onClick={() => void leave("/auth/deleted")}>
            Sign out
          </Button>
        ) : (
          <Button
            type="button"
            variant="destructive"
            size="sm"
            // Not disabled: that would drop keyboard focus to the page.
            aria-disabled={busy}
            onClick={() => {
              if (!busy) void remove();
            }}
          >
            {busy ? "Deleting..." : "Permanently delete"}
          </Button>
        )}
        {notice !== "started" && (
          <Button
            ref={keepRef}
            type="button"
            variant="outline"
            size="sm"
            disabled={busy}
            onClick={() => {
              setConfirming(false);
              setNotice(null);
            }}
          >
            Keep my account
          </Button>
        )}
      </div>
    </div>
  );
}
