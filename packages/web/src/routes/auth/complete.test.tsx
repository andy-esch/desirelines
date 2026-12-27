import { StrictMode } from "react";
import { render, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { FirebaseAuthService } from "../../services/auth/FirebaseAuthService";
import { startStravaLogin } from "../../services/auth/stravaIntent";
import { Route } from "./complete";

const mocks = vi.hoisted(() => ({
  auth: { currentUser: null as { uid: string } | null },
  navigate: vi.fn(),
  signIn: vi.fn(),
  beforeChange: vi.fn(),
  unsubscribe: vi.fn(),
}));

vi.mock("../../lib/firebase", () => ({
  auth: mocks.auth,
  waitForAuthReady: async () => {},
}));
vi.mock("firebase/auth", () => ({
  signInWithCustomToken: mocks.signIn,
  beforeAuthStateChanged: mocks.beforeChange,
}));
vi.mock("../../contexts/ServiceContext", () => ({
  useAuthService: () => new FirebaseAuthService(),
}));
vi.mock("../../contexts/ToastContext", () => ({
  useToast: () => ({ showToast: vi.fn() }),
}));
vi.mock("@tanstack/react-router", async (importOriginal) => ({
  ...(await importOriginal()),
  useNavigate: () => mocks.navigate,
}));

function token(intent: string, uid = "owner") {
  const body = btoa(JSON.stringify({ uid, claims: { login_intent: intent } }));
  return `header.${body}.signature`;
}

function start() {
  const url = new URL(startStravaLogin());
  expect(url.pathname).toBe("/auth/strava");
  const intent = url.searchParams.get("intent");
  if (!intent) throw new Error("Missing intent");
  return intent;
}

async function complete(value: string, destination: string) {
  window.history.replaceState(null, "", `/auth/complete#token=${value}`);
  const Component = Route.options.component;
  if (!Component) throw new Error("Missing callback component");
  const view = render(
    <StrictMode>
      <Component />
    </StrictMode>
  );
  await waitFor(() =>
    expect(mocks.navigate).toHaveBeenCalledWith(expect.objectContaining({ to: destination }))
  );
  expect(mocks.navigate).toHaveBeenCalledOnce();
  expect(window.location.hash).toBe("");
  view.unmount();
  mocks.navigate.mockClear();
}

describe("Strava login handoff", () => {
  beforeEach(() => {
    sessionStorage.clear();
    vi.clearAllMocks();
    mocks.auth.currentUser = null;
    mocks.beforeChange.mockReturnValue(mocks.unsubscribe);
    mocks.signIn.mockResolvedValue(undefined);
  });

  it("accepts the initiating tab once, including under StrictMode", async () => {
    const value = token(start());
    await complete(value, "/");
    await complete(value, "/auth/error");
    expect(mocks.signIn).toHaveBeenCalledExactlyOnceWith(mocks.auth, value);
    expect(mocks.unsubscribe).toHaveBeenCalledOnce();
  });

  it("rejects ambiguous or empty fragments before attempting sign-in", async () => {
    const value = token(start());
    await complete(`${value}&token=${value}`, "/auth/error");
    await complete(value, "/auth/error");
    const other = token(start());
    await complete("", "/auth/error");
    await complete(other, "/auth/error");
    expect(mocks.signIn).not.toHaveBeenCalled();
  });

  it("rejects a substituted token even with the correct intent beside it", async () => {
    const intent = start();
    await complete(`${token("other-tab", "other-user")}&intent=${intent}`, "/auth/error");
    await complete(token(intent), "/auth/error");
    expect(mocks.signIn).not.toHaveBeenCalled();
  });

  it("rejects unsolicited, malformed and expired returns", async () => {
    await complete(token("unsolicited"), "/auth/error");
    start();
    await complete("not-a-token", "/auth/error");
    const intent = start();
    const now = vi.spyOn(Date, "now").mockReturnValue(Date.now() + 600_000);
    try {
      await complete(token(intent), "/auth/error");
    } finally {
      now.mockRestore();
    }
    expect(mocks.signIn).not.toHaveBeenCalled();
  });

  it("does not replace a signed-in session", async () => {
    const value = token(start(), "different-user");
    mocks.auth.currentUser = { uid: "owner" };
    await complete(value, "/auth/error");
    expect(mocks.signIn).not.toHaveBeenCalled();
  });

  it("rejects an unsigned token outside the emulator", async () => {
    const value = token(start()).replace("signature", "");
    await complete(value, "/auth/error");
    expect(mocks.signIn).not.toHaveBeenCalled();
  });

  it("blocks an existing session that appears during the exchange", async () => {
    mocks.signIn.mockImplementationOnce(async () => {
      mocks.auth.currentUser = { uid: "other-user" };
      const onChange = mocks.beforeChange.mock.calls[0]?.[1];
      onChange({ uid: "owner" });
    });
    await complete(token(start()), "/auth/error");
    expect(mocks.auth.currentUser?.uid).toBe("other-user");
    expect(mocks.unsubscribe).toHaveBeenCalledOnce();
  });

  it("blocks a different UID at Firebase's state transition", async () => {
    mocks.signIn.mockImplementationOnce(async () => {
      const onChange = mocks.beforeChange.mock.calls[0]?.[1];
      onChange({ uid: "other-user" });
    });
    await complete(token(start()), "/auth/error");
    expect(mocks.unsubscribe).toHaveBeenCalledOnce();
  });
});
