import { QueryClientProvider } from "@tanstack/react-query"
import { renderHook, waitFor } from "@testing-library/react"
import type { ReactNode } from "react"
import { beforeEach, describe, expect, it, vi } from "vitest"

import type { SessionCredentials } from "@/lib/auth"
import type { SignedFetchOptions } from "@/lib/signed-fetch"
import { callerIdentityQueryOptions } from "@/queries/sts"
import { createTestQueryClient } from "@/test/render"

const mockGetCredentials = vi.fn<() => SessionCredentials | null>()
const mockStsSend = vi.fn()
const mockSignedFetch = vi.fn<(opts: SignedFetchOptions) => Promise<unknown>>()

// The hosted session account, or null for no hosted session.
interface HostedFixture {
  account: string | null
}

const hosted = vi.hoisted((): HostedFixture => ({ account: null }))

vi.mock("@/lib/auth", () => ({
  getCredentials: () => mockGetCredentials(),
}))

vi.mock("@/lib/hosted-session", () => ({
  getHostedSession: () =>
    hosted.account === null
      ? null
      : {
          account: hosted.account,
          arn: `arn:aws:sts::${hosted.account}:assumed-role/operator/session`,
          expiration: "2026-12-14T23:00:00Z",
        },
}))

vi.mock("@/lib/sts", () => ({
  getStsClient: () => ({ send: mockStsSend }),
}))

vi.mock("@/lib/signed-fetch", () => ({
  signedFetch: async (opts: SignedFetchOptions) => await mockSignedFetch(opts),
  signedAdminFetch: vi.fn(),
}))

vi.mock("@aws-sdk/client-sts", () => ({
  // Constructable stub: `new GetCallerIdentityCommand({})` must not throw.
  GetCallerIdentityCommand: vi.fn(),
}))

import { useAdmin } from "./use-admin"

const sessionCreds = {
  accessKeyId: "ASIAIOSFODNN7EXAMPLE",
  secretAccessKey: "secret",
  sessionToken: "token",
  expiration: new Date(Date.now() + 60 * 60 * 1000).toISOString(),
}

const versionInfo = {
  version: "v1.0.0",
  commit: "abc1234",
  os: "linux",
  arch: "amd64",
  license: "open-source",
}

function renderUseAdmin() {
  const queryClient = createTestQueryClient()

  function wrapper({ children }: { children: ReactNode }) {
    return (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
  }

  return { queryClient, ...renderHook(() => useAdmin(), { wrapper }) }
}

describe("useAdmin", () => {
  beforeEach(() => {
    mockGetCredentials.mockReset()
    mockStsSend.mockReset()
    mockSignedFetch.mockReset()
    hosted.account = null
  })

  it("marks the admin account and fetches the version", async () => {
    mockGetCredentials.mockReturnValue(sessionCreds)
    mockStsSend.mockResolvedValue({
      Account: "000000000001",
      Arn: "arn:aws:iam::000000000001:user/admin",
    })
    mockSignedFetch.mockResolvedValue(versionInfo)

    const { result } = renderUseAdmin()

    await waitFor(() => {
      expect(result.current.version).not.toBeNull()
    })

    expect(result.current.isAdmin).toBeTruthy()
    expect(result.current.version).toStrictEqual(versionInfo)
    expect(result.current.license).toBe("open-source")
    expect(mockSignedFetch).toHaveBeenCalledWith({ action: "GetVersion" })
  })

  it("treats a non-admin account as non-admin and skips the version fetch", async () => {
    mockGetCredentials.mockReturnValue(sessionCreds)
    mockStsSend.mockResolvedValue({
      Account: "000000000002",
      Arn: "arn:aws:iam::000000000002:user/alice",
    })

    const { queryClient, result } = renderUseAdmin()

    await waitFor(() => {
      expect(
        queryClient.getQueryState(callerIdentityQueryOptions.queryKey)?.status,
      ).toBe("success")
    })

    expect(result.current.isAdmin).toBeFalsy()
    expect(result.current.version).toBeNull()
    expect(mockSignedFetch).not.toHaveBeenCalled()
  })

  it("is non-admin when the identity lookup fails", async () => {
    mockGetCredentials.mockReturnValue(sessionCreds)
    mockStsSend.mockRejectedValue(new Error("gateway unreachable"))

    const { result } = renderUseAdmin()

    await waitFor(() => {
      expect(mockStsSend).toHaveBeenCalled()
    })

    expect(result.current.isAdmin).toBeFalsy()
    expect(mockSignedFetch).not.toHaveBeenCalled()
  })

  it("takes admin from the gateway identity of a hosted session", async () => {
    mockGetCredentials.mockReturnValue(null)
    hosted.account = "000000000001"
    mockStsSend.mockResolvedValue({
      Account: "000000000001",
      Arn: "arn:aws:sts::000000000001:assumed-role/operator/session",
    })
    mockSignedFetch.mockResolvedValue(versionInfo)

    const { result } = renderUseAdmin()

    await waitFor(() => {
      expect(result.current.isAdmin).toBeTruthy()
    })

    expect(result.current.hostedOperator).toBeTruthy()
    expect(mockStsSend).toHaveBeenCalledOnce()
    expect(mockSignedFetch).toHaveBeenCalledWith({ action: "GetVersion" })
  })

  it("keeps a hosted session non-admin when the gateway names another account", async () => {
    mockGetCredentials.mockReturnValue(null)
    hosted.account = "000000000002"
    mockStsSend.mockResolvedValue({
      Account: "000000000002",
      Arn: "arn:aws:sts::000000000002:assumed-role/tenant/session",
    })

    const { queryClient, result } = renderUseAdmin()

    await waitFor(() => {
      expect(
        queryClient.getQueryState(callerIdentityQueryOptions.queryKey)?.status,
      ).toBe("success")
    })

    expect(result.current.isAdmin).toBeFalsy()
    expect(mockSignedFetch).not.toHaveBeenCalled()
  })

  it("reports a denied version read once", async () => {
    mockGetCredentials.mockReturnValue(null)
    hosted.account = "000000000001"
    const denied = new Error("not authorized")
    denied.name = "AccessDenied"
    mockSignedFetch.mockRejectedValue(denied)

    const { result } = renderUseAdmin()

    await waitFor(() => {
      expect(result.current.versionError).toBe(denied)
    })

    expect(result.current.version).toBeNull()
    expect(mockSignedFetch).toHaveBeenCalledOnce()
  })

  it("skips the version for a hosted session in another account", () => {
    mockGetCredentials.mockReturnValue(null)
    hosted.account = "000000000002"

    const { result } = renderUseAdmin()

    expect(result.current.hostedOperator).toBeFalsy()
    expect(mockSignedFetch).not.toHaveBeenCalled()
  })

  it("skips the identity lookup when unauthenticated", () => {
    mockGetCredentials.mockReturnValue(null)

    const { result } = renderUseAdmin()

    expect(result.current.isAdmin).toBeFalsy()
    expect(mockStsSend).not.toHaveBeenCalled()
  })
})
