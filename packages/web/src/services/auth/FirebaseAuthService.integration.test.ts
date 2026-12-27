import { afterEach, expect, it, vi } from "vitest";
import { getIdTokenResult, signOut } from "firebase/auth";
import { testAuth } from "../../test/integration-setup";
import { FirebaseAuthService } from "./FirebaseAuthService";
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
  await expect(service.signInWithToken(token)).rejects.toThrow("Expired sign-in");
  await expect(service.signInWithToken(emulatorToken("another-user", start()))).rejects.toThrow(
    "Already signed in"
  );
  expect(testAuth.currentUser?.uid).toBe(uid);
});
