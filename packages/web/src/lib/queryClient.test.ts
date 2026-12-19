import { describe, it, expect, vi } from "vitest";
import { createAuthError } from "../api/errors";
import { createAppQueryClient, shouldRetryQuery } from "./queryClient";

describe("shouldRetryQuery", () => {
  it("never retries tagged auth errors (401, 403, or untagged)", () => {
    expect(shouldRetryQuery(0, createAuthError(401))).toBe(false);
    expect(shouldRetryQuery(0, createAuthError(403))).toBe(false);
    expect(shouldRetryQuery(0, createAuthError())).toBe(false);
  });

  it("retries non-auth errors once, including plain Errors with auth-like copy", () => {
    const networkErr = new Error("Network failure");
    const lookalikeErr = new Error("Access denied. Please sign in with an authorized account.");

    expect(shouldRetryQuery(0, networkErr)).toBe(true);
    expect(shouldRetryQuery(1, networkErr)).toBe(false);
    expect(shouldRetryQuery(0, lookalikeErr)).toBe(true);
    expect(shouldRetryQuery(1, lookalikeErr)).toBe(false);
  });
});

describe("createAppQueryClient", () => {
  it("configures shared query defaults", () => {
    const client = createAppQueryClient();
    const defaults = client.getDefaultOptions().queries;

    expect(defaults?.refetchOnWindowFocus).toBe(false);
    expect(defaults?.staleTime).toBe(5 * 60 * 1000);
    expect(defaults?.retry).toBe(shouldRetryQuery);
  });

  it("does not retry queries that fail with a 401 or 403 auth error", async () => {
    const client = createAppQueryClient();

    const query401 = vi.fn().mockRejectedValue(createAuthError(401));
    await expect(
      client.fetchQuery({ queryKey: ["auth-401"], queryFn: query401, retryDelay: 0 })
    ).rejects.toThrow();
    expect(query401).toHaveBeenCalledTimes(1);

    const query403 = vi.fn().mockRejectedValue(createAuthError(403));
    await expect(
      client.fetchQuery({ queryKey: ["auth-403"], queryFn: query403, retryDelay: 0 })
    ).rejects.toThrow();
    expect(query403).toHaveBeenCalledTimes(1);
  });

  it("retries transient non-auth errors once before failing", async () => {
    const client = createAppQueryClient();
    const failingQuery = vi.fn().mockRejectedValue(new Error("503 Service Unavailable"));

    await expect(
      client.fetchQuery({ queryKey: ["transient-fail"], queryFn: failingQuery, retryDelay: 0 })
    ).rejects.toThrow("503 Service Unavailable");
    expect(failingQuery).toHaveBeenCalledTimes(2);
  });

  it("succeeds when a transient non-auth error recovers on its single retry", async () => {
    const client = createAppQueryClient();
    const flakyQuery = vi
      .fn()
      .mockRejectedValueOnce(new Error("Temporary network hiccup"))
      .mockResolvedValueOnce({ ok: true });

    const data = await client.fetchQuery({
      queryKey: ["transient-recover"],
      queryFn: flakyQuery,
      retryDelay: 0,
    });
    expect(data).toEqual({ ok: true });
    expect(flakyQuery).toHaveBeenCalledTimes(2);
  });
});
