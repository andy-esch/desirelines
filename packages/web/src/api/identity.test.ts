import axios, { AxiosError, AxiosHeaders } from "axios";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { requestAccountDeletion, requestAdmission, requestSignInLink } from "./identity";

import { logger } from "../lib/logger";

const post = vi.hoisted(() => vi.fn());
vi.mock("./client", () => ({ default: () => ({ post }) }));
vi.mock("../lib/logger", () => ({ logger: { error: vi.fn(), warn: vi.fn() } }));

function httpError(status: number, data: unknown) {
  const config = { headers: new AxiosHeaders({ Authorization: "Bearer secret" }) };
  const response = { status, data, statusText: "", headers: {}, config };
  return new AxiosError("failed", undefined, config, undefined, response);
}

describe("requestAdmission", () => {
  const { signal } = new AbortController();
  beforeEach(() => {
    post.mockReset();
  });

  it("confirms access and passes the abort signal", async () => {
    post.mockResolvedValue({ data: { status: "admitted" } });
    await expect(requestAdmission(signal)).resolves.toBeNull();
    expect(post).toHaveBeenCalledWith("identity/admission", undefined, { signal });
  });

  it.each([
    [403, { code: "NOT_INVITED" }, "NOT_INVITED"],
    [403, { code: "INVITATION_EXPIRED" }, "INVITATION_EXPIRED"],
    [403, { code: "INVITATION_REVOKED" }, "INVITATION_REVOKED"],
    [409, { code: "ADMISSION_CONFLICT" }, "ADMISSION_CONFLICT"],
    [401, { error: "Unauthorized" }, "REFUSED"],
    [403, { code: "SOMETHING_NEW" }, "REFUSED"],
    [403, "<html>", "REFUSED"],
  ])("reports %i %j as %s", async (status, data, denial) => {
    post.mockRejectedValue(httpError(status, data));
    await expect(requestAdmission(signal)).resolves.toBe(denial);
  });

  it.each([404, 503])("treats %i as undecided and hides the token", async (status) => {
    const error = httpError(status, { code: "AUTHORIZATION_UNAVAILABLE" });
    post.mockRejectedValue(error);
    await expect(requestAdmission(signal)).rejects.toBe(error);
    expect(axios.isAxiosError(error) && error.config?.headers.Authorization).toBeUndefined();
  });

  describe("when limited", () => {
    beforeEach(() => void vi.useFakeTimers());
    afterEach(() => void vi.useRealTimers());

    it("tries again by itself", async () => {
      post.mockRejectedValueOnce(httpError(429, {})).mockResolvedValue({
        data: { status: "admitted" },
      });
      const answer = requestAdmission(signal);
      await vi.advanceTimersByTimeAsync(1_999);
      expect(post).toHaveBeenCalledOnce();
      await vi.advanceTimersByTimeAsync(1);
      await expect(answer).resolves.toBeNull();
    });

    it("gives up after three tries and hides the token", async () => {
      const error = httpError(429, {});
      post.mockRejectedValue(error);
      const answer = requestAdmission(signal).catch((err: unknown) => err);
      await vi.advanceTimersByTimeAsync(60_000);
      await expect(answer).resolves.toBe(error);
      expect(post).toHaveBeenCalledTimes(3);
      expect(error.config?.headers.Authorization).toBeUndefined();
    });

    it("stops once the session changes", async () => {
      post.mockRejectedValue(httpError(429, {}));
      const request = new AbortController();
      const answer = requestAdmission(request.signal).catch(() => "stopped");
      await vi.advanceTimersByTimeAsync(1_000);
      request.abort();
      await vi.advanceTimersByTimeAsync(60_000);
      await expect(answer).resolves.toBe("stopped");
      expect(post).toHaveBeenCalledOnce();
    });
  });

  it.each(["<!doctype html>", undefined, {}])("never admits on a 200 of %j", async (data) => {
    post.mockResolvedValue({ data });
    await expect(requestAdmission(signal)).rejects.toThrow("Unexpected admission response");
  });
});

describe("requestSignInLink", () => {
  beforeEach(() => {
    post.mockReset();
    vi.mocked(logger.error).mockReset();
  });

  it("sends the address and accepts the server's one answer", async () => {
    post.mockResolvedValue({ data: { status: "accepted" } });
    await expect(requestSignInLink("a@example.com")).resolves.toBeNull();
    expect(post).toHaveBeenCalledWith("identity/sign-in-link", { email: "a@example.com" });
  });

  it.each([
    [400, "address"],
    [404, "off"],
    [429, "limited"],
    [500, "unsent"],
    [503, "unsent"],
  ])("reports %i as %s without logging the address", async (status, problem) => {
    post.mockRejectedValue(httpError(status, { code: "ANY" }));
    await expect(requestSignInLink("a@example.com")).resolves.toBe(problem);
    expect(vi.mocked(logger.error).mock.calls).toEqual([[expect.any(String), status]]);
  });

  it("reports no answer as a connection problem", async () => {
    post.mockRejectedValue(new AxiosError("Network Error"));
    await expect(requestSignInLink("a@example.com")).resolves.toBe("network");
  });

  it.each(["<!doctype html>", undefined, {}])("never claims success on %j", async (data) => {
    post.mockResolvedValue({ data });
    await expect(requestSignInLink("a@example.com")).resolves.toBe("unsent");
  });
});

describe("requestAccountDeletion", () => {
  beforeEach(() => {
    post.mockReset();
  });

  it("names the account and confirms that deletion started", async () => {
    post.mockResolvedValue({ data: { status: "deleting" } });
    await expect(requestAccountDeletion("app-user")).resolves.toBeNull();
    expect(post).toHaveBeenCalledWith("identity/deletion", { confirm_uid: "app-user" });
  });

  it.each([
    [403, { code: "RECENT_SIGN_IN_REQUIRED" }, "sign_in"],
    [401, { error: "Unauthorized" }, "sign_in"],
    [409, { code: "PROVIDER_CONNECTED" }, "connected"],
    [409, { code: "ACCOUNT_CONFLICT" }, "review"],
    [404, { code: "ACCOUNT_NOT_FOUND" }, "review"],
    [404, "404 page not found", "off"],
    [429, {}, "limited"],
    [503, { code: "DELETION_UNAVAILABLE" }, "unfinished"],
    [500, "<html>", "unfinished"],
  ])("reports %i %j as %s and hides the token", async (status, data, problem) => {
    const error = httpError(status, data);
    post.mockRejectedValue(error);
    await expect(requestAccountDeletion("app-user")).resolves.toBe(problem);
    expect(axios.isAxiosError(error) && error.config?.headers.Authorization).toBeUndefined();
  });

  it("never claims success without the server's confirmation", async () => {
    post.mockResolvedValue({ data: "<!doctype html>" });
    await expect(requestAccountDeletion("app-user")).resolves.toBe("unfinished");
    post.mockRejectedValue(new AxiosError("Network Error"));
    await expect(requestAccountDeletion("app-user")).resolves.toBe("unfinished");
  });
});
