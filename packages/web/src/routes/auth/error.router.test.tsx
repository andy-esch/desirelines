import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { RouterProvider } from "@tanstack/react-router";
import { expect, it, vi } from "vitest";
import { createAppRouter } from "../../router";

const signIn = vi.hoisted(() => vi.fn(async () => {}));
vi.mock("../../components/layout/Header", () => ({ default: () => null }));
vi.mock("../../components/layout/Footer", () => ({ Footer: () => null }));
vi.mock("../../components/AuthErrorBanner", () => ({ AuthErrorBanner: () => null }));
vi.mock("../../hooks/useAuth", () => ({
  useAuth: () => ({ user: null, loading: false, signIn }),
}));
vi.mock("../../contexts/ServiceContext", async () => {
  const { MockAuthService } = await import("../../services/auth/MockAuthService");
  const service = new MockAuthService();
  return { useAuthService: () => service };
});

function open(error: string) {
  window.history.replaceState(null, "", `/auth/error?error=${error}`);
  render(<RouterProvider router={createAppRouter()} />);
}

it("sends a moved account to email sign-in instead of back to Strava", async () => {
  open("sign_in_moved");
  const link = await screen.findByRole("link", { name: "Sign in with email" });
  expect(screen.queryByText("Sign-In Error")).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Try Again" })).not.toBeInTheDocument();
  expect(screen.queryByText(/revoking access/i)).not.toBeInTheDocument();
  await userEvent.click(link);
  expect(await screen.findByLabelText("Email address")).toBeInTheDocument();
});

it("offers Strava again after any other error", async () => {
  open("exchange_failed");
  await userEvent.click(await screen.findByRole("button", { name: "Try Again" }));
  expect(signIn).toHaveBeenCalledOnce();
});
