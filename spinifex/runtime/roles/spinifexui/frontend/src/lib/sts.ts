import { GetSessionTokenCommand, STSClient } from "@aws-sdk/client-sts"

import type { AwsCredentialsInput, SessionCredentials } from "./auth"
import { authConfig, GATEWAY_REWRITE_OPTIONS, proxyRewrite } from "./aws-client"
import { getRegion } from "./cluster-config"

// SDK signs against the real backend host so the SigV4 signature includes the
// correct Host header; middleware rewrites the outgoing URL to the same-origin
// reverse proxy after signing. Mirrors aws-client.ts.
const AWSGW_SIGN_ENDPOINT = `${window.location.protocol}//localhost:9999`

// Session lifetime requested from STS GetSessionToken (12 hours).
const SESSION_DURATION_SECONDS = 43_200

function addProxyRewrite(client: STSClient): void {
  client.middlewareStack.add(
    proxyRewrite("/proxy/awsgw"),
    GATEWAY_REWRITE_OPTIONS,
  )
}

function buildStsClient(credentials: {
  accessKeyId: string
  secretAccessKey: string
  sessionToken?: string
}): STSClient {
  const client = new STSClient({
    endpoint: AWSGW_SIGN_ENDPOINT,
    region: getRegion(),
    credentials,
  })

  addProxyRewrite(client)

  return client
}

// getStsClient builds an STS client for authenticated calls such as
// GetCallerIdentity: signed in the browser with stored keys, or unsigned for a
// hosted session whose requests the console server signs.
export function getStsClient(): STSClient {
  const client = new STSClient({
    endpoint: AWSGW_SIGN_ENDPOINT,
    region: getRegion(),
    ...authConfig(),
  })

  addProxyRewrite(client)

  return client
}

// exchangeForSession trades the user's long-lived credentials for short-lived
// STS session credentials via GetSessionToken. The long-lived secret signs only
// this one request and is never persisted.
export async function exchangeForSession(
  input: AwsCredentialsInput,
): Promise<SessionCredentials> {
  const client = buildStsClient(input)

  const result = await client.send(
    new GetSessionTokenCommand({ DurationSeconds: SESSION_DURATION_SECONDS }),
  )

  const creds = result.Credentials

  if (
    !creds?.AccessKeyId ||
    !creds.SecretAccessKey ||
    !creds.SessionToken ||
    !creds.Expiration
  ) {
    throw new Error("GetSessionToken returned incomplete credentials")
  }

  return {
    accessKeyId: creds.AccessKeyId,
    secretAccessKey: creds.SecretAccessKey,
    sessionToken: creds.SessionToken,
    expiration: creds.Expiration.toISOString(),
  }
}
