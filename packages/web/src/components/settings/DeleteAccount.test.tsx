import { beforeEach, describe, expect, it, vi } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ToastProvider } from "../../contexts/ToastContext";
import { UserConfigContext } from "../../contexts/UserConfigProvider";
import { renderWithRouter } from "../../test/renderWithRouter";
import { DeleteAccount } from "./DeleteAccount";

const { requestAccountDeletion, signOut } = vi.hoisted(() => ({
  requestAccountDeletion: vi.fn(),
  signOut: vi.fn(),
}));
vi.mock("../../api/identity", () => ({ requestAccountDeletion }));
vi.mock("../../contexts/ServiceContext", () => ({ useAuthService: () => ({ signOut }) }));

async function openConfirmation() {
  const user = userEvent.setup();
  const { router } = await renderWithRouter(<DeleteAccount uid="app-user" />, {
    route: "/settings",
    wrapper: ToastProvider,
  });
  await user.click(screen.getByRole("button", { name: "Delete my account" }));
  return { user, router };
}

describe("DeleteAccount", () => {
  beforeEach(() => {
    requestAccountDeletion.mockReset();
    signOut.mockReset().mockResolvedValue(undefined);
  });

  it("asks first, focusing the safe choice, and can be cancelled", async () => {
    const { user } = await openConfirmation();
    expect(screen.getByText(/can't be undone/)).toBeInTheDocument();
    const keep = screen.getByRole("button", { name: "Keep my account" });
    expect(keep).toHaveFocus();
    await user.click(keep);
    expect(screen.getByRole("button", { name: "Delete my account" })).toBeInTheDocument();
    expect(requestAccountDeletion).not.toHaveBeenCalled();
  });

  it("signs out and moves to the confirmation page", async () => {
    requestAccountDeletion.mockResolvedValue(null);
    const { user, router } = await openConfirmation();
    await user.click(screen.getByRole("button", { name: "Permanently delete" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/auth/deleted"));
    expect(requestAccountDeletion).toHaveBeenCalledExactlyOnceWith("app-user");
    expect(signOut).toHaveBeenCalledOnce();
  });

  it("sends an old session to sign in again", async () => {
    requestAccountDeletion.mockResolvedValue("sign_in");
    const { user, router } = await openConfirmation();
    await user.click(screen.getByRole("button", { name: "Permanently delete" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("sign in again first");
    expect(signOut).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Sign in again" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/auth/email"));
    expect(signOut).toHaveBeenCalledOnce();
  });

  it.each([
    ["connected", "Strava settings"],
    ["review", "can't delete this account automatically"],
    ["off", "isn't available yet"],
    ["limited", "Too many attempts"],
    ["unfinished", "couldn't confirm"],
  ])("keeps the session and allows a retry after %s", async (problem, message) => {
    requestAccountDeletion.mockResolvedValueOnce(problem).mockResolvedValueOnce(null);
    const { user, router } = await openConfirmation();
    await user.click(screen.getByRole("button", { name: "Permanently delete" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(signOut).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Permanently delete" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/auth/deleted"));
  });

  it("says so when signing out fails", async () => {
    requestAccountDeletion.mockResolvedValue(null);
    signOut.mockRejectedValueOnce(new Error("offline"));
    const { user, router } = await openConfirmation();
    await user.click(screen.getByRole("button", { name: "Permanently delete" }));
    expect(await screen.findByText(/couldn't sign you out/)).toBeInTheDocument();
    expect(screen.getByText(/^Your account is being deleted/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Keep my account" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Sign out" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/auth/deleted"));
  });

  it("keeps focus and ignores more clicks while it waits", async () => {
    let answer!: (problem: string) => void;
    requestAccountDeletion.mockReturnValue(new Promise((resolve) => (answer = resolve)));
    const { user } = await openConfirmation();
    await user.click(screen.getByRole("button", { name: "Permanently delete" }));
    const waiting = screen.getByRole("button", { name: "Deleting..." });
    await user.click(waiting);
    expect(waiting).toHaveFocus();
    expect(requestAccountDeletion).toHaveBeenCalledOnce();
    answer("limited");
    expect(await screen.findByRole("button", { name: "Permanently delete" })).toHaveFocus();
  });

  it.each([
    ["limited", 1],
    ["unfinished", 0],
  ])("pauses settings sync while access may be ending, then %s", async (problem, resumed) => {
    let answer!: (problem: string) => void;
    requestAccountDeletion.mockReturnValue(new Promise((resolve) => (answer = resolve)));
    const resume = vi.fn();
    const pauseSync = vi.fn(() => resume);
    const user = userEvent.setup();
    await renderWithRouter(
      <UserConfigContext.Provider value={{ adapter: null, liveError: null, pauseSync }}>
        <DeleteAccount uid="app-user" />
      </UserConfigContext.Provider>,
      { wrapper: ToastProvider }
    );
    await user.click(screen.getByRole("button", { name: "Delete my account" }));
    expect(pauseSync).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Permanently delete" }));
    expect(pauseSync).toHaveBeenCalledOnce();
    answer(problem);
    await screen.findByRole("alert");
    expect(resume).toHaveBeenCalledTimes(resumed);
    await user.click(screen.getByRole("button", { name: "Keep my account" }));
    expect(resume).toHaveBeenCalledOnce();
  });
});
