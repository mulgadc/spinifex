import { z } from "zod"

// Identity facts for a hosted sign-in session that the console server holds.
// The browser keeps only the opaque cookie; nothing here is a credential.
export interface HostedIdentity {
  account: string
  arn: string
  expiration: string
}

let identityCache: HostedIdentity | null | undefined

// Any other response shape counts as signed out.
const hostedIdentitySchema = z.object({
  account: z.string(),
  arn: z.string(),
  expiration: z.string(),
})

export async function loadHostedSession(): Promise<HostedIdentity | null> {
  if (identityCache !== undefined) {
    return identityCache
  }

  try {
    const response = await fetch("/auth/session", {
      credentials: "same-origin",
      cache: "no-store",
    })

    const parsed = response.ok
      ? hostedIdentitySchema.safeParse(await response.json())
      : null

    identityCache = parsed?.success ? parsed.data : null
  } catch {
    identityCache = null
  }

  return identityCache
}

export function getHostedSession(): HostedIdentity | null {
  return identityCache ?? null
}

// Ends the server session and expires its cookie. On failure the session and
// its identity stay, so the caller can retry.
export async function endHostedSession(): Promise<boolean> {
  try {
    const response = await fetch("/auth/signout", {
      method: "POST",
      credentials: "same-origin",
      cache: "no-store",
    })

    if (response.status !== 204) {
      return false
    }
  } catch {
    return false
  }

  identityCache = null

  return true
}
