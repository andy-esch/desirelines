import { useCallback, useEffect, useId, useRef, useState } from "react";
import { createFileRoute, Navigate } from "@tanstack/react-router";
import { Panel } from "../../components/theme/Panel";
import { Button } from "../../components/ui/button";
import { Input } from "../../components/ui/input";
import { requestSignInLink, type SignInLinkProblem } from "../../api/identity";
import { useAuthService } from "../../contexts/ServiceContext";
import { useAuth } from "../../hooks/useAuth";
import { logger } from "../../lib/logger";
import {
  emailProblem,
  rememberedEmail,
  rememberEmail,
  type EmailProblem,
} from "../../services/auth/emailLink";

/** The server ignores repeat requests for an address for a minute. */
const RESEND_AFTER_MS = 60_000;

type Problem = EmailProblem | SignInLinkProblem;

const PROBLEMS: Record<Problem, string> = {
  address: "That address doesn't match this link. Enter the one the link was sent to.",
  link: "This link has expired or was already used. Request a new one.",
  disabled: "This sign-in has been turned off.",
  limited: "Too many attempts. Please wait a while, then try again.",
  off: "Email sign-in isn't available yet.",
  closed:
    "No account uses this address, and new sign-ups are closed. Check it for a typo. If you were invited, ask the person who invited you.",
  network: "Couldn't connect. Check your connection and try again.",
  unsent: "We couldn't send the email. Try again in a few minutes.",
  unknown: "Something went wrong. Please try again.",
};

/**
 * Requests an emailed sign-in link, and finishes sign-in when the link returns here.
 * Never reads an address from the URL: a link someone else sent could supply theirs.
 */
function AuthEmail() {
  const { user, loading, signOut } = useAuth();
  const authService = useAuthService();
  const fieldId = useId();
  const problemId = useId();
  const [link, setLink] = useState(() =>
    authService.isSignInLink(window.location.href) ? window.location.href : null
  );
  const [email, setEmail] = useState(() => rememberedEmail() ?? "");
  const [sentTo, setSentTo] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);
  const [canResend, setCanResend] = useState(false);
  const autoStarted = useRef(false);

  const run = useCallback(async (action: () => Promise<void>) => {
    setBusy(true);
    setProblem(null);
    try {
      await action();
    } catch (err) {
      const reason = emailProblem(err);
      // The reason only: Firebase errors can carry the address or a token response.
      logger.error("Email sign-in failed:", reason);
      setProblem(reason);
      if (reason === "link") setLink(null);
    } finally {
      setBusy(false);
    }
  }, []);

  const send = (address: string) =>
    run(async () => {
      const refused = await requestSignInLink(address);
      if (refused) {
        setProblem(refused);
        return;
      }
      // The link usually opens in a new tab, which needs the address to finish.
      rememberEmail(address);
      setSentTo(address);
      setCanResend(false);
    });
  const finish = useCallback(
    (address: string, url: string) =>
      run(async () => {
        await authService.signInWithLink(address, url);
        setLink(null);
      }),
    [run, authService]
  );

  useEffect(() => {
    // Leave the link in the URL until the session is known. An unconfirmed login
    // replaces this page, and the link has to be there once it signs out.
    if (loading || !link) return;
    history.replaceState(null, "", window.location.pathname);
    const remembered = rememberedEmail();
    if (user || !remembered || autoStarted.current) return;
    autoStarted.current = true;
    void finish(remembered, link);
  }, [loading, user, link, finish]);

  useEffect(() => {
    if (!sentTo || canResend) return;
    const timer = setTimeout(() => setCanResend(true), RESEND_AFTER_MS);
    return () => clearTimeout(timer);
  }, [sentTo, canResend]);

  if (loading || (busy && link)) {
    return (
      <div className="flex items-center justify-center grow">
        <p role="status" className="text-muted-text">
          {link ? "Completing sign-in..." : "Loading..."}
        </p>
      </div>
    );
  }
  if (user && !link) return <Navigate to="/" replace />;

  const submit = (event: React.FormEvent) => {
    event.preventDefault();
    const address = email.trim();
    void (link ? finish(address, link) : send(address));
  };

  return (
    <div className="flex items-center justify-center grow p-4">
      <Panel className="w-full max-w-md" bodyClassName="p-8">
        {user ? (
          <>
            <h1 className="text-xl font-semibold text-body-text mb-4">Already Signed In</h1>
            <p className="text-muted-text mb-6">
              To use this link, sign out of your current account first.
            </p>
            <div className="flex gap-3">
              <Button size="sm" onClick={() => setLink(null)}>
                Stay signed in
              </Button>
              <Button
                size="sm"
                variant="outline"
                // AuthProvider logs a failure, and this choice stays up to try again.
                onClick={() => void signOut().catch(() => {})}
              >
                Sign out and continue
              </Button>
            </div>
          </>
        ) : sentTo && !link ? (
          <>
            <h1 className="text-xl font-semibold text-body-text mb-4">Check Your Email</h1>
            <p role="status" className="text-muted-text mb-6 break-words">
              If {sentTo} has access, we've sent it a sign-in link. Open it in this browser. It can
              take a few minutes to arrive. If you don't see it, check your spam folder. You can ask
              for another after a minute, and then only the newest one works.
            </p>
            {problem && (
              <p role="alert" className="mb-4 text-sm text-body-text">
                {PROBLEMS[problem]}
              </p>
            )}
            <div className="flex gap-3">
              <Button size="sm" disabled={busy || !canResend} onClick={() => void send(sentTo)}>
                {busy ? "Sending..." : "Send a new link"}
              </Button>
              <Button
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => {
                  setSentTo(null);
                  setProblem(null);
                }}
              >
                Use another address
              </Button>
            </div>
          </>
        ) : (
          <form onSubmit={submit}>
            <h1 className="text-xl font-semibold text-body-text mb-4">
              {link ? "Confirm Your Email" : "Sign In With Email"}
            </h1>
            <p className="text-muted-text mb-6">
              {link
                ? "Enter the address this link was sent to."
                : "Desirelines is invite only. Enter the address that was invited, and we'll email you a sign-in link."}
            </p>
            <label htmlFor={fieldId} className="block mb-1 text-sm text-body-text">
              Email address
            </label>
            <Input
              id={fieldId}
              type="email"
              autoComplete="email"
              required
              value={email}
              aria-invalid={problem === "address" || undefined}
              aria-describedby={problem ? problemId : undefined}
              onChange={(event) => setEmail(event.target.value)}
            />
            {problem && (
              <p id={problemId} role="alert" className="mt-2 text-sm text-body-text">
                {problem === "address" && !link
                  ? "Enter a valid email address."
                  : PROBLEMS[problem]}
              </p>
            )}
            <Button type="submit" size="sm" className="mt-4" disabled={busy}>
              {link ? "Continue" : busy ? "Sending..." : "Email me a link"}
            </Button>
          </form>
        )}
      </Panel>
    </div>
  );
}

export const Route = createFileRoute("/auth/email")({ component: AuthEmail });
