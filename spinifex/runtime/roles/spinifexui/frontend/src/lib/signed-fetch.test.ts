import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

import {
  clearCredentials,
  type SessionCredentials,
  setSessionCredentials,
} from "./auth"
import { isStaleCredentialsError } from "./auth-error"
import type { HostedIdentity } from "./hosted-session"
import {
  JSON_CONTENT_TYPE,
  signedAdminFetch,
  SignedFetchError,
  signedFetch,
  signedProxyFetch,
  signedProxyXmlFetch,
  signedStream,
} from "./signed-fetch"

// The hosted session the mocked module reports.
interface HostedSessionStub {
  identity: HostedIdentity | null
}

const hosted = vi.hoisted((): HostedSessionStub => ({ identity: null }))

vi.mock("./hosted-session", () => ({
  getHostedSession: () => hosted.identity,
}))

const credentials: SessionCredentials = {
  accessKeyId: "ASIAIOSFODNN7EXAMPLE",
  secretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
  sessionToken: "FwoGZXIvYXdzEBYaD-session-token",
  expiration: new Date(Date.now() + 60 * 60 * 1000).toISOString(),
}

// Captures the rejection so the test can assert on the error object itself,
// and fails loudly if the request unexpectedly resolves.
async function rejection(promise: Promise<unknown>): Promise<Error> {
  try {
    await promise
  } catch (error) {
    if (error instanceof Error) {
      return error
    }

    throw error
  }

  throw new Error("expected the request to reject")
}

function stubFetch(body: string, status: number) {
  vi.stubGlobal(
    "fetch",
    vi.fn().mockResolvedValue(new Response(body, { status })),
  )
}

function findHeader(
  headers: Record<string, string>,
  name: string,
): string | undefined {
  const lower = name.toLowerCase()

  return Object.entries(headers).find(
    ([key]) => key.toLowerCase() === lower,
  )?.[1]
}

describe("signedFetch", () => {
  beforeEach(() => {
    setSessionCredentials(credentials)
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    clearCredentials()
  })

  it("POSTs the Action= form to the gateway root", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response("{}", { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    await signedFetch({ action: "GetVersion" })

    // SAFETY: sendSigned calls fetch with a string URL and an init object.
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(url).toMatch(/\/proxy\/awsgw\/$/)
    expect(init.body).toBe("Action=GetVersion")
  })

  it("emits X-Amz-Security-Token when the session token is present", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response("{}", { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    await signedFetch({ action: "GetVersion" })

    // SAFETY: sendSigned calls fetch with a string URL and an init object.
    const init = fetchMock.mock.calls[0]?.[1] as RequestInit
    // SAFETY: sendSigned passes headers as a plain object copied from the signer.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "x-amz-security-token")).toBe(
      credentials.sessionToken,
    )
  })

  it("throws a typed error carrying the AWS code from XML <Code>", async () => {
    stubFetch(
      `<?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>InvalidClientTokenId</Code><Message>The X.509 certificate or credentials provided do not exist in our records.</Message></Error></Errors><RequestID>req-1</RequestID></Response>`,
      403,
    )

    const err = await rejection(signedFetch({ action: "GetVersion" }))

    expect(err).toBeInstanceOf(SignedFetchError)
    expect(err).toMatchObject({ name: "InvalidClientTokenId", status: 403 })
    expect(isStaleCredentialsError(err)).toBeTruthy()
  })

  it("falls back to a generic name when the body has no <Code>", async () => {
    stubFetch("internal failure", 500)

    const err = await rejection(signedFetch({ action: "GetVersion" }))

    expect(err).toBeInstanceOf(SignedFetchError)
    expect(err).toMatchObject({ name: "SignedFetchError", status: 500 })
    expect(isStaleCredentialsError(err)).toBeFalsy()
  })

  it("rejects without sending when there is no session", async () => {
    const fetchMock = vi.fn()
    vi.stubGlobal("fetch", fetchMock)
    clearCredentials()

    await expect(signedFetch({ action: "GetVersion" })).rejects.toThrow(
      "Not authenticated",
    )
    expect(fetchMock).not.toHaveBeenCalled()
  })
})

describe("signedAdminFetch", () => {
  beforeEach(() => {
    setSessionCredentials(credentials)
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    clearCredentials()
  })

  it("POSTs a JSON body to /proxy/awsgw/admin/<Method>", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(
        new Response('{"accounts":[],"count":0}', { status: 200 }),
      )

    vi.stubGlobal("fetch", fetchMock)

    await signedAdminFetch({ method: "ListAccounts", body: {} })

    // SAFETY: sendSigned calls fetch with a string URL and an init object.
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(url).toContain("/proxy/awsgw/admin/ListAccounts")
    expect(init.method).toBe("POST")
    expect(init.body).toBe("{}")
    // SAFETY: sendSigned passes headers as a plain object copied from the signer.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "content-type")).toBe("application/json")
  })

  it("defaults a missing body to an empty JSON object", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response("{}", { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    await signedAdminFetch({ method: "ListAccounts" })

    // SAFETY: sendSigned calls fetch with a string URL and an init object.
    const init = fetchMock.mock.calls[0]?.[1] as RequestInit
    expect(init.body).toBe("{}")
  })

  it("decodes the /admin JSON error envelope", async () => {
    stubFetch(
      '{"error":{"code":"AccessDenied","message":"not the super-admin account"},"requestId":"req-1"}',
      403,
    )

    const err = await rejection(signedAdminFetch({ method: "ListAccounts" }))

    expect(err).toBeInstanceOf(SignedFetchError)
    expect(err).toMatchObject({ name: "AccessDenied", status: 403 })
    expect(err.message).toContain("not the super-admin account")
  })

  it("falls back to a generic name when the body is not the envelope", async () => {
    stubFetch("gateway unavailable", 503)

    const err = await rejection(signedAdminFetch({ method: "ListAccounts" }))

    expect(err).toBeInstanceOf(SignedFetchError)
    expect(err).toMatchObject({ name: "SignedFetchError", status: 503 })
  })
})

describe("signedProxyXmlFetch", () => {
  beforeEach(() => {
    setSessionCredentials(credentials)
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    clearCredentials()
  })

  const PATH = "/2013-04-01/hostedzone/Z1/activation"

  it("sends a GET with no body or content type, signed for the named service", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response("<Root><Value>1</Value></Root>"))

    vi.stubGlobal("fetch", fetchMock)

    const doc = await signedProxyXmlFetch({
      label: "GetHostedZoneActivation",
      service: "route53",
      method: "GET",
      path: PATH,
    })

    // SAFETY: sendSigned calls fetch with a string URL and an init object.
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(url).toMatch(
      /\/proxy\/awsgw\/2013-04-01\/hostedzone\/Z1\/activation$/,
    )
    expect(init.method).toBe("GET")
    expect(init.body).toBeUndefined()
    // SAFETY: sendSigned passes headers as a plain object copied from the signer.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "content-type")).toBeUndefined()
    expect(findHeader(headers, "authorization")).toContain(
      "/route53/aws4_request",
    )
    expect(doc.documentElement.localName).toBe("Root")
    expect(doc.documentElement.textContent).toBe("1")
  })

  it("sends a POST with an empty body when none is given", async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response("<Root/>"))

    vi.stubGlobal("fetch", fetchMock)

    await signedProxyXmlFetch({
      label: "VerifyHostedZoneDelegation",
      service: "route53",
      path: PATH,
    })

    // SAFETY: sendSigned calls fetch with a string URL and an init object.
    const init = fetchMock.mock.calls[0]?.[1] as RequestInit
    expect(init.method).toBe("POST")
    expect(init.body).toBeUndefined()
  })

  it("throws the Route 53 error code from an ErrorResponse body", async () => {
    stubFetch(
      `<?xml version="1.0"?><ErrorResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><Error><Type>Sender</Type><Code>NoSuchHostedZone</Code><Message>No hosted zone found with ID: Z1</Message></Error><RequestId>r</RequestId></ErrorResponse>`,
      404,
    )

    const err = await rejection(
      signedProxyXmlFetch({
        label: "GetHostedZoneActivation",
        service: "route53",
        method: "GET",
        path: PATH,
      }),
    )

    expect(err).toBeInstanceOf(SignedFetchError)
    expect(err).toMatchObject({ name: "NoSuchHostedZone", status: 404 })
    expect(err.message).toContain("No hosted zone found with ID: Z1")
  })

  it("rejects a response that is not XML", async () => {
    stubFetch("<unclosed", 200)

    const err = await rejection(
      signedProxyXmlFetch({
        label: "GetHostedZoneActivation",
        service: "route53",
        method: "GET",
        path: PATH,
      }),
    )

    expect(err).toBeInstanceOf(SignedFetchError)
    expect(err.message).toContain("not valid XML")
  })
})

describe("signedFetch with a hosted session", () => {
  beforeEach(() => {
    hosted.identity = {
      account: "000000000001",
      arn: "arn:aws:sts::000000000001:assumed-role/operator/session",
      expiration: new Date(Date.now() + 60 * 60 * 1000).toISOString(),
    }
  })
  afterEach(() => {
    hosted.identity = null
    vi.unstubAllGlobals()
    clearCredentials()
  })

  it.each([
    "GetNodes",
    "GetVMs",
    "GetNodeFacts",
    "StartNetworkTest",
    "DescribeNetworkTests",
    "GetVersion",
  ])("sends %s unsigned with the session cookie", async (action) => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response('{"ok":true}', { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    // The body parses in the fetch realm, so compare its JSON text.
    expect(JSON.stringify(await signedFetch({ action }))).toBe('{"ok":true}')

    // SAFETY: the hosted read calls fetch with a string URL and an init object.
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(url).toMatch(/\/proxy\/awsgw\/$/)
    expect(init.body).toBe(`Action=${action}`)
    expect(init.credentials).toBe("same-origin")
    // SAFETY: the hosted read sets headers as a plain object.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "authorization")).toBeUndefined()
    expect(findHeader(headers, "x-spx-service")).toBeUndefined()
  })

  it("shows a gateway denial as the AWS error code", async () => {
    stubFetch(
      "<ErrorResponse><Error><Code>AccessDenied</Code><Message>denied</Message></Error></ErrorResponse>",
      403,
    )

    const error = await rejection(signedFetch({ action: "GetNodes" }))

    expect(error).toBeInstanceOf(SignedFetchError)
    expect(error.name).toBe("AccessDenied")
  })

  it("streams node metrics unsigned and passes the abort signal", async () => {
    const body = "id: 1\nevent: sample\ndata: {}\n\n"

    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response(body, { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    const controller = new AbortController()

    const response = await signedStream({
      action: "GetNodeMetrics",
      params: { NodeId: "node1" },
      signal: controller.signal,
    })

    await expect(response.text()).resolves.toBe(body)
    // SAFETY: the hosted send calls fetch with a string URL and an init object.
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(url).toMatch(/\/proxy\/awsgw\/$/)
    expect(init.body).toBe("Action=GetNodeMetrics&NodeId=node1")
    expect(init.credentials).toBe("same-origin")
    expect(init.signal).toBe(controller.signal)
    // SAFETY: the hosted send sets headers as a plain object.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "authorization")).toBeUndefined()
  })

  it("shows a refused metrics stream as the AWS error code", async () => {
    stubFetch(
      "<ErrorResponse><Error><Code>AccessDenied</Code><Message>denied</Message></Error></ErrorResponse>",
      403,
    )

    const error = await rejection(
      signedStream({ action: "GetNodeMetrics", params: { NodeId: "node1" } }),
    )

    expect(error).toBeInstanceOf(SignedFetchError)
    expect(error.name).toBe("AccessDenied")
  })

  it("sends any other operator action unsigned", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response('{"ok":true}', { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    expect(
      JSON.stringify(await signedFetch({ action: "GetStorageStatus" })),
    ).toBe('{"ok":true}')
    // SAFETY: the hosted send calls fetch with a string URL and an init object.
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(init.body).toBe("Action=GetStorageStatus")
  })

  it("sends an admin REST call unsigned with a JSON body", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response('{"ok":true}', { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    await signedAdminFetch({ method: "GetThing", body: { id: "x" } })

    // SAFETY: the hosted send calls fetch with a string URL and an init object.
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(url).toMatch(/\/proxy\/awsgw\/admin\/GetThing$/)
    expect(init.method).toBe("POST")
    expect(init.body).toBe('{"id":"x"}')
    expect(init.credentials).toBe("same-origin")
    // SAFETY: the hosted send sets headers as a plain object.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "content-type")).toBe("application/json")
    expect(findHeader(headers, "authorization")).toBeUndefined()
    expect(findHeader(headers, "x-spx-service")).toBeUndefined()
  })

  it("sends a JSON-1.1 target call unsigned", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response("{}", { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    await signedProxyFetch({
      label: "Provision",
      service: "ecs",
      contentType: JSON_CONTENT_TYPE,
      target: "AmazonEC2ContainerServiceV20141113.Provision",
      body: "{}",
    })

    // SAFETY: the hosted send calls fetch with a string URL and an init object.
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    // SAFETY: the hosted send sets headers as a plain object.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "x-amz-target")).toBe(
      "AmazonEC2ContainerServiceV20141113.Provision",
    )
    expect(findHeader(headers, "content-type")).toBe(JSON_CONTENT_TYPE)
    expect(findHeader(headers, "authorization")).toBeUndefined()
    expect(findHeader(headers, "x-amz-date")).toBeUndefined()
  })

  it("sends a REST-XML GET unsigned with no body", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response("<ok/>", { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    await signedProxyXmlFetch({
      label: "Get",
      service: "route53",
      method: "GET",
      path: "/2013-04-01/hostedzone/Z1/activation",
    })

    // SAFETY: the hosted send calls fetch with a string URL and an init object.
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    expect(url).toMatch(
      /\/proxy\/awsgw\/2013-04-01\/hostedzone\/Z1\/activation$/,
    )
    expect(init.method).toBe("GET")
    expect(init.body).toBeUndefined()
    // SAFETY: the hosted send sets headers as a plain object.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "authorization")).toBeUndefined()
  })

  it("refuses with neither keys nor a hosted session", async () => {
    hosted.identity = null
    const fetchMock = vi.fn()

    vi.stubGlobal("fetch", fetchMock)

    const error = await rejection(signedFetch({ action: "GetStorageStatus" }))

    expect(error.message).toBe("Not authenticated")
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it("signs the read when key credentials are present", async () => {
    setSessionCredentials(credentials)

    const fetchMock = vi
      .fn()
      .mockResolvedValue(new Response("{}", { status: 200 }))

    vi.stubGlobal("fetch", fetchMock)

    await signedFetch({ action: "GetNodes" })

    // SAFETY: sendSigned calls fetch with a string URL and an init object.
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit]
    // SAFETY: sendSigned passes the signed headers as a plain object.
    const headers = init.headers as Record<string, string>
    expect(findHeader(headers, "authorization")).toContain(
      "/spinifex/aws4_request",
    )
  })
})
