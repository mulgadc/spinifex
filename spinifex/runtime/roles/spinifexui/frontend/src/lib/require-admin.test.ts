import { isRedirect } from "@tanstack/react-router"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { createTestQueryClient } from "@/test/render"

import { clearCredentials, setSessionCredentials } from "./auth"
import type { HostedIdentity } from "./hosted-session"

const mockStsSend = vi.fn()

vi.mock("@/lib/sts", () => ({
  getStsClient: () => ({ send: mockStsSend }),
}))

// The hosted session the mocked module reports.
interface HostedSessionStub {
  identity: HostedIdentity | null
}

const hosted = vi.hoisted((): HostedSessionStub => ({ identity: null }))

vi.mock("@/lib/hosted-session", () => ({
  getHostedSession: () => hosted.identity,
}))

vi.mock("@aws-sdk/client-sts", () => ({
  // Constructable stub: `new GetCallerIdentityCommand({})` must not throw.
  GetCallerIdentityCommand: vi.fn(),
}))

import { requireAdmin, requireNodeViews } from "./require-admin"

async function callGuard(queryClient = createTestQueryClient()) {
  await requireAdmin({ context: { queryClient } })
}

describe("requireAdmin", () => {
  beforeEach(() => {
    mockStsSend.mockReset()
  })

  it("lets the admin account through", async () => {
    mockStsSend.mockResolvedValue({ Account: "000000000001" })

    await expect(callGuard()).resolves.toBeUndefined()
  })

  it("redirects any other account home", async () => {
    mockStsSend.mockResolvedValue({ Account: "000000000002" })

    const guard = callGuard()

    await expect(guard).rejects.toSatisfy(isRedirect)
    await expect(guard).rejects.toMatchObject({ options: { to: "/" } })
  })

  it("propagates a failed identity lookup instead of redirecting", async () => {
    const failure = new Error("gateway unreachable")
    mockStsSend.mockRejectedValue(failure)

    await expect(callGuard()).rejects.toBe(failure)
  })

  it("reuses the cached identity across navigations", async () => {
    mockStsSend.mockResolvedValue({ Account: "000000000001" })
    const queryClient = createTestQueryClient()

    await callGuard(queryClient)
    await callGuard(queryClient)

    expect(mockStsSend).toHaveBeenCalledOnce()
  })
})

async function openNodeViews() {
  await requireNodeViews({ context: { queryClient: createTestQueryClient() } })
}

describe("requireNodeViews", () => {
  beforeEach(() => {
    mockStsSend.mockReset()
    hosted.identity = null
    clearCredentials()
  })

  it("admits a hosted session in the admin account without a key lookup", async () => {
    hosted.identity = {
      account: "000000000001",
      arn: "arn:aws:sts::000000000001:assumed-role/operator/session",
      expiration: "2026-12-15T23:00:00Z",
    }

    await expect(openNodeViews()).resolves.toBeUndefined()
    expect(mockStsSend).not.toHaveBeenCalled()
  })

  it("redirects a hosted session in a tenant account home", async () => {
    hosted.identity = {
      account: "000000000002",
      arn: "arn:aws:sts::000000000002:assumed-role/operator/session",
      expiration: "2026-12-15T23:00:00Z",
    }

    await expect(openNodeViews()).rejects.toMatchObject({
      options: { to: "/" },
    })
  })

  it("checks a key session with the caller identity", async () => {
    setSessionCredentials({
      accessKeyId: "ASIAIOSFODNN7EXAMPLE",
      secretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
      sessionToken: "FwoGZXIvYXdzEBYaD-session-token",
      expiration: new Date(Date.now() + 60 * 60 * 1000).toISOString(),
    })
    mockStsSend.mockResolvedValue({ Account: "000000000002" })

    await expect(openNodeViews()).rejects.toMatchObject({
      options: { to: "/" },
    })
    expect(mockStsSend).toHaveBeenCalledOnce()
  })
})
