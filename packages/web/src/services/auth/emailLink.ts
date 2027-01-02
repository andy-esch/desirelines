import { FirebaseError } from "firebase/app";

const key = "email-sign-in";
const lifetimeMs = 60 * 60 * 1000;

// Links usually open in a new tab, so the address has to outlive the one that asked.
export function rememberEmail(email: string): void {
  localStorage.setItem(key, `${Date.now()}:${email}`);
}

/** The address this browser last asked a link for, if that was recent. */
export function rememberedEmail(): string | null {
  const stored = localStorage.getItem(key);
  if (!stored) return null;
  const split = stored.indexOf(":");
  const age = Date.now() - Number(stored.slice(0, split));
  if (split > 0 && age >= 0 && age < lifetimeMs) return stored.slice(split + 1);
  forgetEmail();
  return null;
}

export function forgetEmail(): void {
  localStorage.removeItem(key);
}

export type EmailProblem =
  "address" | "link" | "disabled" | "limited" | "off" | "closed" | "network" | "unknown";

const PROBLEMS: Record<string, EmailProblem> = {
  "auth/invalid-email": "address",
  "auth/invalid-action-code": "link",
  "auth/expired-action-code": "link",
  "auth/argument-error": "link",
  "auth/user-disabled": "disabled",
  "auth/too-many-requests": "limited",
  "auth/quota-exceeded": "limited",
  "auth/operation-not-allowed": "off",
  "auth/admin-restricted-operation": "closed",
  "auth/network-request-failed": "network",
};

export function emailProblem(err: unknown): EmailProblem {
  return (err instanceof FirebaseError && PROBLEMS[err.code]) || "unknown";
}
