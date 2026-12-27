import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import React, { useRef } from "react";
import { renderHook, act, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createAuthError } from "../api/errors";
import { AuthProvider, AuthContext, TestAuthProvider } from "./AuthContext";
import { TestServiceProvider } from "./ServiceContext";
import { ToastProvider } from "./ToastContext";
import { MockAuthService } from "../services/auth/MockAuthService";

// Mock the API client — AuthProvider calls configureClientAuth on mount
vi.mock("../api/client", () => ({
  configureClientAuth: vi.fn(),
}));
const requestAdmission = vi.hoisted(() => vi.fn<() => Promise<string | null>>());
vi.mock("../api/identity", () => ({ requestAdmission }));

// Silence logger during tests
vi.mock("../lib/logger", () => ({
  logger: { debug: vi.fn(), info: vi.fn(), warn: vi.fn(), error: vi.fn() },
}));

function useAuthContext() {
  const ctx = React.useContext(AuthContext);
  if (!ctx) throw new Error("No AuthContext");
  return ctx;
}

describe("AuthProvider", () => {
  let mockAuthService: MockAuthService;
  let queryClient: QueryClient;

  function createWrapper(authService: MockAuthService) {
    return ({ children }: { children: React.ReactNode }) => (
      <QueryClientProvider client={queryClient}>
        <TestServiceProvider authService={authService}>
          <ToastProvider>
            <AuthProvider>{children}</AuthProvider>
          </ToastProvider>
        </TestServiceProvider>
      </QueryClientProvider>
    );
  }

  beforeEach(() => {
    vi.clearAllMocks();
    mockAuthService = new MockAuthService();
    queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
  });

  afterEach(() => {
    queryClient.clear();
  });

  it("starts in loading state", () => {
    // Prevent immediate auth callback by using a service that doesn't auto-fire
    const lazyAuth = new MockAuthService();
    // Override onAuthStateChanged to not call back immediately
    lazyAuth.onAuthStateChanged = vi.fn().mockReturnValue(() => {});

    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(lazyAuth),
    });

    expect(result.current.loading).toBe(true);
    expect(result.current.user).toBeNull();
  });

  // Hooks treat "no user, not loading" as a guest and would load demo data and settings.
  it.each([null, "NOT_INVITED"])(
    "keeps loading until an email login is admitted",
    async (denial) => {
      let answer!: (denial: string | null) => void;
      requestAdmission.mockReturnValue(new Promise((resolve) => (answer = resolve)));
      const user = MockAuthService.createMockUser({ viaEmail: true });
      const { result } = renderHook(() => useAuthContext(), {
        wrapper: createWrapper(new MockAuthService(user)),
      });
      expect(result.current).toMatchObject({ user: null, loading: true });
      await act(async () => answer(denial));
      expect(result.current).toMatchObject(
        denial ? { user: null, loading: true } : { user, loading: false }
      );
    }
  );

  it("resolves to unauthenticated when no user", async () => {
    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });

    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });

    expect(result.current.user).toBeNull();
    expect(result.current.error).toBeNull();
  });

  it("provides user when authenticated", async () => {
    const user = MockAuthService.createMockUser({ uid: "u1", displayName: "Alice" });
    mockAuthService = new MockAuthService(user);

    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });

    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });

    expect(result.current.user).toEqual(user);
  });

  it("signIn delegates to auth service", async () => {
    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });

    await waitFor(() => expect(result.current.loading).toBe(false));

    await act(async () => {
      await result.current.signIn();
    });

    expect(result.current.user).not.toBeNull();
    expect(result.current.user?.uid).toBe("test-user-123");
  });

  it("signOut clears the user", async () => {
    mockAuthService = new MockAuthService(MockAuthService.createMockUser());

    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });

    await waitFor(() => expect(result.current.user).not.toBeNull());

    await act(async () => {
      await result.current.signOut();
    });

    expect(result.current.user).toBeNull();
  });

  it("sets error on signIn failure", async () => {
    mockAuthService.signIn = vi.fn().mockRejectedValue(new Error("Auth failed"));

    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });

    await waitFor(() => expect(result.current.loading).toBe(false));

    // signIn re-throws — catch it so the test doesn't fail
    await act(async () => {
      try {
        await result.current.signIn();
      } catch {
        // expected
      }
    });

    expect(result.current.error?.message).toBe("Auth failed");
  });

  it("does not re-render when user reference changes but values are equal", async () => {
    const user1 = MockAuthService.createMockUser({ uid: "u1" });
    mockAuthService = new MockAuthService(user1);

    function CountingHook() {
      const renderCount = useRef(0);
      renderCount.current++;
      return { ...useAuthContext(), renderCount };
    }

    const { result } = renderHook(() => CountingHook(), {
      wrapper: createWrapper(mockAuthService),
    });

    await waitFor(() => expect(result.current.loading).toBe(false));
    const countAfterInit = result.current.renderCount.current;

    // Set a new object with the same values — should not cause re-render
    act(() => {
      mockAuthService.setCurrentUser({ ...user1 });
    });

    expect(result.current.renderCount.current).toBe(countAfterInit);
  });

  it("clears cached queries and auth errors on signOut", async () => {
    mockAuthService = new MockAuthService(MockAuthService.createMockUser({ uid: "alice" }));
    queryClient.setQueryData(["activities", "alice"], [{ id: 1 }]);
    await queryClient
      .fetchQuery({
        queryKey: ["metrics", "alice"],
        queryFn: () => Promise.reject(createAuthError(401)),
      })
      .catch(() => {});

    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });

    await waitFor(() => expect(result.current.user?.uid).toBe("alice"));
    expect(queryClient.getQueryCache().getAll()).toHaveLength(2);

    await act(async () => {
      await result.current.signOut();
    });

    expect(result.current.user).toBeNull();
    expect(queryClient.getQueryCache().getAll()).toHaveLength(0);
  });

  it("clears the query cache on external sign-out and direct account switch", async () => {
    mockAuthService = new MockAuthService(MockAuthService.createMockUser({ uid: "alice" }));
    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });
    await waitFor(() => expect(result.current.user?.uid).toBe("alice"));

    // Direct account switch (alice -> bob) clears alice's cached queries
    queryClient.setQueryData(["activities", "alice"], [{ id: 1 }]);
    act(() => {
      mockAuthService.setCurrentUser(MockAuthService.createMockUser({ uid: "bob" }));
    });
    await waitFor(() => expect(result.current.user?.uid).toBe("bob"));
    expect(queryClient.getQueryCache().getAll()).toHaveLength(0);

    // External sign-out (e.g., another tab or revoked session) clears bob's cached queries
    queryClient.setQueryData(["activities", "bob"], [{ id: 2 }]);
    act(() => {
      mockAuthService.setCurrentUser(null);
    });
    await waitFor(() => expect(result.current.user).toBeNull());
    expect(queryClient.getQueryCache().getAll()).toHaveLength(0);
  });

  it("preserves the query cache on token refresh, initial sign-in, and failed signOut", async () => {
    // Initial sign-in (null -> alice) preserves pre-existing public/demo queries
    queryClient.setQueryData(["sportConfig"], { version: 1 });
    const { result } = renderHook(() => useAuthContext(), {
      wrapper: createWrapper(mockAuthService),
    });
    await waitFor(() => expect(result.current.loading).toBe(false));

    await act(async () => {
      await result.current.signIn();
    });
    expect(queryClient.getQueryData(["sportConfig"])).toEqual({ version: 1 });

    // Same-uid auth emission (e.g., token refresh or displayName update) preserves cache
    queryClient.setQueryData(["activities", "test-user-123"], [{ id: 1 }]);
    act(() => {
      mockAuthService.setCurrentUser(
        MockAuthService.createMockUser({ uid: "test-user-123", displayName: "Updated Name" })
      );
    });
    expect(queryClient.getQueryData(["activities", "test-user-123"])).toEqual([{ id: 1 }]);

    // Failed signOut leaves cache intact and surfaces the error
    mockAuthService.signOut = vi.fn().mockRejectedValue(new Error("Sign out failed"));
    await act(async () => {
      await result.current.signOut().catch(() => {});
    });
    expect(result.current.error?.message).toBe("Sign out failed");
    expect(queryClient.getQueryData(["activities", "test-user-123"])).toEqual([{ id: 1 }]);
  });
});

describe("TestAuthProvider", () => {
  it("provides static auth state for tests", () => {
    const user = MockAuthService.createMockUser({ uid: "test-1" });
    const { result } = renderHook(() => useAuthContext(), {
      wrapper: ({ children }) => (
        <TestAuthProvider user={user} loading={false}>
          {children}
        </TestAuthProvider>
      ),
    });

    expect(result.current.user).toEqual(user);
    expect(result.current.loading).toBe(false);
  });

  it("defaults to unauthenticated", () => {
    const { result } = renderHook(() => useAuthContext(), {
      wrapper: ({ children }) => <TestAuthProvider>{children}</TestAuthProvider>,
    });

    expect(result.current.user).toBeNull();
    expect(result.current.loading).toBe(false);
  });
});
