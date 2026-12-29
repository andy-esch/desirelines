import type { PendingAdmission } from "../contexts/AuthContext";
import { useAuth } from "../hooks/useAuth";
import { Panel } from "./theme/Panel";
import { Button } from "./ui/button";

const MESSAGES: Record<Exclude<PendingAdmission["state"], "checking">, string> = {
  unavailable: "We couldn't check your access. Please try again.",
  NOT_INVITED: "This email address hasn't been invited. Use the address your invitation was for.",
  INVITATION_EXPIRED: "Your invitation has expired. Ask for a new one.",
  INVITATION_REVOKED: "This invitation is no longer valid.",
  ADMISSION_CONFLICT: "This account needs a review before you can use it.",
  REFUSED: "This sign-in is no longer valid. Sign out, then request a new link.",
};

/** Shown in place of every page while an email login has no confirmed access. */
export function AdmissionNotice({ admission }: { admission: PendingAdmission }) {
  const { signOut } = useAuth();
  const { state, user, retry } = admission;

  if (state === "checking") {
    return (
      <div className="flex items-center justify-center grow">
        <p role="status" className="text-muted-text">
          Checking your access...
        </p>
      </div>
    );
  }

  // The owner needs the account ID to review a login or move an account to it.
  const showId = state === "NOT_INVITED" || state === "ADMISSION_CONFLICT";
  return (
    <div className="flex items-center justify-center grow p-4">
      <Panel className="max-w-md text-center" bodyClassName="p-8">
        <h1 className="text-xl font-semibold text-body-text mb-4">
          {state === "unavailable" ? "Couldn't Check Access" : "No Access Yet"}
        </h1>
        <p role="alert" className="text-muted-text mb-4">
          {MESSAGES[state]}
        </p>
        <p className="text-sm text-body-text mb-6 break-words">
          Signed in as {user.email ?? "an unknown address"}
          {showId && (
            <>
              <br />
              Account ID: <code className="select-all break-all">{user.uid}</code>
            </>
          )}
        </p>
        <div className="flex justify-center gap-3">
          {state === "unavailable" && (
            <Button size="sm" onClick={retry}>
              Try Again
            </Button>
          )}
          <Button
            size="sm"
            variant={state === "unavailable" ? "outline" : "default"}
            // AuthProvider logs a failure, and the notice stays up to try again.
            onClick={() => void signOut().catch(() => {})}
          >
            Sign out
          </Button>
        </div>
      </Panel>
    </div>
  );
}
