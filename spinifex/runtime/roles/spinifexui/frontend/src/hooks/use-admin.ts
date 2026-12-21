import { useQuery } from "@tanstack/react-query"

import { getCredentials } from "@/lib/auth"
import { retryUnlessDenied } from "@/lib/auth-error"
import { getHostedSession } from "@/lib/hosted-session"
import { adminVersionQueryOptions, type VersionInfo } from "@/queries/admin"
import { callerIdentityQueryOptions, isAdminAccount } from "@/queries/sts"

interface AdminState {
  isAdmin: boolean
  // A hosted session in the admin account; it sees the node views and the
  // shared dashboard.
  hostedOperator: boolean
  version: VersionInfo | null
  versionError: Error | null
  license: string | null
}

// isAdmin is false until the gateway identity resolves, so callers that only
// hide admin extras need no loading state. Admin routes guard with requireAdmin.
export function useAdmin(): AdminState {
  const { data: identity } = useQuery({
    ...callerIdentityQueryOptions,
    enabled: getCredentials() !== null || getHostedSession() !== null,
  })

  const isAdmin = isAdminAccount(identity?.Account)

  const hostedOperator =
    getCredentials() === null && isAdminAccount(getHostedSession()?.account)

  const { data: version, error: versionError } = useQuery({
    ...adminVersionQueryOptions,
    enabled: isAdmin || hostedOperator,
    retry: retryUnlessDenied,
  })

  return {
    isAdmin,
    hostedOperator,
    version: version ?? null,
    versionError,
    license: version?.license ?? null,
  }
}
