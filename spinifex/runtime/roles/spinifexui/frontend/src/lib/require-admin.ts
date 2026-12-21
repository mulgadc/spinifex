import type { QueryClient } from "@tanstack/react-query"
import { redirect } from "@tanstack/react-router"

import { getCredentials } from "@/lib/auth"
import { getHostedSession } from "@/lib/hosted-session"
import { callerIdentityQueryOptions, isAdminAccount } from "@/queries/sts"

// beforeLoad guard for admin-only routes. A failed identity lookup propagates
// to the error component rather than being reported as "not an admin".
export async function requireAdmin({
  context,
}: {
  context: { queryClient: QueryClient }
}): Promise<void> {
  const identity = await context.queryClient.query(callerIdentityQueryOptions)

  if (!isAdminAccount(identity.Account)) {
    throw redirect({ to: "/" })
  }
}

// beforeLoad guard for the node views. A hosted session uses the account the
// console server verified; a key session keeps requireAdmin.
export async function requireNodeViews({
  context,
}: {
  context: { queryClient: QueryClient }
}): Promise<void> {
  const hosted = getCredentials() === null ? getHostedSession() : null

  if (hosted === null) {
    await requireAdmin({ context })

    return
  }

  if (!isAdminAccount(hosted.account)) {
    throw redirect({ to: "/" })
  }
}
