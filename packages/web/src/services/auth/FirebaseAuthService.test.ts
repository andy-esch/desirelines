import { afterEach, describe, expect, it, vi } from "vitest";
import { FirebaseAuthService } from "./FirebaseAuthService";

vi.mock("firebase/auth", () => ({}));
vi.mock("../../lib/firebase", () => ({ auth: {}, waitForAuthReady: vi.fn() }));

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
