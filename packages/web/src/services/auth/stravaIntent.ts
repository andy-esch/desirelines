import { getConfig } from "../../lib/config";

const key = "strava-login-intent";
const lifetimeMs = 10 * 60 * 1000;

// Run on the canonical frontend so the returning tab can read the same storage.
export function startStravaLogin(): string {
  const { apiGatewayUrl } = getConfig();
  if (!apiGatewayUrl) throw new Error("Missing API gateway URL");
  const intent = crypto.randomUUID().replaceAll("-", "");
  sessionStorage.setItem(key, `${Date.now()}:${intent}`);
  return `${apiGatewayUrl}/auth/strava?intent=${intent}`;
}

export function discardStravaIntent(): void {
  sessionStorage.removeItem(key);
}

// This is a preflight check only. Firebase verifies the token's signature before
// accepting it. Consume the intent even on failure so a callback cannot retry it.
export function consumeStravaIntent(token: string): string {
  const pending = sessionStorage.getItem(key);
  discardStravaIntent();
  const [created, intent] = pending?.split(":") ?? [];
  const age = Date.now() - Number(created);
  if (!intent || !(age >= 0 && age < lifetimeMs)) throw new Error("Expired sign-in");

  const parts = token.split(".");
  const encoded = parts[1];
  // The Admin SDK's local emulator signer leaves the signature empty.
  if (
    parts.length !== 3 ||
    !parts[0] ||
    !encoded ||
    (!parts[2] && !getConfig().emulators.enabled)
  ) {
    throw new Error("Invalid sign-in token");
  }
  const bytes = atob(encoded.replaceAll("-", "+").replaceAll("_", "/"));
  const payload: unknown = JSON.parse(
    new TextDecoder().decode(Uint8Array.from(bytes, (c) => c.charCodeAt(0)))
  );
  if (
    typeof payload !== "object" ||
    payload === null ||
    !("uid" in payload) ||
    typeof payload.uid !== "string" ||
    !payload.uid ||
    !("claims" in payload) ||
    typeof payload.claims !== "object" ||
    payload.claims === null ||
    !("login_intent" in payload.claims) ||
    payload.claims.login_intent !== intent
  ) {
    throw new Error("Sign-in does not match this tab");
  }
  return payload.uid;
}
