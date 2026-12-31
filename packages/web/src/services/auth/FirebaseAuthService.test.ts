import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { FirebaseAuthService } from "./FirebaseAuthService";
import { emailProblem, rememberedEmail } from "./emailLink";

const mocks = vi.hoisted(() => ({
  config: vi.fn<() => Promise<void>>(),
  send: vi.fn<() => Promise<void>>(),
  emulators: { enabled: false },
}));
vi.mock("firebase/auth", () => ({
  initializeRecaptchaConfig: mocks.config,
  sendSignInLinkToEmail: mocks.send,
}));
vi.mock("../../lib/firebase", () => ({ auth: {}, waitForAuthReady: vi.fn() }));
vi.mock("../../lib/config", () => ({ getConfig: () => ({ emulators: mocks.emulators }) }));

describe("the bot check on emailed links", () => {
  beforeEach(() => {
    localStorage.clear();
    mocks.emulators.enabled = false;
    mocks.config.mockReset().mockResolvedValue();
    mocks.send.mockReset().mockResolvedValue();
  });
  afterEach(() => vi.useRealTimers());

  it("loads once, before the first request", async () => {
    let loaded!: () => void;
    mocks.config.mockReturnValue(new Promise((resolve) => (loaded = resolve)));
    const service = new FirebaseAuthService();
    service.prepareSignInLink();
    const sent = service.sendSignInLink("a@example.com");
    await Promise.resolve();
    expect(mocks.send).not.toHaveBeenCalled();
    loaded();
    await sent;
    await service.sendSignInLink("a@example.com");
    expect(mocks.config).toHaveBeenCalledOnce();
    expect(mocks.send).toHaveBeenCalledTimes(2);
  });

  it("still sends where the check is off", async () => {
    mocks.config.mockRejectedValue(new Error("recaptchaKey undefined"));
    await new FirebaseAuthService().sendSignInLink("a@example.com");
    expect(mocks.send).toHaveBeenCalledOnce();
    expect(rememberedEmail()).toBe("a@example.com");
  });

  it("is skipped with the emulator", async () => {
    mocks.emulators.enabled = true;
    await new FirebaseAuthService().sendSignInLink("a@example.com");
    expect(mocks.config).not.toHaveBeenCalled();
    expect(mocks.send).toHaveBeenCalledOnce();
  });

  it("stops waiting when reCAPTCHA never answers", async () => {
    vi.useFakeTimers();
    mocks.send.mockReturnValue(new Promise(() => {}));
    const failure = new FirebaseAuthService()
      .sendSignInLink("a@example.com")
      .catch((err: unknown) => emailProblem(err));
    await vi.advanceTimersByTimeAsync(20_000);
    await expect(failure).resolves.toBe("check");
    expect(rememberedEmail()).toBeNull();
  });
});

describe("starting Strava sign-in", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("settles only if Back restores the page it left", async () => {
    const page = Object.assign(new EventTarget(), { location: { href: "" } });
    vi.stubGlobal("window", page);
    const settled = vi.fn();
    const started = new FirebaseAuthService().signIn().then(settled);
    expect(page.location.href).toMatch(/\/auth\/strava$/);
    await new Promise((resolve) => setTimeout(resolve));
    expect(settled).not.toHaveBeenCalled();
    page.dispatchEvent(new Event("pageshow"));
    await started;
    expect(settled).toHaveBeenCalledOnce();
  });
});
