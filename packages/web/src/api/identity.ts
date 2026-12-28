import axios from "axios";
import getClient from "./client";
import { redactAuthorizationHeader, throwApiError } from "./errors";

const DENIALS = [
  "NOT_INVITED",
  "INVITATION_EXPIRED",
  "INVITATION_REVOKED",
  "ADMISSION_CONFLICT",
] as const;

/** Why a login has no access. `REFUSED` covers an ended login and any unknown code. */
export type AdmissionDenial = (typeof DENIALS)[number] | "REFUSED";

/**
 * Confirm app access for the signed-in email login, claiming its invitation if it
 * has one. Returns null once admitted, or the reason for a denial. Throws when the
 * server couldn't decide, which says nothing about whether the login has access.
 */
export async function requestAdmission(signal: AbortSignal): Promise<AdmissionDenial | null> {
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
    return throwApiError(err, "requestAdmission");
  }
}
