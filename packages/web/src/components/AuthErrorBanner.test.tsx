import { describe, it, expect, vi, afterEach } from "vitest";
import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createAuthError } from "../api/errors";
import { AuthErrorBanner } from "./AuthErrorBanner";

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

describe("AuthErrorBanner", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("renders nothing when the query cache has no errors", () => {
    const queryClient = createTestClient();
    const { container } = render(
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner />
      </QueryClientProvider>
    );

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

    const { container } = render(
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner />
      </QueryClientProvider>
    );

    expect(container).toBeEmptyDOMElement();
  });

  it("appears when a query fails with a 401 auth error and offers reload", async () => {
    const user = userEvent.setup();
    const onReload = vi.fn();
    const queryClient = createTestClient();

    render(
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner onReload={onReload} />
      </QueryClientProvider>
    );

    expect(screen.queryByRole("alert")).not.toBeInTheDocument();

    await act(async () => {
      await seedFailedQuery(queryClient, ["activities"], createAuthError(401));
    });

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent("Your session has expired and data cannot be loaded.");

    const reloadButton = screen.getByRole("button", { name: "Reload page" });
    await user.click(reloadButton);
    expect(onReload).toHaveBeenCalledOnce();
  });

  it("reloads window.location by default when Reload page is clicked", async () => {
    const user = userEvent.setup();
    const reloadMock = vi.fn();
    vi.stubGlobal("location", { ...window.location, reload: reloadMock });

    const queryClient = createTestClient();
    await seedFailedQuery(queryClient, ["activities"], createAuthError(401));

    render(
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner />
      </QueryClientProvider>
    );

    await user.click(screen.getByRole("button", { name: "Reload page" }));
    expect(reloadMock).toHaveBeenCalledOnce();

    vi.unstubAllGlobals();
  });

  it("shows access-denied copy without a reload CTA when a query fails with 403", async () => {
    const queryClient = createTestClient();
    await seedFailedQuery(queryClient, ["activities"], createAuthError(403));

    render(
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner />
      </QueryClientProvider>
    );

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent(
      "Access denied. Your account is not authorized to load this data."
    );
    expect(alert).not.toHaveTextContent("session has expired");
    expect(screen.queryByRole("button", { name: "Reload page" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Dismiss" })).toBeInTheDocument();
  });

  it("stays dismissed across unrelated query cache events and re-appears on a newer auth failure", async () => {
    const user = userEvent.setup();
    const queryClient = createTestClient();
    let now = 1_000;
    vi.spyOn(Date, "now").mockImplementation(() => now);

    await seedFailedQuery(queryClient, ["activities"], createAuthError(401));

    render(
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner />
      </QueryClientProvider>
    );

    expect(screen.getByRole("alert")).toBeInTheDocument();

    // Dismiss the banner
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

  it("clears automatically once all auth-errored queries recover", async () => {
    const queryClient = createTestClient();
    await seedFailedQuery(queryClient, ["activities"], createAuthError(401));

    render(
      <QueryClientProvider client={queryClient}>
        <AuthErrorBanner />
      </QueryClientProvider>
    );
    expect(screen.getByRole("alert")).toBeInTheDocument();

    await act(async () => {
      queryClient.setQueryData(["activities"], []);
    });
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });
});
