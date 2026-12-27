/**
 * Auth Context Provider
 *
 * Single source of truth for authentication state. Maintains one
 * onAuthStateChanged subscription instead of per-component subscriptions.
 *
 * - No user (null) → Unauthenticated mode (localStorage for config)
 * - With user → Authenticated mode (Firestore for config, API with auth token)
 *
 * An email login isn't a user until the server confirms its access. Until then
 * `user` is null, `loading` stays true and AdmissionContext says why, so nothing queries,
 * listens or saves for it.
 */

import React, { createContext, useState, useEffect, useCallback, useMemo, useRef } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useAuthService } from "./ServiceContext";
import { useToast } from "./ToastContext";
import type { User } from "../services/auth/AuthService";
import { configureClientAuth } from "../api/client";
import { requestAdmission, type AdmissionDenial } from "../api/identity";
import { logger } from "../lib/logger";

export type { User };

/** An email login whose access isn't confirmed. */
export interface PendingAdmission {
  user: User;
  state: "checking" | "unavailable" | AdmissionDenial;
  /** Ask the server again. */
  retry: () => void;
}

export interface AuthState {
  user: User | null;
  loading: boolean;
  error: Error | null;
  signIn: () => Promise<void>;
  signOut: () => Promise<void>;
}

export const AuthContext = createContext<AuthState | null>(null);

/** Null unless someone is signed in by email without confirmed access. */
export const AdmissionContext = createContext<PendingAdmission | null>(null);

/**
 * Shallow-compare two User objects by value.
 * Firebase's onAuthStateChanged fires with a new object reference on every
 * callback (including token refreshes), even when the user hasn't changed.
 * Without this, every callback would propagate a new reference through context
 * and re-render all consumers.
 */
function usersEqual(a: User | null, b: User | null): boolean {
  if (a === b) return true;
  if (a === null || b === null) return false;
  return (
    a.uid === b.uid &&
    a.email === b.email &&
    a.displayName === b.displayName &&
    a.photoURL === b.photoURL
  );
}

export function AuthProvider({ children }: { children: React.ReactNode }) {
  const authService = useAuthService();
  const queryClient = useQueryClient();
  const { showToast } = useToast();
  const [user, setUser] = useState<User | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<Error | null>(null);
  const [admission, setAdmission] = useState<PendingAdmission | null>(null);
  const previousUidRef = useRef<string | null>(null);

  // Configure API client auth interceptor.
  // useEffect is sufficient here since configureClientAuth only registers an
  // axios interceptor (no DOM measurement). The interceptor itself waits for
  // auth readiness via waitForAuthReady(), so requests made before configuration
  // completes will be handled gracefully once the interceptor is registered.
  useEffect(() => {
    configureClientAuth(authService);
  }, [authService]);

  useEffect(() => {
    // The email login being checked or already admitted, and its request.
    let check: { uid: string; request: AbortController } | null = null;
    const cancelCheck = () => {
      check?.request.abort();
      check = null;
    };
    const checkAdmission = (candidate: User) => {
      cancelCheck();
      const request = new AbortController();
      check = { uid: candidate.uid, request };
      const retry = () => checkAdmission(candidate);
      // An answer that arrives after the session changed belongs to someone else.
      const settle = (state: PendingAdmission["state"] | null) => {
        if (request.signal.aborted) return;
        setAdmission(state && { user: candidate, state, retry });
        if (!state) setUser(candidate);
      };
      setUser(null);
      settle("checking");
      requestAdmission(request.signal).then(settle, () => settle("unavailable"));
    };

    const unsubscribe = authService.onAuthStateChanged((newUser) => {
      const prevUid = previousUidRef.current;
      const nextUid = newUser?.uid ?? null;
      previousUidRef.current = nextUid;
      // Evict all cached queries and errors (including 401/403 failures watched
      // by AuthErrorBanner) when a signed-in session ends or switches accounts,
      // before React commits the new user state.
      if (prevUid !== null && prevUid !== nextUid) {
        queryClient.clear();
      }
      setLoading(false);
      if (newUser?.viaEmail) {
        if (check?.uid !== newUser.uid) checkAdmission(newUser);
        return;
      }
      cancelCheck();
      setAdmission(null);
      setUser((prev) => (usersEqual(prev, newUser) ? prev : newUser));
    });
    return () => {
      unsubscribe();
      cancelCheck();
    };
  }, [authService, queryClient]);

  const signIn = useCallback(async () => {
    try {
      setError(null);
      await authService.signIn();
    } catch (err) {
      const error = err instanceof Error ? err : new Error("Sign in failed");
      logger.error("Sign in error:", error);
      setError(error);
      throw error;
    }
  }, [authService]);

  const signOut = useCallback(async () => {
    try {
      setError(null);
      await authService.signOut();
    } catch (err) {
      const error = err instanceof Error ? err : new Error("Sign out failed");
      logger.error("Sign out error:", error);
      setError(error);
      throw error;
    }
    showToast("Signed out");
  }, [authService, showToast]);

  const value = useMemo(
    () => ({
      user,
      loading: loading || admission !== null,
      error,
      signIn,
      signOut,
    }),
    [user, loading, admission, error, signIn, signOut]
  );

  return (
    <AuthContext.Provider value={value}>
      <AdmissionContext.Provider value={admission}>{children}</AdmissionContext.Provider>
    </AuthContext.Provider>
  );
}

/**
 * Test auth provider - provides static auth state for tests.
 * Defaults to unauthenticated (user: null, loading: false).
 */
export function TestAuthProvider({
  children,
  user = null,
  loading = false,
  error = null,
  signIn,
  signOut,
}: {
  children: React.ReactNode;
  user?: User | null;
  loading?: boolean;
  error?: Error | null;
  signIn?: () => Promise<void>;
  signOut?: () => Promise<void>;
}) {
  const value = useMemo(
    () => ({
      user,
      loading,
      error,
      signIn: signIn ?? (async () => {}),
      signOut: signOut ?? (async () => {}),
    }),
    [user, loading, error, signIn, signOut]
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}
