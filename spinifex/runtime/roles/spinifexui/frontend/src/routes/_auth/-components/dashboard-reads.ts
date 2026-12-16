import { type QueryClient, queryOptions } from "@tanstack/react-query"

import { getCredentials } from "@/lib/auth"
import { isAuthorizationDenied, retryUnlessDenied } from "@/lib/auth-error"
import { getHostedSession } from "@/lib/hosted-session"
import {
  ec2AddressesQueryOptions,
  ec2InstancesQueryOptions,
  ec2InternetGatewaysQueryOptions,
  ec2KeyPairsQueryOptions,
  ec2NatGatewaysQueryOptions,
  ec2RegionsQueryOptions,
  ec2SecurityGroupsQueryOptions,
  ec2VolumesQueryOptions,
  ec2VpcsQueryOptions,
  INSTANCES_REFETCH_MS,
} from "@/queries/ec2"
import { s3BucketsQueryOptions } from "@/queries/s3"
import { isAdminAccount } from "@/queries/sts"

// A hosted session holds no access keys, so it reads only what its role permits here.
export function isHostedOnly() {
  return !getCredentials() && getHostedSession() !== null
}

// A hosted session outside the admin account keeps the narrow dashboard.
export function isHostedReader() {
  return isHostedOnly() && !isAdminAccount(getHostedSession()?.account)
}

// A denied read fails once and stays failed: its card shows the denial and
// the other cards still load.
export const tolerant = {
  retry: retryUnlessDenied,
  retryOnMount: false,
} as const

// A role may lack this read. Its card then says so and stops polling, and the
// rest of the dashboard stays usable.
export const dashboardInstancesQueryOptions = queryOptions({
  ...ec2InstancesQueryOptions,
  ...tolerant,
  refetchInterval: (query) =>
    isAuthorizationDenied(query.state.error) ? false : INSTANCES_REFETCH_MS,
})

// loadDashboard prefetches the dashboard reads. A failed read leaves its card
// to show the failure, so the page still loads.
export async function loadDashboard(qc: QueryClient): Promise<void> {
  if (isHostedReader()) {
    await qc.query(ec2RegionsQueryOptions)

    return
  }

  const reads: Promise<unknown>[] = [
    qc.query({ ...dashboardInstancesQueryOptions, staleTime: "static" }),
    qc.query({ ...ec2VolumesQueryOptions, ...tolerant, staleTime: "static" }),
    qc.query({ ...ec2VpcsQueryOptions, ...tolerant, staleTime: "static" }),
    qc.query({
      ...ec2KeyPairsQueryOptions,
      ...tolerant,
      staleTime: "static",
    }),
    qc.query({
      ...ec2SecurityGroupsQueryOptions,
      ...tolerant,
      staleTime: "static",
    }),
    qc.query({
      ...ec2NatGatewaysQueryOptions,
      ...tolerant,
      staleTime: "static",
    }),
    qc.query({
      ...ec2AddressesQueryOptions,
      ...tolerant,
      staleTime: "static",
    }),
    qc.query({
      ...ec2InternetGatewaysQueryOptions,
      ...tolerant,
      staleTime: "static",
    }),
  ]

  // The hosted preview has no bucket card until the bucket list is bounded.
  if (!isHostedOnly()) {
    reads.push(
      qc.query({
        ...s3BucketsQueryOptions,
        ...tolerant,
        staleTime: "static",
      }),
    )
  }

  await Promise.allSettled(reads)
}
