import axios, { AxiosError, AxiosHeaders } from "axios";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { requestAccountDeletion, requestAdmission } from "./identity";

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

  it.each([404, 429, 503])("treats %i as undecided and hides the token", async (status) => {
    const error = httpError(status, { code: "AUTHORIZATION_UNAVAILABLE" });
    post.mockRejectedValue(error);
    await expect(requestAdmission(signal)).rejects.toBe(error);
    expect(axios.isAxiosError(error) && error.config?.headers.Authorization).toBeUndefined();
  });

  it.each(["<!doctype html>", undefined, {}])("never admits on a 200 of %j", async (data) => {
    post.mockResolvedValue({ data });
    await expect(requestAdmission(signal)).rejects.toThrow("Unexpected admission response");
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
