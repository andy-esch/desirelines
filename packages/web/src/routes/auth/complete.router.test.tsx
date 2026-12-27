import { StrictMode, useEffect } from "react";
import { act, render, screen } from "@testing-library/react";
import { RouterProvider } from "@tanstack/react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { logger } from "../../lib/logger";
import { createAppRouter } from "../../router";

// The real router, root layout and page transition: a remount of the callback page
// finds no token in the URL, so it only shows up with these in place.
const mocks = vi.hoisted(() => ({
  signInWithToken: vi.fn<(token: string) => Promise<void>>(),
  dashboardMounted: vi.fn(),
}));

vi.mock("../../pages/Dashboard", () => ({
  default: function Dashboard() {
    useEffect(() => {
      mocks.dashboardMounted();
    }, []);
    return <div>Dashboard</div>;
  },
}));
vi.mock("../../components/layout/Header", () => ({ default: () => null }));
vi.mock("../../components/layout/Footer", () => ({ Footer: () => null }));
vi.mock("../../components/AuthErrorBanner", () => ({ AuthErrorBanner: () => null }));
vi.mock("../../hooks/useAuth", () => ({
  useAuth: () => ({ user: null, loading: false, signIn: vi.fn() }),
}));
vi.mock("../../contexts/ServiceContext", () => ({
  useAuthService: () => ({ signInWithToken: mocks.signInWithToken }),
}));
vi.mock("../../contexts/ToastContext", () => ({ useToast: () => ({ showToast: vi.fn() }) }));

async function returnFromStrava(hash: string, strict = false) {
  window.history.replaceState(null, "", `/auth/complete${hash}`);
  const router = createAppRouter();
  const visited: string[] = [];
  router.subscribe("onBeforeNavigate", ({ toLocation }) => visited.push(toLocation.href));
  const app = <RouterProvider router={router} />;
  const view = render(strict ? <StrictMode>{app}</StrictMode> : app);
  return { router, visited, view };
}

// A repeated run navigates after the first one settles, so let the router go quiet.
const settle = () => act(async () => new Promise((resolve) => setTimeout(resolve, 100)));

describe("Strava callback in the app router", () => {
  beforeEach(() => vi.clearAllMocks());

  it.each([false, true])("goes home without an error (StrictMode: %s)", async (strict) => {
    mocks.signInWithToken.mockResolvedValue(undefined);
    const { router, visited, view } = await returnFromStrava("#token=abc", strict);
    expect(await screen.findByText("Dashboard")).toBeInTheDocument();
    await settle();
    expect(router.state.location.pathname).toBe("/");
    expect(visited.filter((href) => href.startsWith("/auth/error"))).toEqual([]);
    expect(mocks.signInWithToken).toHaveBeenCalledExactlyOnceWith("abc");
    if (!strict) expect(mocks.dashboardMounted).toHaveBeenCalledOnce();
    view.unmount();
  });

  it("keeps the reason when the sign-in is rejected", async () => {
    const logged = vi.spyOn(logger, "error").mockImplementation(() => {});
    mocks.signInWithToken.mockRejectedValue(new Error("rejected"));
    const { router, view } = await returnFromStrava("#token=abc");
    expect(await screen.findByText(/Couldn't complete sign-in/)).toBeInTheDocument();
    await settle();
    expect(router.state.location.search).toEqual({ error: "sign_in_failed" });
    expect(logged).toHaveBeenCalledExactlyOnceWith("Sign-in failed:", "rejected");
    logged.mockRestore();
    expect(mocks.signInWithToken).toHaveBeenCalledOnce();
    view.unmount();
  });

  it("reports a missing token", async () => {
    const { view } = await returnFromStrava("");
    expect(await screen.findByText(/Sign-in incomplete/)).toBeInTheDocument();
    expect(mocks.signInWithToken).not.toHaveBeenCalled();
    view.unmount();
  });
});
