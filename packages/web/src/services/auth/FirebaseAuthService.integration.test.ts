import { afterEach, expect, it, vi } from "vitest";
import {
  createUserWithEmailAndPassword,
  getIdTokenResult,
  sendSignInLinkToEmail,
  signOut,
} from "firebase/auth";
import { testAuth } from "../../test/integration-setup";
import { FirebaseAuthService } from "./FirebaseAuthService";
import { emailProblem, rememberedEmail, rememberEmail } from "./emailLink";
import { startStravaLogin } from "./stravaIntent";

vi.mock("../../lib/firebase", () => ({
  auth: testAuth,
  waitForAuthReady: () => testAuth.authStateReady(),
}));
vi.mock("../../lib/config", () => ({
  getConfig: () => ({ apiGatewayUrl: "/api", emulators: { enabled: true } }),
}));

// The Auth emulator accepts a synthetic JWT. Production uses the gateway's signed token.
function emulatorToken(uid: string, intent: string) {
  const encode = (data: object) => btoa(JSON.stringify(data)).replaceAll("=", "");
  const header = encode({ alg: "none" });
  const payload = encode({
    aud: "https://identitytoolkit.googleapis.com/google.identity.identitytoolkit.v1.IdentityToolkit",
    uid,
    claims: { login_intent: intent },
  });
  // The Go Admin SDK emulator signer leaves the signature empty.
  return `${header}.${payload}.`;
}

afterEach(async () => {
  await signOut(testAuth);
  sessionStorage.clear();
  localStorage.clear();
});

it("exchanges the initiating tab's token once and preserves the session on a second login", async () => {
  const service = new FirebaseAuthService();
  const uid = crypto.randomUUID();
  const start = () => {
    const url = new URL(startStravaLogin(), window.location.origin);
    const intent = url.searchParams.get("intent");
    if (!intent) throw new Error("Missing tab intent");
    return intent;
  };

  const token = emulatorToken(uid, start());
  await service.signInWithToken(token);
  const user = testAuth.currentUser;
  if (!user) throw new Error("Missing Firebase session");
  expect(user.uid).toBe(uid);
  expect((await getIdTokenResult(user)).signInProvider).toBe("custom");
  expect(service.getCurrentUser()?.viaEmail).toBe(false);
  await expect(service.signInWithToken(token)).rejects.toThrow("Expired sign-in");
  await expect(service.signInWithToken(emulatorToken("another-user", start()))).rejects.toThrow(
    "Already signed in"
  );
  expect(testAuth.currentUser?.uid).toBe(uid);
});

/** The newest link the emulator "sent" to an address, as it reaches /auth/email. */
/** A link like the gateway's: it opens the page directly, with only these values. */
async function emailedLink(address: string) {
  const page = `${window.location.origin}/auth/email`;
  await sendSignInLinkToEmail(testAuth, address, { url: page, handleCodeInApp: true });
  rememberEmail(address);
  const response = await fetch(
    "http://127.0.0.1:9099/emulator/v1/projects/demo-test-project/oobCodes"
  );
  const { oobCodes } = (await response.json()) as {
    oobCodes: { email: string; oobLink: string }[];
  };
  const sent = oobCodes.filter(({ email }) => email === address).at(-1);
  if (!sent) throw new Error("No link sent");
  const made = new URL(sent.oobLink).searchParams;
  const values = ["apiKey", "mode", "oobCode"].map((name) => [name, made.get(name) ?? ""]);
  return `${page}?${new URLSearchParams(values)}`;
}

it("signs in from an emailed link, once, with the address it was sent to", async () => {
  const service = new FirebaseAuthService();
  const address = `${crypto.randomUUID()}@example.com`;
  const link = await emailedLink(address);
  expect(service.isSignInLink(link)).toBe(true);
  expect(service.isSignInLink(`${window.location.origin}/auth/email`)).toBe(false);

  const mismatch = service.signInWithLink("someone-else@example.com", link);
  expect(emailProblem(await mismatch.catch((err: unknown) => err))).toBe("address");
  expect(testAuth.currentUser).toBeNull();

  await service.signInWithLink(address.toUpperCase(), link);
  expect(service.getCurrentUser()).toMatchObject({ email: address, viaEmail: true });
  expect(rememberedEmail()).toBeNull();

  await signOut(testAuth);
  const reuse = service.signInWithLink(address, link);
  expect(emailProblem(await reuse.catch((err: unknown) => err))).toBe("link");
  expect(testAuth.currentUser).toBeNull();
});

it("doesn't let an emailed link replace a session", async () => {
  const service = new FirebaseAuthService();
  const address = `${crypto.randomUUID()}@example.com`;
  const link = await emailedLink(address);
  const { user } = await createUserWithEmailAndPassword(
    testAuth,
    `${crypto.randomUUID()}@example.com`,
    crypto.randomUUID()
  );
  await expect(service.signInWithLink(address, link)).rejects.toThrow("Already signed in");
  expect(testAuth.currentUser?.uid).toBe(user.uid);
});
