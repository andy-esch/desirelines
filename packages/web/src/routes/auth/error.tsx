import { useId } from "react";
import { createFileRoute, Link } from "@tanstack/react-router";
import { useAuth } from "../../hooks/useAuth";
import { getConfig } from "../../lib/config";
import { Button, buttonVariants } from "../../components/ui/button";
import { Panel } from "../../components/theme/Panel";
import { StravaSignInNotice } from "../../components/StravaSignInNotice";

const ERROR_MESSAGES: Record<string, string> = {
  access_denied: "You declined access to your Strava account.",
  invalid_state: "The sign-in link expired. Please try again.",
  missing_code: "Something went wrong during sign-in. Please try again.",
  exchange_failed: "Couldn't connect to Strava. Please try again later.",
  insufficient_scope:
    "Desirelines needs permission to read your activities. Please try again and grant access.",
  sign_in_moved: "This account now uses email sign-in.",
  not_invited: "Your Strava account hasn't been invited yet.",
  server_error: "Something went wrong on our end. Please try again later.",
  missing_token: "Sign-in incomplete. Please try again.",
  sign_in_failed: "Couldn't complete sign-in. Please try again.",
};

function AuthError() {
  const { error: errorCode } = Route.useSearch();
  const { signIn } = useAuth();
  const noticeId = useId();

  const moved = errorCode === "sign_in_moved";
  const message = ERROR_MESSAGES[errorCode ?? ""] ?? "An unknown error occurred. Please try again.";

  return (
    <div className="flex items-center justify-center grow">
      <Panel className="max-w-md text-center" bodyClassName="p-8">
        <h1 className="text-xl font-semibold text-body-text mb-4">
          {moved ? "Sign In With Email" : "Sign-In Error"}
        </h1>
        <p className="text-muted-text mb-6">{message}</p>
        {moved ? (
          <Link to="/auth/email" className={buttonVariants({ size: "sm" })}>
            Sign in with email
          </Link>
        ) : (
          <>
            <StravaSignInNotice id={noticeId} className="mb-3 text-sm text-body-text" />
            <Button size="sm" aria-describedby={noticeId} onClick={() => void signIn()}>
              Try Again
            </Button>
            {getConfig().emailSignIn && (
              <p className="mt-4 mb-0 text-sm">
                <Link to="/auth/email" className="text-accent-cyan">
                  Sign in with email instead
                </Link>
              </p>
            )}
          </>
        )}
      </Panel>
    </div>
  );
}

export const Route = createFileRoute("/auth/error")({
  component: AuthError,
  validateSearch: (search: Record<string, unknown>): { error?: string | undefined } => ({
    error: typeof search.error === "string" ? search.error : undefined,
  }),
});
