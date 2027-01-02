import { StrictMode, useEffect } from "react";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { FirebaseError } from "firebase/app";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { AdmissionDenial, SignInLinkProblem } from "../../api/identity";
import { AuthProvider } from "../../contexts/AuthContext";
import { TestServiceProvider } from "../../contexts/ServiceContext";
import { ToastProvider } from "../../contexts/ToastContext";
import { UserConfigProvider } from "../../contexts/UserConfigProvider";
import { useAuth } from "../../hooks/useAuth";
import { createAppRouter } from "../../router";
import { MockAuthService } from "../../services/auth/MockAuthService";
import { MockDatabaseService } from "../../services/database/MockDatabaseService";
import { rememberedEmail, rememberEmail } from "../../services/auth/emailLink";

// The real router, root layout and auth provider, so these cover what a person sees
// and whether any page mounts before access is confirmed.
const mocks = vi.hoisted(() => ({
  admission: vi.fn<(signal: AbortSignal) => Promise<AdmissionDenial | null>>(),
  send: vi.fn<(email: string) => Promise<SignInLinkProblem | null>>(),
  pageSaw: vi.fn<(uid: string | null) => void>(),
}));
vi.mock("../../api/identity", () => ({
  requestAdmission: mocks.admission,
  requestSignInLink: mocks.send,
}));
vi.mock("../../api/client", () => ({ configureClientAuth: vi.fn() }));
vi.mock("../../lib/logger", () => ({
  logger: { debug: vi.fn(), info: vi.fn(), warn: vi.fn(), error: vi.fn() },
}));
vi.mock("../../pages/Dashboard", () => ({
  default: function Dashboard() {
    const { user, loading } = useAuth();
    useEffect(() => {
      if (!loading) mocks.pageSaw(user?.uid ?? null);
    }, [user, loading]);
    return <div>Dashboard</div>;
  },
}));
vi.mock("../../components/layout/Header", () => ({ default: () => null }));
vi.mock("../../components/layout/Footer", () => ({ Footer: () => null }));
vi.mock("../../components/AuthErrorBanner", () => ({ AuthErrorBanner: () => null }));

const LINK = "/auth/email?mode=signIn&oobCode=code&apiKey=key";
const emailUser = (uid = "email-user") =>
  MockAuthService.createMockUser({ uid, email: `${uid}@example.com`, viaEmail: true });

function open(path: string, service = new MockAuthService(), strict = false) {
  window.history.replaceState(null, "", path);
  const router = createAppRouter();
  const database = new MockDatabaseService();
  const listen = vi.spyOn(database, "subscribeToDocument");
  const read = vi.spyOn(database, "getDocument");
  const app = (
    <QueryClientProvider client={new QueryClient()}>
      <TestServiceProvider authService={service} databaseService={database}>
        <ToastProvider>
          <AuthProvider>
            <UserConfigProvider>
              <RouterProvider router={router} />
            </UserConfigProvider>
          </AuthProvider>
        </ToastProvider>
      </TestServiceProvider>
    </QueryClientProvider>
  );
  render(strict ? <StrictMode>{app}</StrictMode> : app);
  return { router, service, listen, read };
}

/** An admission answer the test gives when it chooses. */
function pendingAnswer() {
  let answer!: (denial: AdmissionDenial | null) => void;
  mocks.admission.mockImplementationOnce(() => new Promise((resolve) => (answer = resolve)));
  return (denial: AdmissionDenial | null) => act(async () => answer(denial));
}

describe("email sign-in", () => {
  beforeEach(() => {
    localStorage.clear();
    mocks.admission.mockReset().mockResolvedValue(null);
    mocks.send.mockReset().mockResolvedValue(null);
    mocks.pageSaw.mockReset();
  });
  afterEach(() => vi.useRealTimers());

  it("sends a link, resends it and lets the person change the address", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const click = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    open("/auth/email");
    await click.type(await screen.findByLabelText("Email address"), " new@example.com ");
    await click.click(screen.getByRole("button", { name: "Email me a link" }));
    // It never confirms that the address has access.
    expect(await screen.findByText(/If new@example.com has access/)).toHaveTextContent(
      "check your spam folder"
    );
    expect(rememberedEmail()).toBe("new@example.com");
    const again = screen.getByRole("button", { name: "Send a new link" });
    expect(again).toBeDisabled();
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    await click.click(again);
    expect(mocks.send.mock.calls).toEqual([["new@example.com"], ["new@example.com"]]);
    await waitFor(() => expect(again).toBeDisabled());
    await click.click(screen.getByRole("button", { name: "Use another address" }));
    expect(screen.getByLabelText("Email address")).toBeInTheDocument();
  });

  it.each<[SignInLinkProblem, string]>([
    ["address", "Enter a valid email address."],
    ["off", "Email sign-in isn't available yet."],
    ["limited", "Too many attempts. Please wait a while, then try again."],
    ["network", "Check your connection and try again."],
    ["unsent", "We couldn't send the email. Try again in a few minutes."],
  ])("explains %s when a link can't be requested", async (problem, message) => {
    mocks.send.mockResolvedValue(problem);
    open("/auth/email");
    await userEvent.type(await screen.findByLabelText("Email address"), "new@example.com");
    await userEvent.click(screen.getByRole("button", { name: "Email me a link" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(rememberedEmail()).toBeNull();
  });

  it.each([
    ["auth/admin-restricted-operation", "If you were invited, ask the person who invited you."],
    ["auth/user-disabled", "This sign-in has been turned off."],
    ["auth/new-code", "Something went wrong. Please try again."],
  ])("explains %s when a link can't be used", async (code, message) => {
    rememberEmail("new@example.com");
    const service = new MockAuthService();
    vi.spyOn(service, "signInWithLink").mockRejectedValue(new FirebaseError(code, "failed"));
    open(LINK, service);
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
  });

  it.each([false, true])("opens the app only after access (StrictMode: %s)", async (strict) => {
    rememberEmail("new@example.com");
    const answer = pendingAnswer();
    const { router, service } = open(LINK, new MockAuthService(), strict);
    const finish = vi.spyOn(service, "signInWithLink");
    expect(await screen.findByText("Checking your access...")).toBeInTheDocument();
    expect(window.location.search).toBe("");
    expect(mocks.pageSaw).not.toHaveBeenCalled();
    await answer(null);
    expect(await screen.findByText("Dashboard")).toBeInTheDocument();
    expect(router.state.location.pathname).toBe("/");
    expect(mocks.pageSaw.mock.calls.every(([uid]) => uid === "test-user-123")).toBe(true);
    expect(finish.mock.calls.length).toBeLessThanOrEqual(1);
  });

  it("asks for the address on a device that didn't request the link", async () => {
    const service = new MockAuthService();
    const finish = vi
      .spyOn(service, "signInWithLink")
      .mockRejectedValueOnce(new FirebaseError("auth/invalid-email", "mismatch"));
    open(`${LINK}&email=attacker@example.com`, service);
    const field = await screen.findByLabelText("Email address");
    expect(field).toHaveValue("");
    expect(finish).not.toHaveBeenCalled();
    await userEvent.type(field, "wrong@example.com");
    await userEvent.click(screen.getByRole("button", { name: "Continue" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("doesn't match this link");
    // The link survives a typo.
    await userEvent.clear(screen.getByLabelText("Email address"));
    await userEvent.type(screen.getByLabelText("Email address"), "new@example.com");
    await userEvent.click(screen.getByRole("button", { name: "Continue" }));
    expect(await screen.findByText("Dashboard")).toBeInTheDocument();
    expect(finish.mock.calls.map(([address]) => address)).toEqual([
      "wrong@example.com",
      "new@example.com",
    ]);
    expect(finish.mock.calls[1]?.[1]).toContain("oobCode=code");
  });

  it("offers a new link when this one is used up", async () => {
    rememberEmail("new@example.com");
    const service = new MockAuthService();
    vi.spyOn(service, "signInWithLink").mockRejectedValue(
      new FirebaseError("auth/invalid-action-code", "used")
    );
    open(LINK, service);
    expect(await screen.findByRole("alert")).toHaveTextContent("expired or was already used");
    expect(screen.getByLabelText("Email address")).toHaveValue("new@example.com");
    expect(screen.getByRole("button", { name: "Email me a link" })).toBeEnabled();
  });

  it("never replaces a signed-in session without a sign-out", async () => {
    rememberEmail("new@example.com");
    const service = new MockAuthService(MockAuthService.createMockUser({ uid: "strava-user" }));
    const finish = vi.spyOn(service, "signInWithLink");
    open(LINK, service);
    expect(await screen.findByText("Already Signed In")).toBeInTheDocument();
    expect(finish).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Sign out and continue" }));
    expect(await screen.findByText("Dashboard")).toBeInTheDocument();
    expect(finish).toHaveBeenCalledExactlyOnceWith("new@example.com", expect.any(String));
  });

  it("keeps a link for after an unconfirmed login signs out", async () => {
    mocks.admission.mockResolvedValueOnce("NOT_INVITED");
    const { service } = open(LINK, new MockAuthService(emailUser("other")));
    expect(await screen.findByText("Account ID:", { exact: false })).toHaveTextContent("other");
    await userEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByText("Confirm Your Email")).toBeInTheDocument();
    expect(service.getCurrentUser()).toBeNull();
  });
});

describe("access check", () => {
  beforeEach(() => {
    localStorage.clear();
    mocks.admission.mockReset().mockResolvedValue(null);
    mocks.pageSaw.mockReset();
  });

  it("doesn't touch a Strava session", async () => {
    const strava = MockAuthService.createMockUser({ uid: "strava-user" });
    const { listen } = open("/", new MockAuthService(strava));
    expect(await screen.findByText("Dashboard")).toBeInTheDocument();
    // The listener the blocked cases must not start does start here.
    await waitFor(() => expect(listen).toHaveBeenCalled());
    expect(mocks.pageSaw).toHaveBeenCalledExactlyOnceWith("strava-user");
    expect(mocks.admission).not.toHaveBeenCalled();
  });

  it.each([
    ["NOT_INVITED", /hasn't been invited/],
    ["INVITATION_EXPIRED", /has expired/],
    ["INVITATION_REVOKED", /no longer valid/],
    ["ADMISSION_CONFLICT", /needs a review/],
    ["REFUSED", /Sign out, then request a new link/],
  ] as const)("blocks every page on %s", async (denial, message) => {
    mocks.admission.mockResolvedValue(denial);
    const { router, listen, read } = open("/", new MockAuthService(emailUser()));
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    await act(async () => router.navigate({ to: "/settings" }));
    expect(screen.getByRole("alert")).toHaveTextContent(message);
    expect(mocks.pageSaw).not.toHaveBeenCalled();
    expect(listen).not.toHaveBeenCalled();
    expect(read).not.toHaveBeenCalled();
  });

  it("retries when the check itself fails, without signing out", async () => {
    mocks.admission.mockRejectedValueOnce(new Error("503"));
    const { service } = open("/", new MockAuthService(emailUser()));
    await userEvent.click(await screen.findByRole("button", { name: "Try Again" }));
    expect(await screen.findByText("Dashboard")).toBeInTheDocument();
    expect(service.getCurrentUser()?.uid).toBe("email-user");
    expect(mocks.admission).toHaveBeenCalledTimes(2);
  });

  it("ignores the first account's answer after a switch", async () => {
    const first = pendingAnswer();
    const second = pendingAnswer();
    const { service } = open("/", new MockAuthService(emailUser("first")));
    await screen.findByText("Checking your access...");
    act(() => service.setCurrentUser(emailUser("second")));
    expect(mocks.admission.mock.calls[0]?.[0].aborted).toBe(true);
    await first(null);
    expect(screen.getByText("Checking your access...")).toBeInTheDocument();
    await second("NOT_INVITED");
    expect(screen.getByText("Account ID:", { exact: false })).toHaveTextContent("second");
    expect(mocks.pageSaw).not.toHaveBeenCalled();
  });

  it("ignores an answer that arrives after sign-out", async () => {
    const answer = pendingAnswer();
    const { service } = open("/", new MockAuthService(emailUser()));
    await screen.findByText("Checking your access...");
    await act(async () => service.signOut());
    await answer(null);
    await waitFor(() => expect(mocks.pageSaw).toHaveBeenCalled());
    expect(mocks.pageSaw.mock.calls).toEqual([[null]]);
  });

  it("checks once per session, and again after signing back in", async () => {
    const { service } = open("/", new MockAuthService(emailUser()));
    await screen.findByText("Dashboard");
    act(() => service.setCurrentUser(emailUser()));
    expect(mocks.admission).toHaveBeenCalledOnce();
    act(() => service.setCurrentUser(null));
    act(() => service.setCurrentUser(emailUser()));
    await waitFor(() => expect(mocks.admission).toHaveBeenCalledTimes(2));
  });
});

describe("remembered address", () => {
  beforeEach(() => localStorage.clear());

  it("lasts an hour and survives odd values", () => {
    expect(rememberedEmail()).toBeNull();
    rememberEmail("a:b@example.com");
    expect(rememberedEmail()).toBe("a:b@example.com");
    const now = vi.spyOn(Date, "now").mockReturnValue(Date.now() + 3_600_000);
    expect(rememberedEmail()).toBeNull();
    now.mockRestore();
    expect(localStorage.length).toBe(0);
    localStorage.setItem("email-sign-in", "garbage");
    expect(rememberedEmail()).toBeNull();
  });
});
