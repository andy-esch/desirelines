/**
 * Firebase Auth implementation of AuthService
 *
 * Wraps Firebase Auth SDK to provide a clean interface for the application.
 * All Firebase-specific code is contained here.
 */

import {
  beforeAuthStateChanged,
  initializeRecaptchaConfig,
  isSignInWithEmailLink,
  sendSignInLinkToEmail,
  signInWithEmailLink,
  signInWithCustomToken,
  signOut as firebaseSignOut,
  onAuthStateChanged as firebaseOnAuthStateChanged,
  type User as FirebaseUser,
} from "firebase/auth";
import { FirebaseError } from "firebase/app";
import { getConfig } from "../../lib/config";
import { auth, waitForAuthReady as firebaseWaitForAuthReady } from "../../lib/firebase";
import type { AuthService, User } from "./AuthService";
import { forgetEmail, rememberEmail } from "./emailLink";
import { consumeStravaIntent } from "./stravaIntent";

/**
 * Convert Firebase User to our User interface
 */
function toUser(firebaseUser: FirebaseUser): User {
  return {
    uid: firebaseUser.uid,
    email: firebaseUser.email,
    displayName: firebaseUser.displayName,
    photoURL: firebaseUser.photoURL,
    // Firebase lists email links as "password". Strava sign-ins list no provider.
    viaEmail: firebaseUser.providerData.some(({ providerId }) => providerId === "password"),
  };
}

const SEND_TIMEOUT_MS = 20_000;

/** Reject if Firebase never answers, which happens when part of reCAPTCHA is blocked. */
async function withTimeout(work: Promise<void>): Promise<void> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const expired = new Promise<never>((_, reject) => {
    timer = setTimeout(
      () => reject(new FirebaseError("auth/timeout", "No answer")),
      SEND_TIMEOUT_MS
    );
  });
  try {
    await Promise.race([work, expired]);
  } finally {
    clearTimeout(timer);
  }
}

/** Run a sign-in that must start signed out and end as the expected account. */
async function withoutReplacingSession(
  expected: (next: FirebaseUser) => boolean,
  signIn: () => Promise<unknown>
): Promise<void> {
  await firebaseWaitForAuthReady();
  if (auth.currentUser) throw new Error("Already signed in");

  // Recheck the session visible in this tab when Firebase applies the exchange.
  const unsubscribe = beforeAuthStateChanged(auth, (next) => {
    if (next && (auth.currentUser || !expected(next))) {
      throw new Error("Account changed during sign-in");
    }
  });
  try {
    await signIn();
  } finally {
    unsubscribe();
  }
}

export class FirebaseAuthService implements AuthService {
  private botCheck: Promise<void> | null = null;

  getCurrentUser(): User | null {
    const firebaseUser = auth.currentUser;
    if (!firebaseUser) return null;
    return toUser(firebaseUser);
  }

  async signIn(): Promise<void> {
    // The gateway first sends the tab to the canonical frontend /auth/start.
    window.location.href = `${import.meta.env.VITE_API_GATEWAY_URL}/auth/strava`;
    // The page navigates away, so callers must not proceed. If the browser's Back button
    // restores it as it was, settle, or the sign-in button stays disabled.
    return new Promise((resolve) => {
      window.addEventListener("pageshow", () => resolve(), { once: true });
    });
  }

  async signInWithToken(customToken: string): Promise<void> {
    const uid = consumeStravaIntent(customToken);
    await withoutReplacingSession(
      (next) => next.uid === uid,
      () => signInWithCustomToken(auth, customToken)
    );
  }

  prepareSignInLink(): void {
    void this.loadBotCheck();
  }

  /**
   * Tell the SDK whether the project uses the bot check, so that the first request
   * carries a token. Without this, Firebase's AUDIT mode records everyone as having none.
   */
  private loadBotCheck(): Promise<void> {
    if (getConfig().emulators.enabled) return Promise.resolve();
    // It rejects where the check is off. Send anyway: if a token turns out to be
    // needed, the server says so and the SDK gets one.
    this.botCheck ??= initializeRecaptchaConfig(auth).catch(() => {
      this.botCheck = null;
    });
    return this.botCheck;
  }

  async sendSignInLink(email: string): Promise<void> {
    await withTimeout(
      this.loadBotCheck().then(() =>
        sendSignInLinkToEmail(auth, email, {
          url: `${window.location.origin}/auth/email`,
          handleCodeInApp: true,
        })
      )
    );
    rememberEmail(email);
  }

  isSignInLink(url: string): boolean {
    return isSignInWithEmailLink(auth, url);
  }

  async signInWithLink(email: string, link: string): Promise<void> {
    await withoutReplacingSession(
      (next) => next.email?.toLowerCase() === email.toLowerCase(),
      () => signInWithEmailLink(auth, email, link)
    );
    forgetEmail();
  }

  async signOut(): Promise<void> {
    await firebaseSignOut(auth);
  }

  onAuthStateChanged(callback: (user: User | null) => void): () => void {
    return firebaseOnAuthStateChanged(auth, (firebaseUser) => {
      if (!firebaseUser) {
        callback(null);
        return;
      }
      callback(toUser(firebaseUser));
    });
  }

  /** {@inheritDoc AuthService.getIdToken} */
  async getIdToken(forceRefresh?: boolean): Promise<string | undefined> {
    const user = auth.currentUser;
    if (!user) return undefined;
    return await user.getIdToken(forceRefresh);
  }

  async waitForAuthReady(): Promise<void> {
    await firebaseWaitForAuthReady();
  }
}
