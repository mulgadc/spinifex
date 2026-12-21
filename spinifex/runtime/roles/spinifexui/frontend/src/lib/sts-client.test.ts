import { GetCallerIdentityCommand } from "@aws-sdk/client-sts"
import type { HttpRequest } from "@smithy/protocol-http"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

interface AuthState {
  credentials: { accessKeyId: string; secretAccessKey: string } | null
  hosted: { account: string; arn: string; expiration: string } | null
}

const auth = vi.hoisted((): AuthState => ({ credentials: null, hosted: null }))

vi.mock("./auth", () => ({ getCredentials: () => auth.credentials }))

vi.mock("./hosted-session", () => ({ getHostedSession: () => auth.hosted }))

vi.mock("./cluster-config", () => ({ getRegion: () => "ap-southeast-2" }))

async function sentGetCallerIdentity(): Promise<HttpRequest> {
  const { getStsClient } = await import("./sts")
  const client = getStsClient()
  let sent: HttpRequest | undefined

  // oxlint-disable-next-line eslint/require-await -- the SDK handler interface returns a promise
  vi.spyOn(client.config.requestHandler, "handle").mockImplementation(
    async (request) => {
      sent = request
      throw new Error("captured")
    },
  )
  await client.send(new GetCallerIdentityCommand({})).catch(() => null)

  if (!sent) {
    throw new Error("no request was sent")
  }

  return sent
}

describe("getStsClient", () => {
  beforeEach(() => {
    vi.resetModules()
    auth.credentials = null
    auth.hosted = null
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it("sends GetCallerIdentity unsigned for a hosted session", async () => {
    auth.hosted = {
      account: "000000000001",
      arn: "arn:aws:sts::000000000001:assumed-role/admin/session",
      expiration: "2026-12-14T23:00:00Z",
    }

    const request = await sentGetCallerIdentity()

    expect(request.path).toBe("/proxy/awsgw/")
    expect(request.headers.authorization).toBeUndefined()
    expect(request.headers["x-amz-security-token"]).toBeUndefined()
    expect(request.headers["x-spx-service"]).toBeUndefined()
  })

  it("signs GetCallerIdentity with stored keys", async () => {
    auth.credentials = {
      accessKeyId: "AKIAEXAMPLEKEY000001",
      secretAccessKey: "example-secret",
    }

    const request = await sentGetCallerIdentity()

    expect(request.headers.authorization).toContain("/sts/aws4_request")
  })

  it("refuses without keys or a hosted session", async () => {
    const { getStsClient } = await import("./sts")

    expect(() => getStsClient()).toThrow("AWS credentials not configured")
  })
})
