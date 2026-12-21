import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

// The session is cached per module, so each case loads a fresh copy.
async function load(response: Partial<Response>) {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(response))
  const session = await import("./hosted-session")

  return await session.loadHostedSession()
}

describe("loadHostedSession", () => {
  beforeEach(() => {
    vi.resetModules()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it("keeps the identity facts of a live session", async () => {
    await expect(
      load({
        ok: true,
        json: async () => ({
          account: "000000000000",
          arn: "arn:aws:sts::000000000000:assumed-role/reader/session",
          expiration: "2026-12-10T23:00:00Z",
        }),
      }),
    ).resolves.toStrictEqual({
      account: "000000000000",
      arn: "arn:aws:sts::000000000000:assumed-role/reader/session",
      expiration: "2026-12-10T23:00:00Z",
    })
  })

  it("treats a response without the identity facts as signed out", async () => {
    await expect(
      load({ ok: true, json: async () => ({ account: "000000000000" }) }),
    ).resolves.toBeNull()
  })

  it("treats a response that is not an object as signed out", async () => {
    await expect(
      load({ ok: true, json: async () => "signed-in" }),
    ).resolves.toBeNull()
  })

  it("treats a refused session as signed out", async () => {
    await expect(load({ ok: false, status: 401 })).resolves.toBeNull()
  })
})

describe("endHostedSession", () => {
  beforeEach(() => {
    vi.resetModules()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it("posts the sign-out and forgets the identity", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce({
        ok: true,
        json: async () => ({
          account: "000000000000",
          arn: "arn:aws:sts::000000000000:assumed-role/reader/session",
          expiration: "2026-12-10T23:00:00Z",
        }),
      })
      .mockResolvedValueOnce({ status: 204 })

    vi.stubGlobal("fetch", fetchMock)
    const session = await import("./hosted-session")

    await session.loadHostedSession()

    await expect(session.endHostedSession()).resolves.toBeTruthy()
    expect(fetchMock).toHaveBeenLastCalledWith("/auth/signout", {
      method: "POST",
      credentials: "same-origin",
      cache: "no-store",
    })
    expect(session.getHostedSession()).toBeNull()
    await expect(session.loadHostedSession()).resolves.toBeNull()
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it("keeps the identity after a refused sign-out", async () => {
    const identity = {
      account: "000000000000",
      arn: "arn:aws:sts::000000000000:assumed-role/reader/session",
      expiration: "2026-12-10T23:00:00Z",
    }

    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce({ ok: true, json: async () => identity })
        .mockResolvedValueOnce({ status: 403 }),
    )
    const session = await import("./hosted-session")

    await session.loadHostedSession()

    await expect(session.endHostedSession()).resolves.toBeFalsy()
    expect(session.getHostedSession()).toStrictEqual(identity)
  })

  it("reports a failed request as not signed out", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("offline")))
    const session = await import("./hosted-session")

    await expect(session.endHostedSession()).resolves.toBeFalsy()
  })
})
