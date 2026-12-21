import { ACMClient } from "@aws-sdk/client-acm"
import { BedrockClient } from "@aws-sdk/client-bedrock"
import { BedrockAgentClient } from "@aws-sdk/client-bedrock-agent"
import { BedrockAgentRuntimeClient } from "@aws-sdk/client-bedrock-agent-runtime"
import { BedrockRuntimeClient } from "@aws-sdk/client-bedrock-runtime"
import { EC2Client } from "@aws-sdk/client-ec2"
import { ECRClient } from "@aws-sdk/client-ecr"
import { ECSClient } from "@aws-sdk/client-ecs"
import { EKSClient } from "@aws-sdk/client-eks"
import { ElasticLoadBalancingV2Client } from "@aws-sdk/client-elastic-load-balancing-v2"
import { IAMClient } from "@aws-sdk/client-iam"
import { RDSClient } from "@aws-sdk/client-rds"
import { Route53Client } from "@aws-sdk/client-route-53"
import { S3Client } from "@aws-sdk/client-s3"
import { XhrHttpHandler } from "@aws-sdk/xhr-http-handler"
import { HttpRequest, HttpResponse } from "@smithy/protocol-http"

import { getCredentials } from "./auth"
import { getRegion } from "./cluster-config"
import { getHostedSession } from "./hosted-session"

// SDK signs against the real backend host so the SigV4 signature includes
// the correct Host header value. Middleware rewrites the outgoing URL
// to route through the same-origin reverse proxy after signing is complete.
const AWSGW_SIGN_ENDPOINT = `${window.location.protocol}//localhost:9999`
const S3_SIGN_ENDPOINT = `${window.location.protocol}//localhost:8443`

// Cached singleton clients
let ec2Client: EC2Client | null = null
let eksClient: EKSClient | null = null
let elbv2Client: ElasticLoadBalancingV2Client | null = null
let acmClient: ACMClient | null = null
let iamClient: IAMClient | null = null
let s3Client: S3Client | null = null
let s3SingleAttemptClient: S3Client | null = null
let ecrClient: ECRClient | null = null
let ecsClient: ECSClient | null = null
let rdsClient: RDSClient | null = null
let route53Client: Route53Client | null = null
let bedrockAgentClient: BedrockAgentClient | null = null
let bedrockAgentRuntimeClient: BedrockAgentRuntimeClient | null = null
let bedrockClient: BedrockClient | null = null
let bedrockRuntimeClient: BedrockRuntimeClient | null = null

// A hosted session signs on the server, so the SDK sends the request unsigned.
const hostedNoAuth = {
  httpAuthSchemes: [
    {
      schemeId: "smithy.api#noAuth",
      // oxlint-disable-next-line eslint/require-await -- the SDK identity provider interface returns a promise
      identityProvider: () => async () => ({}),
      // oxlint-disable-next-line eslint/require-await -- the SDK signer interface returns a promise
      signer: { sign: async (request: HttpRequest) => request },
    },
  ],
  httpAuthSchemeProvider: () => [{ schemeId: "smithy.api#noAuth" }],
}

// authConfig picks the config fragment that decides how the SDK
// authenticates: browser-held keys sign in the browser, a hosted session sends
// unsigned and the console server signs.
export function authConfig() {
  const credentials = getCredentials()

  if (credentials) {
    return {
      credentials: {
        accessKeyId: credentials.accessKeyId,
        secretAccessKey: credentials.secretAccessKey,
        sessionToken: credentials.sessionToken,
      },
    }
  }

  if (getHostedSession()) {
    return hostedNoAuth
  }

  throw new Error("AWS credentials not configured")
}

// proxyRewrite points a signed (or unsigned) SDK request at a same-origin
// proxy once the SDK has finished with the real backend host. It rewrites a
// copy, because the retry middleware sends the same request on each attempt.
export const proxyRewrite =
  (prefix: string) =>
  <A extends { request: unknown }, R>(next: (args: A) => Promise<R>) =>
    async function rewritten(args: A): Promise<R> {
      if (!HttpRequest.isInstance(args.request)) {
        return await next(args)
      }

      const request = HttpRequest.clone(args.request)
      request.hostname = window.location.hostname
      request.port = Number(window.location.port) || 443
      request.path = `${prefix}${request.path}`

      return await next({ ...args, request })
    }

const gatewayRewrite = proxyRewrite("/proxy/awsgw")

export const GATEWAY_REWRITE_OPTIONS = {
  step: "finalizeRequest",
  name: "proxyRewrite",
  override: true,
} as const

export function getEc2Client(): EC2Client {
  if (!ec2Client) {
    ec2Client = new EC2Client({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    ec2Client.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return ec2Client
}

export function getEksClient(): EKSClient {
  if (!eksClient) {
    eksClient = new EKSClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    eksClient.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return eksClient
}

export function getElbv2Client(): ElasticLoadBalancingV2Client {
  if (!elbv2Client) {
    elbv2Client = new ElasticLoadBalancingV2Client({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    elbv2Client.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return elbv2Client
}

export function getAcmClient(): ACMClient {
  if (!acmClient) {
    acmClient = new ACMClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    acmClient.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return acmClient
}

export function getIamClient(): IAMClient {
  if (!iamClient) {
    iamClient = new IAMClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    iamClient.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return iamClient
}

export function getEcrClient(): ECRClient {
  if (!ecrClient) {
    ecrClient = new ECRClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    ecrClient.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return ecrClient
}

export function getEcsClient(): ECSClient {
  if (!ecsClient) {
    ecsClient = new ECSClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    ecsClient.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return ecsClient
}

export function getRdsClient(): RDSClient {
  if (!rdsClient) {
    rdsClient = new RDSClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      ...authConfig(),
    })
    rdsClient.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return rdsClient
}

// Route 53 is a global service: the SDK signs it for us-east-1, which the
// gateway accepts alongside its own region.
const ROUTE53_SIGNING_REGION = "us-east-1"

export function getRoute53Client(): Route53Client {
  if (!route53Client) {
    route53Client = new Route53Client({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: ROUTE53_SIGNING_REGION,
      ...authConfig(),
    })
    route53Client.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return route53Client
}

// The console server sends a hosted object's stored Cache-Control in this
// header, as the reply itself is never cached.
const OBJECT_CACHE_CONTROL_HEADER = "x-spx-object-cache-control"

// showStoredCacheControl reports the stored Cache-Control of a hosted object
// HEAD instead of the no-store policy of the reply. It is absent when the
// object has none.
const showStoredCacheControl =
  <A, R extends { output: unknown; response: unknown }>(
    handler: (args: A) => Promise<R>,
    context: { commandName?: string },
  ) =>
  async (args: A): Promise<R> => {
    const result = await handler(args)

    if (
      context.commandName === "HeadObjectCommand" &&
      HttpResponse.isInstance(result.response)
    ) {
      const headers = Object.fromEntries(
        Object.entries(result.response.headers).map(([k, v]) => [
          k.toLowerCase(),
          v,
        ]),
      )

      // SAFETY: HeadObject output is an object with an optional CacheControl.
      // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- the generic output is HeadObjectOutput here
      const output = result.output as { CacheControl?: string }
      output.CacheControl = headers[OBJECT_CACHE_CONTROL_HEADER] || undefined
    }

    return result
  }

function newS3Client(
  requestHandler?: XhrHttpHandler,
  maxAttempts?: number,
): S3Client {
  const auth = authConfig()

  const client = new S3Client({
    endpoint: S3_SIGN_ENDPOINT,
    region: getRegion(),
    ...auth,
    forcePathStyle: true,
    requestHandler,
    maxAttempts,
    // A hosted request is unsigned and the server signs it with an unsigned
    // payload, so the SDK adds no checksum header, trailer or chunked framing.
    ...(auth === hostedNoAuth && {
      requestChecksumCalculation: "WHEN_REQUIRED" as const,
      responseChecksumValidation: "WHEN_REQUIRED" as const,
    }),
  })

  // Remove trailing slashes from request paths to fix compatibility with
  // path-style S3 endpoints where a trailing slash causes the request to
  // be interpreted as GetObject instead of ListObjects
  client.middlewareStack.add(
    (next) => async (args) => {
      if (
        HttpRequest.isInstance(args.request) &&
        args.request.path.endsWith("/") &&
        args.request.path !== "/"
      ) {
        args.request.path = args.request.path.slice(0, -1)
      }

      return await next(args)
    },
    { step: "build", name: "removeTrailingSlash" },
  )
  client.middlewareStack.add(proxyRewrite("/proxy/s3"), GATEWAY_REWRITE_OPTIONS)

  if (auth === hostedNoAuth) {
    client.middlewareStack.addRelativeTo(showStoredCacheControl, {
      relation: "before",
      toMiddleware: "deserializerMiddleware",
      name: "showStoredCacheControl",
    })
  }

  return client
}

export function getS3Client(): S3Client {
  s3Client ??= newS3Client()

  return s3Client
}

// For a write that must not be sent twice: after a 502 from the proxy the
// write may already be done, and a retry could replace a newer object.
export function getS3SingleAttemptClient(): S3Client {
  s3SingleAttemptClient ??= newS3Client(undefined, 1)

  return s3SingleAttemptClient
}

// A client of its own per upload: XHR reports bytes sent as they go, and the
// upload's progress listener hears every request on its client's handler.
export function createS3UploadClient(): S3Client {
  return newS3Client(new XhrHttpHandler({}))
}

export function getBedrockAgentClient(): BedrockAgentClient {
  if (!bedrockAgentClient) {
    const credentials = getCredentials()

    if (!credentials) {
      throw new Error("AWS credentials not configured")
    }

    bedrockAgentClient = new BedrockAgentClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      credentials: {
        accessKeyId: credentials.accessKeyId,
        secretAccessKey: credentials.secretAccessKey,
        sessionToken: credentials.sessionToken,
      },
    })
    bedrockAgentClient.middlewareStack.add(
      gatewayRewrite,
      GATEWAY_REWRITE_OPTIONS,
    )
  }

  return bedrockAgentClient
}

export function getBedrockAgentRuntimeClient(): BedrockAgentRuntimeClient {
  if (!bedrockAgentRuntimeClient) {
    const credentials = getCredentials()

    if (!credentials) {
      throw new Error("AWS credentials not configured")
    }

    bedrockAgentRuntimeClient = new BedrockAgentRuntimeClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      credentials: {
        accessKeyId: credentials.accessKeyId,
        secretAccessKey: credentials.secretAccessKey,
        sessionToken: credentials.sessionToken,
      },
    })
    bedrockAgentRuntimeClient.middlewareStack.add(
      gatewayRewrite,
      GATEWAY_REWRITE_OPTIONS,
    )
  }

  return bedrockAgentRuntimeClient
}

export function getBedrockClient(): BedrockClient {
  if (!bedrockClient) {
    const credentials = getCredentials()

    if (!credentials) {
      throw new Error("AWS credentials not configured")
    }

    bedrockClient = new BedrockClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      credentials: {
        accessKeyId: credentials.accessKeyId,
        secretAccessKey: credentials.secretAccessKey,
        sessionToken: credentials.sessionToken,
      },
    })
    bedrockClient.middlewareStack.add(gatewayRewrite, GATEWAY_REWRITE_OPTIONS)
  }

  return bedrockClient
}

export function getBedrockRuntimeClient(): BedrockRuntimeClient {
  if (!bedrockRuntimeClient) {
    const credentials = getCredentials()

    if (!credentials) {
      throw new Error("AWS credentials not configured")
    }

    bedrockRuntimeClient = new BedrockRuntimeClient({
      endpoint: AWSGW_SIGN_ENDPOINT,
      region: getRegion(),
      credentials: {
        accessKeyId: credentials.accessKeyId,
        secretAccessKey: credentials.secretAccessKey,
        sessionToken: credentials.sessionToken,
      },
    })
    bedrockRuntimeClient.middlewareStack.add(
      gatewayRewrite,
      GATEWAY_REWRITE_OPTIONS,
    )
  }

  return bedrockRuntimeClient
}

// Call on logout to clear cached clients
export function clearClients(): void {
  ec2Client = null
  eksClient = null
  elbv2Client = null
  acmClient = null
  iamClient = null
  s3Client = null
  s3SingleAttemptClient = null
  ecrClient = null
  ecsClient = null
  rdsClient = null
  route53Client = null
  bedrockAgentClient = null
  bedrockAgentRuntimeClient = null
  bedrockClient = null
  bedrockRuntimeClient = null
}
