import { useEffect, useRef } from "react";
import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useAuth } from "../../hooks/useAuth";
import { startStravaLogin } from "../../services/auth/stravaIntent";

function AuthStart() {
  const { user, loading } = useAuth();
  const navigate = useNavigate();
  const started = useRef(false);

  useEffect(() => {
    if (loading || started.current) return;
    started.current = true;
    if (user) {
      void navigate({ to: "/", replace: true });
      return;
    }
    try {
      window.location.replace(startStravaLogin());
    } catch {
      void navigate({ to: "/auth/error", search: { error: "sign_in_failed" }, replace: true });
    }
  }, [loading, user, navigate]);

  return (
    <div className="flex items-center justify-center grow">
      <p className="text-text-muted">Starting sign-in...</p>
    </div>
  );
}

export const Route = createFileRoute("/auth/start")({ component: AuthStart });
