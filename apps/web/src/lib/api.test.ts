import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, api, setUnauthorizedHandler } from "./api";

describe("api client 401 boundaries and 204 handling", () => {
  afterEach(() => {
    setUnauthorizedHandler(null);
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("does not invoke unauthorizedHandler on POST /api/v1/auth/password when current password is incorrect", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);

    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: "current password is incorrect" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );

    await expect(api.changePassword("wrongpass", "newpass123")).rejects.toThrow(
      new ApiError(401, "current password is incorrect"),
    );
    expect(onUnauthorized).not.toHaveBeenCalled();
  });

  it("invokes unauthorizedHandler on POST /api/v1/auth/password when the session is expired", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);

    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: "unauthorized" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );

    await expect(api.changePassword("oldpass123", "newpass123")).rejects.toThrow(
      new ApiError(401, "unauthorized"),
    );
    expect(onUnauthorized).toHaveBeenCalledTimes(1);
  });

  it("does not invoke unauthorizedHandler on /api/v1/auth/login or /api/v1/auth/me 401 responses", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation(() =>
        Promise.resolve(
          new Response(JSON.stringify({ error: "invalid credentials" }), {
            status: 401,
            headers: { "Content-Type": "application/json" },
          }),
        ),
      ),
    );

    await expect(api.login("admin", "bad")).rejects.toThrow(ApiError);
    await expect(api.getMe()).rejects.toThrow(ApiError);
    expect(onUnauthorized).not.toHaveBeenCalled();
  });

  it("invokes unauthorizedHandler on protected API 401 responses", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);

    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: "session expired" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );

    await expect(api.listCameras()).rejects.toThrow(new ApiError(401, "session expired"));
    expect(onUnauthorized).toHaveBeenCalledTimes(1);
  });

  it("handles 204 No Content responses cleanly without parsing JSON", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);

    const res = await api.logout();
    expect(res).toBeUndefined();
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/v1/auth/logout",
      expect.objectContaining({
        method: "POST",
        credentials: "same-origin",
      }),
    );

    const delRes = await api.deleteMedia("media-1");
    expect(delRes).toBeUndefined();
  });
});
