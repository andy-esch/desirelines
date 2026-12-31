import { describe, it, expect, vi, afterEach } from "vitest";
import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createAuthError } from "../api/errors";
import { TestAuthProvider, type User } from "../contexts/AuthContext";
import { AuthErrorBanner } from "./AuthErrorBanner";

const SIGNED_IN_USER: User = {
  uid: "user-123",
  email: "athlete@example.com",
  displayName: "Athlete",
  photoURL: null,
};

function createTestClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  });
}

async function seedFailedQuery(
  queryClient: QueryClient,
  queryKey: readonly unknown[],
  error: Error
) {
  await queryClient
    .fetchQuery({
      queryKey,
      queryFn: () => Promise.reject(error),
    })
    .catch(() => {});
}

function renderBanner(
  queryClient: QueryClient,
  user: User | null = SIGNED_IN_USER,
  signOut: () => Promise<void> = async () => {}
) {
  return render(
    <TestAuthProvider user={user} signOut={signOut}>
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner />
      </QueryClientProvider>
    </TestAuthProvider>
  );
}

describe("AuthErrorBanner", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("renders nothing when the query cache has no errors", () => {
    const queryClient = createTestClient();
    const { container } = renderBanner(queryClient);

    expect(container).toBeEmptyDOMElement();
  });

  it("renders nothing when signed out even if an auth error remains in the query cache", async () => {
    const queryClient = createTestClient();
    await seedFailedQuery(queryClient, ["activities"], createAuthError(401));

    const { container } = renderBanner(queryClient, null);
    expect(container).toBeEmptyDOMElement();
  });

  it("renders nothing for non-auth errors (including plain Errors with matching text)", async () => {
    const queryClient = createTestClient();
    await seedFailedQuery(queryClient, ["network"], new Error("Network failure"));
    await seedFailedQuery(
      queryClient,
      ["plain"],
      new Error("Access denied. Please sign in with an authorized account.")
    );

    const { container } = renderBanner(queryClient);
    expect(container).toBeEmptyDOMElement();
  });

  it("appears when a query fails with a 401 auth error and reloads on click", async () => {
    const user = userEvent.setup();
    const reloadMock = vi.fn();
    vi.stubGlobal("location", { ...window.location, reload: reloadMock });
    const queryClient = createTestClient();

    renderBanner(queryClient);
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();

    await act(async () => {
      await seedFailedQuery(queryClient, ["activities"], createAuthError(401));
    });

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent("Your session has expired and data cannot be loaded.");

    await user.click(screen.getByRole("button", { name: "Reload page" }));
    expect(reloadMock).toHaveBeenCalledOnce();
  });

  it("defaults untagged createAuthError() errors to the session-expired banner", async () => {
    const queryClient = createTestClient();
    await seedFailedQuery(queryClient, ["activities"], createAuthError());

    renderBanner(queryClient);

    expect(screen.getByRole("alert")).toHaveTextContent(
      "Your session has expired and data cannot be loaded."
    );
    expect(screen.getByRole("button", { name: "Reload page" })).toBeInTheDocument();
  });

  it("offers sign out, not a reload, when a query fails with 403", async () => {
    const queryClient = createTestClient();
    await seedFailedQuery(queryClient, ["activities"], createAuthError(403));

    const signOut = vi.fn(async () => {});
    renderBanner(queryClient, SIGNED_IN_USER, signOut);

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent(
      "This sign-in no longer has access. Sign out, then sign in again."
    );
    expect(alert).not.toHaveTextContent("session has expired");
    expect(screen.queryByRole("button", { name: "Reload page" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Dismiss" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(signOut).toHaveBeenCalledOnce();
  });

  it("stays dismissed across unrelated query cache events and re-appears on a newer auth failure", async () => {
    const user = userEvent.setup();
    const queryClient = createTestClient();
    let now = 1_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);

    await seedFailedQuery(queryClient, ["activities"], createAuthError(401));
    renderBanner(queryClient);
    expect(screen.getByRole("alert")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();

    // Unrelated query activity must NOT pop the dismissed banner back up
    now = 2_000;
    await act(async () => {
      queryClient.setQueryData(["other"], { ok: true });
      await seedFailedQuery(queryClient, ["unrelated-500"], new Error("Server error"));
    });
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();

    // A genuinely new auth failure re-surfaces the banner
    now = 3_000;
    await act(async () => {
      await seedFailedQuery(queryClient, ["metrics"], createAuthError(401));
    });
    expect(screen.getByRole("alert")).toBeInTheDocument();
  });

  it("clears automatically on recovery and resets dismissal for future failures", async () => {
    const user = userEvent.setup();
    const queryClient = createTestClient();
    vi.spyOn(Date, "now").mockReturnValue(5_000);

    await seedFailedQuery(queryClient, ["activities"], createAuthError(401));
    renderBanner(queryClient);

    await user.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();

    // Query recovers — clears error and resets dismissal
    await act(async () => {
      queryClient.setQueryData(["activities"], []);
    });

    // A subsequent auth failure even at the same frozen timestamp re-appears
    await act(async () => {
      await seedFailedQuery(queryClient, ["activities"], createAuthError(401));
    });
    expect(screen.getByRole("alert")).toBeInTheDocument();
  });
});
