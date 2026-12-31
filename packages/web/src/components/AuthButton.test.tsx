import { describe, it, expect, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import AuthButton from "./AuthButton";
import { useAuth } from "../hooks/useAuth";
import { getConfig } from "../lib/config";

vi.mock("../hooks/useAuth", () => ({ useAuth: vi.fn() }));
vi.mock("@tanstack/react-router", () => ({
  Link: ({ children, to }: { children: React.ReactNode; to: string }) => (
    <a href={to}>{children}</a>
  ),
}));

function authState(overrides: Partial<ReturnType<typeof useAuth>>) {
  vi.mocked(useAuth).mockReturnValue({
    user: null,
    loading: false,
    error: null,
    signIn: vi.fn(),
    signOut: vi.fn(),
    ...overrides,
  });
}

describe("AuthButton", () => {
  it("shows a failed sign-in as the shared inline message", () => {
    authState({ error: new Error("Popup closed") });
    render(<AuthButton />);

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent("Popup closed");
    // InlineAlert's danger message, not a bare line of red text.
    expect(alert.className).toContain("bg-danger/10");
  });

  it("shows a failed sign-out the same way", () => {
    authState({
      user: { uid: "athlete" } as ReturnType<typeof useAuth>["user"],
      error: new Error("Network error"),
    });
    render(<AuthButton />);

    expect(screen.getByRole("button", { name: "Sign Out" })).toBeInTheDocument();
    expect(screen.queryByText(/revoking access/i)).not.toBeInTheDocument();
    expect(screen.getByRole("alert").className).toContain("bg-danger/10");
  });

  it("explains revocation before connecting without announcing an error", () => {
    authState({});
    render(<AuthButton />);
    expect(screen.getByRole("button", { name: "Connect with Strava" })).toHaveAccessibleDescription(
      /revoking access in strava deletes your desirelines account/i
    );
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Sign in with email" })).toHaveAttribute(
      "href",
      "/auth/email"
    );
  });

  it("leaves email sign-in out where it is off", () => {
    vi.mocked(getConfig).mockReturnValueOnce({ ...getConfig(), emailSignIn: false });
    authState({});
    render(<AuthButton />);
    expect(screen.getByRole("button", { name: "Connect with Strava" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Sign in with email" })).not.toBeInTheDocument();
  });
});
