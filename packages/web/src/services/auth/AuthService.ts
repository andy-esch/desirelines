/**
 * Authentication service interface
 *
 * Abstracts authentication provider (Firebase, etc.) from application code.
 * Implementations handle provider-specific details while exposing a clean API.
 */

export interface User {
  uid: string;
  email: string | null;
  displayName: string | null;
  photoURL?: string | null;
  /** Signed in by email, so app access must be confirmed before loading anything. */
  viaEmail?: boolean;
}

export interface AuthService {
  /**
   * Get currently authenticated user
   */
  getCurrentUser(): User | null;

  /**
   * Initiate sign-in with the configured provider.
   * For Strava OAuth, this redirects the browser — the returned promise never resolves.
   */
  signIn(): Promise<void>;

  /**
   * Complete sign-in using a Firebase custom token (from OAuth callback).
   */
  signInWithToken(customToken: string): Promise<void>;

  /**
   * Load the bot check that protects sendSignInLink. Call it early on the page that
   * sends links, so it has time to load, and nowhere else.
   */
  prepareSignInLink(): void;

  /**
   * Email a sign-in link that returns to this site's /auth/email.
   */
  sendSignInLink(email: string): Promise<void>;

  /** Whether a URL is an emailed sign-in link. */
  isSignInLink(url: string): boolean;

  /**
   * Complete sign-in from an emailed link. Rejects if someone is already signed in.
   */
  signInWithLink(email: string, link: string): Promise<void>;

  /**
   * Sign out current user
   */
  signOut(): Promise<void>;

  /**
   * Subscribe to auth state changes
   * @returns Unsubscribe function
   */
  onAuthStateChanged(callback: (user: User | null) => void): () => void;

  /**
   * Get ID token for current user (for API authentication).
   * Returns undefined if not authenticated.
   *
   * @param forceRefresh - When true, bypasses the token cache and requests a
   *   new token from the auth provider. Used by the 401 response interceptor
   *   to recover from stale tokens.
   */
  getIdToken(forceRefresh?: boolean): Promise<string | undefined>;

  /**
   * Wait for auth initialization to complete
   * Must be called before making authenticated API requests
   */
  waitForAuthReady(): Promise<void>;
}
