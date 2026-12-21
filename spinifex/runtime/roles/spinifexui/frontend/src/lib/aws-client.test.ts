import { ListCertificatesCommand } from "@aws-sdk/client-acm"
import { DescribeInstancesCommand } from "@aws-sdk/client-ec2"
import { DescribeRepositoriesCommand } from "@aws-sdk/client-ecr"
import { ListClustersCommand as EcsListClustersCommand } from "@aws-sdk/client-ecs"
import { ListClustersCommand as EksListClustersCommand } from "@aws-sdk/client-eks"
import { DescribeLoadBalancersCommand } from "@aws-sdk/client-elastic-load-balancing-v2"
import { ListUsersCommand } from "@aws-sdk/client-iam"
import { DescribeDBInstancesCommand } from "@aws-sdk/client-rds"
import { ListHostedZonesCommand } from "@aws-sdk/client-route-53"
import {
  HeadObjectCommand,
  ListObjectsV2Command,
  PutObjectCommand,
  type S3Client,
} from "@aws-sdk/client-s3"
import { type HttpRequest, HttpResponse } from "@smithy/protocol-http"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

interface AuthState {
  credentials: {
    accessKeyId: string
    secretAccessKey: string
    sessionToken?: string
  } | null
  hosted: { account: string; arn: string; expiration: string } | null
}

const auth = vi.hoisted((): AuthState => ({ credentials: null, hosted: null }))

vi.mock("./auth", () => ({ getCredentials: () => auth.credentials }))

vi.mock("./hosted-session", () => ({ getHostedSession: () => auth.hosted }))

vi.mock("./cluster-config", () => ({ getRegion: () => "ap-southeast-2" }))

const HOSTED = {
  account: "000000000001",
  arn: "arn:aws:sts::000000000001:assumed-role/admin/session",
  expiration: "2026-12-14T23:00:00Z",
}

const KEYS = {
  accessKeyId: "AKIAEXAMPLEKEY000001",
  secretAccessKey: "example-secret",
}

// SdkCommand is any command instance an SDK client accepts.
interface SdkCommand {
  input: unknown
}

interface Sendable {
  config: { requestHandler: unknown }
  send: (command: never) => Promise<unknown>
}

// Sends one command and returns the request as it leaves the SDK.
async function sentBy(
  client: Sendable,
  command: SdkCommand,
): Promise<HttpRequest> {
  let sent: HttpRequest | undefined

  // SAFETY: every SDK request handler exposes handle(request).
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- the handler type differs per client
  const handler = client.config.requestHandler as {
    handle: (request: HttpRequest) => Promise<never>
  }

  // oxlint-disable-next-line eslint/require-await -- the SDK handler interface returns a promise
  vi.spyOn(handler, "handle").mockImplementation(async (request) => {
    sent = request
    throw new Error("captured")
  })
  // SAFETY: the command matches the client it is sent through.
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- command types differ per client
  await client.send(command as never).catch(() => null)

  if (!sent) {
    throw new Error("no request was sent")
  }

  return sent
}

// Sends one command whose first attempt gets a 500 and returns the path of
// each attempt as it leaves the SDK.
async function pathsOnRetry(
  client: Sendable,
  command: SdkCommand,
): Promise<string[]> {
  const paths: string[] = []

  // SAFETY: every SDK request handler exposes handle(request).
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- the handler type differs per client
  const handler = client.config.requestHandler as {
    handle: (request: HttpRequest) => Promise<{ response: HttpResponse }>
  }

  // oxlint-disable-next-line eslint/require-await -- the SDK handler interface returns a promise
  vi.spyOn(handler, "handle").mockImplementation(async (request) => {
    paths.push(request.path)

    if (paths.length > 1) {
      throw new Error("captured")
    }

    return {
      response: new HttpResponse({
        statusCode: 500,
        headers: {},
        body: new Uint8Array(),
      }),
    }
  })
  // SAFETY: the command matches the client it is sent through.
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- command types differ per client
  await client.send(command as never).catch(() => null)

  return paths
}

// Sends HeadObject through the S3 client, answers it with the given reply
// headers, and returns the CacheControl the SDK reports.
async function headWith(
  headers: Record<string, string>,
): Promise<string | undefined> {
  const mod = await import("./aws-client")
  const client = mod.getS3Client()
  const sendable: Sendable = client

  // SAFETY: every SDK request handler exposes handle(request).
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- the handler type differs per client
  const handler = sendable.config.requestHandler as {
    handle: () => Promise<{ response: HttpResponse }>
  }

  // oxlint-disable-next-line eslint/require-await -- the SDK handler interface returns a promise
  vi.spyOn(handler, "handle").mockImplementation(async () => ({
    response: new HttpResponse({
      statusCode: 200,
      headers,
      body: new Uint8Array(),
    }),
  }))

  const out = await client.send(
    new HeadObjectCommand({ Bucket: "b", Key: "k" }),
  )

  return out.CacheControl
}

type AwsClientModule = typeof import("./aws-client")

interface Built {
  client: Sendable
  command: SdkCommand
}

type Factory = (mod: AwsClientModule) => Built

const families: [string, Factory, string][] = [
  [
    "EC2 (Query)",
    (mod) => ({
      client: mod.getEc2Client(),
      command: new DescribeInstancesCommand({}),
    }),
    "ec2",
  ],
  [
    "IAM (Query)",
    (mod) => ({
      client: mod.getIamClient(),
      command: new ListUsersCommand({}),
    }),
    "iam",
  ],
  [
    "ELBv2 (Query)",
    (mod) => ({
      client: mod.getElbv2Client(),
      command: new DescribeLoadBalancersCommand({}),
    }),
    "elasticloadbalancing",
  ],
  [
    "RDS (Query)",
    (mod) => ({
      client: mod.getRdsClient(),
      command: new DescribeDBInstancesCommand({}),
    }),
    "rds",
  ],
  [
    "ACM (JSON 1.1)",
    (mod) => ({
      client: mod.getAcmClient(),
      command: new ListCertificatesCommand({}),
    }),
    "acm",
  ],
  [
    "ECR (JSON 1.1)",
    (mod) => ({
      client: mod.getEcrClient(),
      command: new DescribeRepositoriesCommand({}),
    }),
    "ecr",
  ],
  [
    "ECS (JSON 1.1)",
    (mod) => ({
      client: mod.getEcsClient(),
      command: new EcsListClustersCommand({}),
    }),
    "ecs",
  ],
  [
    "EKS (REST JSON)",
    (mod) => ({
      client: mod.getEksClient(),
      command: new EksListClustersCommand({}),
    }),
    "eks",
  ],
  [
    "Route 53 (REST XML)",
    (mod) => ({
      client: mod.getRoute53Client(),
      command: new ListHostedZonesCommand({}),
    }),
    "route53",
  ],
]

describe.each(families)("%s client", (_name, build, service) => {
  beforeEach(() => {
    vi.resetModules()
    auth.credentials = null
    auth.hosted = null
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it("sends a hosted session request unsigned with no service selector", async () => {
    auth.hosted = HOSTED
    const { client, command } = build(await import("./aws-client"))

    const request = await sentBy(client, command)

    expect(request.path.startsWith("/proxy/awsgw/")).toBeTruthy()

    for (const header of [
      "authorization",
      "x-amz-security-token",
      "x-amz-date",
      "x-amz-content-sha256",
      "x-spx-service",
    ]) {
      expect(request.headers[header]).toBeUndefined()
    }
  })

  it("keeps the access-key path signed in the browser", async () => {
    auth.credentials = KEYS
    const { client, command } = build(await import("./aws-client"))

    const request = await sentBy(client, command)

    expect(request.path.startsWith("/proxy/awsgw/")).toBeTruthy()
    expect(request.headers.authorization).toContain(`/aws4_request`)
    expect(request.headers.authorization).toContain(`/${service}/`)
    expect(request.headers["x-spx-service"]).toBeUndefined()
  })

  it("refuses without keys or a hosted session", async () => {
    const mod = await import("./aws-client")

    expect(() => build(mod)).toThrow("AWS credentials not configured")
  })

  it.each([
    ["hosted", () => (auth.hosted = HOSTED)],
    ["access-key", () => (auth.credentials = KEYS)],
  ])("retries a %s request on the same proxy path", async (_mode, signIn) => {
    signIn()
    const { client, command } = build(await import("./aws-client"))

    const paths = await pathsOnRetry(client, command)

    expect(paths).toHaveLength(2)
    expect(paths[0]?.startsWith("/proxy/awsgw/")).toBeTruthy()
    expect(paths[0]?.startsWith("/proxy/awsgw/proxy/")).toBeFalsy()
    expect(paths[1]).toBe(paths[0])
  })
})

describe("S3 clients", () => {
  beforeEach(() => {
    vi.resetModules()
    auth.credentials = null
    auth.hosted = null
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it("shows a hosted object's stored Cache-Control, not the reply policy", async () => {
    auth.hosted = HOSTED

    await expect(
      headWith({
        "cache-control": "no-store",
        "x-spx-object-cache-control": "max-age=60",
      }),
    ).resolves.toBe("max-age=60")
  })

  it("leaves Cache-Control absent when a hosted object has none", async () => {
    auth.hosted = HOSTED

    await expect(
      headWith({ "cache-control": "no-store" }),
    ).resolves.toBeUndefined()
  })

  it("keeps the access-key Cache-Control as the reply sends it", async () => {
    auth.credentials = KEYS

    await expect(
      headWith({
        "cache-control": "max-age=60",
        "x-spx-object-cache-control": "forged",
      }),
    ).resolves.toBe("max-age=60")
  })

  const sends: [string, (client: S3Client) => SdkCommand, string][] = [
    ["list", () => new ListObjectsV2Command({ Bucket: "b" }), "/proxy/s3/b"],
    [
      "put",
      () => new PutObjectCommand({ Bucket: "b", Key: "k/o.txt", Body: "hi" }),
      "/proxy/s3/b/k/o.txt",
    ],
  ]

  it.each(sends)(
    "sends a hosted %s unsigned with no checksum framing",
    async (_name, command, path) => {
      auth.hosted = HOSTED
      const { getS3Client } = await import("./aws-client")
      const client = getS3Client()

      const request = await sentBy(client, command(client))

      expect(request.path).toBe(path)

      for (const header of [
        "authorization",
        "x-amz-security-token",
        "x-amz-date",
        "x-amz-content-sha256",
        "x-amz-sdk-checksum-algorithm",
        "x-amz-trailer",
        "content-encoding",
      ]) {
        expect(request.headers[header]).toBeUndefined()
      }
    },
  )

  it("builds an unsigned multipart upload client for a hosted session", async () => {
    auth.hosted = HOSTED
    const { createS3UploadClient } = await import("./aws-client")
    const client = createS3UploadClient()

    await expect(client.config.requestChecksumCalculation()).resolves.toBe(
      "WHEN_REQUIRED",
    )
    await expect(client.config.responseChecksumValidation()).resolves.toBe(
      "WHEN_REQUIRED",
    )
  })

  it("signs a keyed request in the browser", async () => {
    auth.credentials = KEYS
    const { getS3Client } = await import("./aws-client")
    const client = getS3Client()

    const request = await sentBy(
      client,
      new ListObjectsV2Command({ Bucket: "b" }),
    )

    expect(request.path).toBe("/proxy/s3/b")
    expect(request.headers.authorization).toContain("/s3/aws4_request")
  })

  it("refuses without keys or a hosted session", async () => {
    const { getS3Client, createS3UploadClient } = await import("./aws-client")

    expect(() => getS3Client()).toThrow("AWS credentials not configured")
    expect(() => createS3UploadClient()).toThrow(
      "AWS credentials not configured",
    )
  })
})

describe("Bedrock clients", () => {
  beforeEach(() => {
    vi.resetModules()
    auth.credentials = null
    auth.hosted = HOSTED
  })

  it("still require keys in a hosted session", async () => {
    const { getBedrockClient } = await import("./aws-client")

    expect(() => getBedrockClient()).toThrow("AWS credentials not configured")
  })
})
