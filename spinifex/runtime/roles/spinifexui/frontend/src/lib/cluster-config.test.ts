import { afterEach, describe, expect, it, vi } from "vitest"

import {
  getRegion,
  isHostedSignInEnabled,
  isMigrationEnabled,
  isOchreEnabled,
  loadClusterConfig,
} from "./cluster-config"

function mockFetch(response: Partial<Response>) {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(response))
}

describe("loadClusterConfig", () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it("makes the served region readable", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1" }),
    })

    await loadClusterConfig()

    expect(getRegion()).toBe("us-west-1")
  })

  it("rejects a failed request", async () => {
    mockFetch({ ok: false, status: 500 })

    await expect(loadClusterConfig()).rejects.toThrow("HTTP 500")
  })

  // Silently accepting an empty region would sign requests with "undefined",
  // which the gateway rejects as an opaque credential error.
  it("rejects a response with no region", async () => {
    mockFetch({ ok: true, json: async () => ({}) })

    await expect(loadClusterConfig()).rejects.toThrow(
      "did not include a region",
    )
  })

  it("rejects a response that is not an object", async () => {
    mockFetch({ ok: true, json: async () => "us-west-1" })

    await expect(loadClusterConfig()).rejects.toThrow("was not an object")
  })
})

describe("getRegion", () => {
  it("throws before the config has been loaded", async () => {
    vi.resetModules()
    const fresh = await import("./cluster-config")

    expect(() => fresh.getRegion()).toThrow("has not been loaded")
  })
})

describe("isOchreEnabled", () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it("defaults to false when the field is missing from the response", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1" }),
    })

    await loadClusterConfig()

    expect(isOchreEnabled()).toBeFalsy()
  })

  it("reflects true when the node reports the flag on", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1", ochreEnabled: true }),
    })

    await loadClusterConfig()

    expect(isOchreEnabled()).toBeTruthy()
  })

  it("stays off for a hosted session when the node reports the flag on", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1", ochreEnabled: true }),
    })
    vi.resetModules()
    vi.doMock("./hosted-session", () => ({
      getHostedSession: () => ({
        account: "000000000001",
        arn: "arn:aws:sts::000000000001:assumed-role/console/user",
        expiration: "2026-12-15T10:00:00Z",
      }),
    }))
    const fresh = await import("./cluster-config")

    await fresh.loadClusterConfig()

    expect(fresh.isOchreEnabled()).toBeFalsy()
    vi.doUnmock("./hosted-session")
  })

  it("throws before the config has been loaded", async () => {
    vi.resetModules()
    const fresh = await import("./cluster-config")

    expect(() => fresh.isOchreEnabled()).toThrow("has not been loaded")
  })
})

describe("isMigrationEnabled", () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it("is off when an older node omits the field", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1", ochreEnabled: true }),
    })

    await loadClusterConfig()

    expect(isMigrationEnabled()).toBeFalsy()
  })

  it("is on when the node reports migration enabled", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1", migrationEnabled: true }),
    })

    await loadClusterConfig()

    expect(isMigrationEnabled()).toBeTruthy()
    expect(isOchreEnabled()).toBeFalsy()
  })

  it("stays off for a hosted session when the node reports migration on", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1", migrationEnabled: true }),
    })
    vi.resetModules()
    vi.doMock("./hosted-session", () => ({
      getHostedSession: () => ({
        account: "000000000001",
        arn: "arn:aws:sts::000000000001:assumed-role/console/user",
        expiration: "2026-12-15T10:00:00Z",
      }),
    }))
    const fresh = await import("./cluster-config")

    await fresh.loadClusterConfig()

    expect(fresh.isMigrationEnabled()).toBeFalsy()
    vi.doUnmock("./hosted-session")
  })

  it("throws before the config has been loaded", async () => {
    vi.resetModules()
    const fresh = await import("./cluster-config")

    expect(() => fresh.isMigrationEnabled()).toThrow("has not been loaded")
  })
})

describe("isHostedSignInEnabled", () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it("is off when the node does not report the flag", async () => {
    mockFetch({ ok: true, json: async () => ({ region: "us-west-1" }) })

    await loadClusterConfig()

    expect(isHostedSignInEnabled()).toBeFalsy()
  })

  it("is on when the node reports an active hosted profile", async () => {
    mockFetch({
      ok: true,
      json: async () => ({ region: "us-west-1", hostedSignIn: true }),
    })

    await loadClusterConfig()

    expect(isHostedSignInEnabled()).toBeTruthy()
  })
})
