/**
 * Firebase Auth implementation of AuthService
 *
 * Wraps Firebase Auth SDK to provide a clean interface for the application.
 * All Firebase-specific code is contained here.
 */

import {
  beforeAuthStateChanged,
  isSignInWithEmailLink,
  sendSignInLinkToEmail,
  signInWithEmailLink,
  signInWithCustomToken,
  signOut as firebaseSignOut,
  onAuthStateChanged as firebaseOnAuthStateChanged,
  type User as FirebaseUser,
} from "firebase/auth";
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
  getCurrentUser(): User | null {
    const firebaseUser = auth.currentUser;
    if (!firebaseUser) return null;
    return toUser(firebaseUser);
  }

  async signIn(): Promise<void> {
    // The gateway first sends the tab to the canonical frontend /auth/start.
    window.location.href = `${import.meta.env.VITE_API_GATEWAY_URL}/auth/strava`;
    // Page navigates away — return a never-resolving promise to prevent callers from proceeding.
    return new Promise(() => {});
  }

  async signInWithToken(customToken: string): Promise<void> {
    const uid = consumeStravaIntent(customToken);
    await withoutReplacingSession(
      (next) => next.uid === uid,
      () => signInWithCustomToken(auth, customToken)
    );
  }

  async sendSignInLink(email: string): Promise<void> {
    await sendSignInLinkToEmail(auth, email, {
      url: `${window.location.origin}/auth/email`,
      handleCodeInApp: true,
    });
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
