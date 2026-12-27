import { useEffect, useRef } from "react";
import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useAuthService } from "../../contexts/ServiceContext";
import { useToast } from "../../contexts/ToastContext";
import { logger } from "../../lib/logger";
import { discardStravaIntent } from "../../services/auth/stravaIntent";

function AuthComplete() {
  const navigate = useNavigate();
  const authService = useAuthService();
  const { showToast } = useToast();
  const started = useRef(false);

  useEffect(() => {
    if (started.current) return;
    started.current = true;

    const hash = window.location.hash;
    history.replaceState(null, "", window.location.pathname);
    const tokens = new URLSearchParams(hash.slice(1)).getAll("token");
    const token = tokens.length === 1 ? tokens[0] : undefined;

    if (!token) {
      discardStravaIntent();
      void navigate({ to: "/auth/error", search: { error: "missing_token" }, replace: true });
      return;
    }

    void authService
      .signInWithToken(token)
      .then(() => {
        showToast("Signed in successfully");
        void navigate({ to: "/", replace: true });
      })
      .catch((err: unknown) => {
        // Message only: a Firebase error object can carry the token response.
        logger.error("Sign-in failed:", err instanceof Error ? err.message : "unknown error");
        void navigate({ to: "/auth/error", search: { error: "sign_in_failed" }, replace: true });
      });

    // No isMounted cleanup needed — navigate() and showToast() are
    // context/router operations that are safe to call after unmount.
  }, [navigate, authService, showToast]);

  return (
    <div className="flex items-center justify-center grow">
      <p className="text-text-muted">Completing sign-in...</p>
    </div>
  );
}

export const Route = createFileRoute("/auth/complete")({
  component: AuthComplete,
});
