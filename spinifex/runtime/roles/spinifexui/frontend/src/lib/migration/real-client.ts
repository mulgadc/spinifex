import { z } from "zod"

import {
  JSON_CONTENT_TYPE,
  SignedFetchError,
  signedProxyFetch,
} from "@/lib/signed-fetch"

import type { ConnectionActions } from "./client"

// The SigV4 signing name of the spinifex-migration API.
export const MIGRATION_SERVICE = "spinifex-migration"

const TARGET_PREFIX = "SpinifexMigration."

const errorSchema = z.object({
  __type: z.string().optional(),
  message: z.string().optional(),
  Message: z.string().optional(),
})

// Reads a JSON 1.1 error body, so the console shows the code and the text
// that the gateway sent, including the text that AWS returned to it.
export function migrationError(
  label: string,
  status: number,
  detail: string,
): SignedFetchError {
  let code = "SignedFetchError"
  let message = detail

  try {
    const parsed = errorSchema.safeParse(JSON.parse(detail))

    if (parsed.success) {
      code = parsed.data.__type?.split("#").at(-1) ?? code
      message = parsed.data.message ?? parsed.data.Message ?? ""
    }
  } catch {
    // Not JSON: keep the raw body.
  }

  return new SignedFetchError(
    message === "" ? `${label} failed: ${status}` : message,
    code,
    status,
  )
}

async function call<T>(action: string, body: string): Promise<T> {
  return await signedProxyFetch<T>({
    label: action,
    service: MIGRATION_SERVICE,
    contentType: JSON_CONTENT_TYPE,
    target: TARGET_PREFIX + action,
    body,
    parseError: migrationError,
  })
}

// The connection actions on the gateway.
export const realConnectionActions: ConnectionActions = {
  CreateConnection: async (input) =>
    await call("CreateConnection", JSON.stringify(input)),
  GetConnectionTemplate: async (input) =>
    await call("GetConnectionTemplate", JSON.stringify(input)),
  VerifyConnection: async (input) =>
    await call("VerifyConnection", JSON.stringify(input)),
  DescribeConnections: async (input) =>
    await call("DescribeConnections", JSON.stringify(input)),
  DeleteConnection: async (input) =>
    await call("DeleteConnection", JSON.stringify(input)),
}
