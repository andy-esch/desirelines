import { useId, useState } from "react";
import { Link } from "@tanstack/react-router";
import { useAuth } from "../hooks/useAuth";
import { getConfig } from "../lib/config";
import { Button } from "./ui/button";
import { InlineAlert } from "./InlineAlert";
import { StravaSignInNotice } from "./StravaSignInNotice";

/**
 * Authentication button component
 * Offers Strava, and email where it is on, to anonymous users, "Sign Out" for authenticated users
 */
export default function AuthButton() {
  const { user, loading, error, signIn, signOut } = useAuth();
  const [actionLoading, setActionLoading] = useState(false);
  const noticeId = useId();

  // Don't show anything while loading
  if (loading) {
    return null;
  }

  const handleSignIn = async () => {
    setActionLoading(true);
    try {
      await signIn();
    } catch {
      // Error is already set in useAuth state
    } finally {
      setActionLoading(false);
    }
  };

  const handleSignOut = async () => {
    setActionLoading(true);
    try {
      await signOut();
    } catch {
      // Error is already set in useAuth state
    } finally {
      setActionLoading(false);
    }
  };

  // Show sign out button for authenticated users
  if (user) {
    return (
      <div>
        <Button
          variant="outline"
          size="sm"
          onClick={() => void handleSignOut()}
          disabled={actionLoading}
        >
          {actionLoading ? "Signing out…" : "Sign Out"}
        </Button>
        {error && (
          <InlineAlert size="sm" className="mt-1">
            {error.message}
          </InlineAlert>
        )}
      </div>
    );
  }

  // Show Strava connect button for anonymous users
  return (
    <div>
      <StravaSignInNotice id={noticeId} className="mb-2 text-sm text-body-text" />
      <Button
        size="sm"
        aria-describedby={noticeId}
        onClick={() => void handleSignIn()}
        disabled={actionLoading}
      >
        {actionLoading ? "Connecting…" : "Connect with Strava"}
      </Button>
      {getConfig().emailSignIn && (
        <p className="mt-2 mb-0 text-sm">
          <Link to="/auth/email" className="text-accent-cyan">
            Sign in with email
          </Link>
        </p>
      )}
      {error && (
        <InlineAlert size="sm" className="mt-1">
          {error.message}
        </InlineAlert>
      )}
    </div>
  );
}
