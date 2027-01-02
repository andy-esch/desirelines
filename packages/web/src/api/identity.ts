import axios from "axios";
import getClient from "./client";
import { redactAuthorizationHeader, throwApiError } from "./errors";
import { logger } from "../lib/logger";

const DENIALS = [
  "NOT_INVITED",
  "INVITATION_EXPIRED",
  "INVITATION_REVOKED",
  "ADMISSION_CONFLICT",
] as const;

/** Why a login has no access. `REFUSED` covers an ended login and any unknown code. */
export type AdmissionDenial = (typeof DENIALS)[number] | "REFUSED";

/** How long to wait before asking again after a 429. One request is back in two seconds. */
const ADMISSION_RETRY_MS = [2_000, 4_000];

/**
 * Confirm app access for the signed-in email login, claiming its invitation if it
 * has one. Returns null once admitted, or the reason for a denial. Throws when the
 * server couldn't decide, which says nothing about whether the login has access.
 */
export async function requestAdmission(
  signal: AbortSignal,
  retries = ADMISSION_RETRY_MS
): Promise<AdmissionDenial | null> {
  try {
    const { data } = await getClient().post<{ status?: unknown } | undefined>(
      "identity/admission",
      undefined,
      { signal }
    );
    if (data?.status !== "admitted") throw new Error("Unexpected admission response");
    return null;
  } catch (err) {
    const status = axios.isAxiosError(err) ? err.response?.status : undefined;
    if (axios.isAxiosError(err) && (status === 401 || status === 403 || status === 409)) {
      redactAuthorizationHeader(err);
      const body: unknown = err.response?.data;
      const code = typeof body === "object" && body && "code" in body ? body.code : undefined;
      return DENIALS.find((denial) => denial === code) ?? "REFUSED";
    }
    const [wait, ...later] = retries;
    if (status === 429 && wait !== undefined) {
      await new Promise((resolve) => setTimeout(resolve, wait));
      if (!signal.aborted) return requestAdmission(signal, later);
    }
    return throwApiError(err, "requestAdmission");
  }
}

/** Why a sign-in link couldn't be requested. */
export type SignInLinkProblem = "address" | "limited" | "off" | "network" | "unsent";

/**
 * Ask for an emailed sign-in link. Returns null once the request is accepted, which
 * doesn't mean an email was sent: the server gives the same answer to everyone.
 *
 * Takes no abort signal: the server sends the email even if the request is cancelled.
 */
export async function requestSignInLink(email: string): Promise<SignInLinkProblem | null> {
  try {
    const { data } = await getClient().post<{ status?: unknown } | undefined>(
      "identity/sign-in-link",
      { email }
    );
    return data?.status === "accepted" ? null : "unsent";
  } catch (err) {
    redactAuthorizationHeader(err);
    const response = axios.isAxiosError(err) ? err.response : undefined;
    // The status only: the error holds the address.
    logger.error("Sign-in link request failed:", response?.status ?? "no response");
    if (!response) return "network";
    if (response.status === 400) return "address";
    if (response.status === 404) return "off";
    if (response.status === 429) return "limited";
    return "unsent";
  }
}

/**
 * Why deletion didn't start. `unfinished` may already have ended access, so offer a
 * retry and don't say that nothing happened.
 */
export type DeletionProblem = "sign_in" | "connected" | "review" | "off" | "limited" | "unfinished";

const DELETION_PROBLEMS: Record<string, DeletionProblem> = {
  RECENT_SIGN_IN_REQUIRED: "sign_in",
  PROVIDER_CONNECTED: "connected",
  ACCOUNT_CONFLICT: "review",
  ACCOUNT_NOT_FOUND: "review",
};

/**
 * Permanently delete the signed-in account. Returns null once deletion has started.
 *
 * Takes no abort signal: the server finishes even if the request is cancelled, so
 * cancelling would only hide the result.
 */
export async function requestAccountDeletion(uid: string): Promise<DeletionProblem | null> {
  try {
    const { data } = await getClient().post<{ status?: unknown } | undefined>("identity/deletion", {
      confirm_uid: uid,
    });
    return data?.status === "deleting" ? null : "unfinished";
  } catch (err) {
    redactAuthorizationHeader(err);
    const response = axios.isAxiosError(err) ? err.response : undefined;
    const body: unknown = response?.data;
    const code = typeof body === "object" && body && "code" in body ? String(body.code) : "";
    const known = DELETION_PROBLEMS[code];
    if (known) return known;
    if (response?.status === 401) return "sign_in";
    // Without a known code, the route isn't there.
    if (response?.status === 404) return "off";
    if (response?.status === 429) return "limited";
    logger.error("Account deletion failed:", response?.status ?? "no response");
    return "unfinished";
  }
}
