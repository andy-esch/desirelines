import { useEffect, useRef, useState } from "react";
import { useNavigate } from "@tanstack/react-router";
import { requestAccountDeletion, type DeletionProblem } from "../../api/identity";
import { useAuthService } from "../../contexts/ServiceContext";
import { useToast } from "../../contexts/ToastContext";
import { InlineAlert } from "../InlineAlert";
import { Button } from "../ui/button";

const PROBLEMS: Record<DeletionProblem, string> = {
  sign_in:
    "For your security, sign in again first. Then come back here within five minutes to delete your account.",
  connected: "Disconnect Desirelines in your Strava settings first, then try again.",
  review: "We can't delete this account automatically. Contact the person who invited you.",
  off: "Deleting your account here isn't available yet. Contact the person who invited you.",
  limited: "Too many attempts. Please wait a while, then try again.",
  unfinished:
    "We couldn't confirm that deletion started. You may already have lost access. Please try again.",
};

/** Delete an account that signed in by email, after a second confirmation. */
export function DeleteAccount({ uid }: { uid: string }) {
  const authService = useAuthService();
  const navigate = useNavigate();
  const { showToast } = useToast();
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<DeletionProblem | null>(null);
  const keepRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    // The button that had focus is gone. Land on the safe choice.
    if (confirming) keepRef.current?.focus();
  }, [confirming]);

  const leave = async (message: string, stuck: string, to: "/" | "/auth/email") => {
    try {
      await authService.signOut();
    } catch {
      showToast(stuck, "warning");
      return;
    }
    showToast(message);
    void navigate({ to, replace: true });
  };

  const remove = async () => {
    setBusy(true);
    setProblem(null);
    const reason = await requestAccountDeletion(uid);
    if (reason) setProblem(reason);
    else {
      const started = "Your account is being deleted";
      await leave(started, `${started}, but we couldn't sign you out. Please sign out.`, "/");
    }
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
      {problem && <InlineAlert className="mb-4">{PROBLEMS[problem]}</InlineAlert>}
      <div className="flex flex-wrap gap-3">
        {problem === "sign_in" ? (
          <Button
            type="button"
            size="sm"
            onClick={() =>
              void leave("Signed out", "Couldn't sign you out. Please try again.", "/auth/email")
            }
          >
            Sign in again
          </Button>
        ) : (
          <Button
            type="button"
            variant="destructive"
            size="sm"
            disabled={busy}
            onClick={() => void remove()}
          >
            {busy ? "Deleting..." : "Permanently delete"}
          </Button>
        )}
        <Button
          ref={keepRef}
          type="button"
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() => {
            setConfirming(false);
            setProblem(null);
          }}
        >
          Keep my account
        </Button>
      </div>
    </div>
  );
}
