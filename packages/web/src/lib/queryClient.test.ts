import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { QueryClient } from "@tanstack/react-query";
import { createAuthError } from "../api/errors";
import { createAppQueryClient } from "./queryClient";

describe("createAppQueryClient", () => {
  let client: QueryClient;

  beforeEach(() => {
    client = createAppQueryClient();
  });

  afterEach(() => {
    client.clear();
  });

  it("configures shared query defaults", () => {
    const defaults = client.getDefaultOptions().queries;

    expect(defaults?.refetchOnWindowFocus).toBe(false);
    expect(defaults?.staleTime).toBe(5 * 60 * 1000);
  });

  it.each([
    ["401", createAuthError(401)],
    ["403", createAuthError(403)],
    ["untagged", createAuthError()],
  ])("does not retry queries that fail with an auth error (%s)", async (label, authError) => {
    const queryFn = vi.fn().mockRejectedValue(authError);

    await expect(
      client.fetchQuery({ queryKey: ["auth", label], queryFn, retryDelay: 0 })
    ).rejects.toThrow();
    expect(queryFn).toHaveBeenCalledTimes(1);
  });

  it("retries non-auth errors once before failing, including lookalike error copy", async () => {
    const transient = vi.fn().mockRejectedValue(new Error("503 Service Unavailable"));
    await expect(
      client.fetchQuery({ queryKey: ["transient"], queryFn: transient, retryDelay: 0 })
    ).rejects.toThrow("503 Service Unavailable");
    expect(transient).toHaveBeenCalledTimes(2);

    const lookalike = vi
      .fn()
      .mockRejectedValue(new Error("Access denied. Please sign in with an authorized account."));
    await expect(
      client.fetchQuery({ queryKey: ["lookalike"], queryFn: lookalike, retryDelay: 0 })
    ).rejects.toThrow("Access denied");
    expect(lookalike).toHaveBeenCalledTimes(2);
  });

  it("succeeds when a transient non-auth error recovers on its single retry", async () => {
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
