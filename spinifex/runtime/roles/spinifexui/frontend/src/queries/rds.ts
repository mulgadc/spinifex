import {
  DescribeDBEngineVersionsCommand,
  DescribeDBInstanceAutomatedBackupsCommand,
  DescribeDBInstancesCommand,
  DescribeDBParameterGroupsCommand,
  DescribeDBParametersCommand,
  DescribeDBSnapshotsCommand,
  DescribeDBSubnetGroupsCommand,
  DescribeEventsCommand,
  DescribeOrderableDBInstanceOptionsCommand,
  ListTagsForResourceCommand,
  type RDSClient,
} from "@aws-sdk/client-rds"
import { queryOptions } from "@tanstack/react-query"

import { getRdsClient } from "@/lib/aws-client"
import { isTransitionalStatus, SNAPSHOT_STATUS_CREATING } from "@/types/rds"

// Creates take minutes and half the RDS statuses are transitional, so a list
// that never refetches reads as broken. Polling stops once everything settles.
const TRANSITIONAL_POLL_MS = 5000

// The event ring holds 14 days; DescribeEvents defaults to the last hour, so
// the whole ring has to be asked for explicitly.
const EVENT_WINDOW_MINUTES = 14 * 24 * 60

// Unconditional, unlike the status polls: a backup fails on its own schedule
// rather than in response to anything the console did, and the failure warning
// is derived from this ring alone.
const EVENT_POLL_MS = 30_000

// The engine and class catalogs change at most once a release, and both are
// read on every create form render.
const CATALOG_STALE_TIME_MS = 60 * 60 * 1000

const DB_INSTANCE_SOURCE_TYPE = "db-instance"
const DB_SNAPSHOT_SOURCE_TYPE = "db-snapshot"

// The two source types DescribeEvents keeps a ring for.
export type RdsEventSourceType =
  | typeof DB_INSTANCE_SOURCE_TYPE
  | typeof DB_SNAPSHOT_SOURCE_TYPE

interface PageMarker {
  Marker?: string
}

function isList(value: unknown): value is unknown[] {
  return Array.isArray(value)
}

// The backend answers 100 records a page when MaxRecords is unset, so a list
// follows Marker to the last page. One client serves the whole walk, and a
// cancelled query stops before it asks for the next page.
async function readAllPages<T extends PageMarker>(
  signal: AbortSignal,
  read: (client: RDSClient, page: PageMarker) => Promise<T>,
  field: keyof T,
): Promise<T> {
  const client = getRdsClient()
  let page: PageMarker = {}
  const items: unknown[] = []
  let last: T

  do {
    signal.throwIfAborted()
    // Each page needs the marker the one before it returned.
    // oxlint-disable-next-line no-await-in-loop
    last = await read(client, page)
    const list: unknown = last[field]

    if (isList(list)) {
      items.push(...list)
    }

    page = last.Marker ? { Marker: last.Marker } : {}
  } while (page.Marker)

  return { ...last, [field]: items }
}

// A snapshot is either being taken or finished, so the poll asks only whether
// anything is still being taken.
function anySnapshotCreating(snapshots: { Status?: string }[]): boolean {
  return snapshots.some(
    (snapshot) => snapshot.Status === SNAPSHOT_STATUS_CREATING,
  )
}

export const rdsDBInstancesQueryOptions = queryOptions({
  queryKey: ["rds", "dbInstances"],
  queryFn: async ({ signal }) =>
    await readAllPages(
      signal,
      async (client: RDSClient, page: PageMarker) =>
        await client.send(new DescribeDBInstancesCommand(page), {
          abortSignal: signal,
        }),
      "DBInstances",
    ),
  refetchInterval: (query) => {
    const instances = query.state.data?.DBInstances ?? []

    const anyTransitional = instances.some((instance) =>
      isTransitionalStatus(instance.DBInstanceStatus),
    )

    return anyTransitional ? TRANSITIONAL_POLL_MS : false
  },
})

export const rdsDBInstanceQueryOptions = (dbInstanceIdentifier: string) =>
  queryOptions({
    queryKey: ["rds", "dbInstances", dbInstanceIdentifier],
    queryFn: async () => {
      const command = new DescribeDBInstancesCommand({
        DBInstanceIdentifier: dbInstanceIdentifier,
      })

      return await getRdsClient().send(command)
    },
    refetchInterval: (query) => {
      const instance = query.state.data?.DBInstances?.[0]

      return isTransitionalStatus(instance?.DBInstanceStatus)
        ? TRANSITIONAL_POLL_MS
        : false
    },
  })

export const rdsSubnetGroupsQueryOptions = queryOptions({
  queryKey: ["rds", "subnetGroups"],
  queryFn: async ({ signal }) =>
    await readAllPages(
      signal,
      async (client: RDSClient, page: PageMarker) =>
        await client.send(new DescribeDBSubnetGroupsCommand(page), {
          abortSignal: signal,
        }),
      "DBSubnetGroups",
    ),
})

export const rdsSubnetGroupQueryOptions = (dbSubnetGroupName: string) =>
  queryOptions({
    queryKey: ["rds", "subnetGroups", dbSubnetGroupName],
    queryFn: async () => {
      const command = new DescribeDBSubnetGroupsCommand({
        DBSubnetGroupName: dbSubnetGroupName,
      })

      return await getRdsClient().send(command)
    },
  })

export const rdsParameterGroupsQueryOptions = queryOptions({
  queryKey: ["rds", "parameterGroups"],
  queryFn: async ({ signal }) =>
    await readAllPages(
      signal,
      async (client: RDSClient, page: PageMarker) =>
        await client.send(new DescribeDBParameterGroupsCommand(page), {
          abortSignal: signal,
        }),
      "DBParameterGroups",
    ),
})

export const rdsParameterGroupQueryOptions = (dbParameterGroupName: string) =>
  queryOptions({
    queryKey: ["rds", "parameterGroups", dbParameterGroupName],
    queryFn: async () => {
      const command = new DescribeDBParameterGroupsCommand({
        DBParameterGroupName: dbParameterGroupName,
      })

      return await getRdsClient().send(command)
    },
  })

// Unfiltered: every row already carries the Source field the
// user-versus-engine-default filter reads.
export const rdsParametersQueryOptions = (dbParameterGroupName: string) =>
  queryOptions({
    queryKey: ["rds", "parameters", dbParameterGroupName],
    queryFn: async ({ signal }) =>
      await readAllPages(
        signal,
        async (client: RDSClient, page: PageMarker) =>
          await client.send(
            new DescribeDBParametersCommand({
              DBParameterGroupName: dbParameterGroupName,
              ...page,
            }),
            { abortSignal: signal },
          ),
        "Parameters",
      ),
  })

export const rdsEventsQueryOptions = (
  sourceIdentifier: string,
  sourceType: RdsEventSourceType = DB_INSTANCE_SOURCE_TYPE,
) =>
  queryOptions({
    queryKey: ["rds", "events", sourceType, sourceIdentifier],
    queryFn: async () => {
      const command = new DescribeEventsCommand({
        SourceIdentifier: sourceIdentifier,
        SourceType: sourceType,
        Duration: EVENT_WINDOW_MINUTES,
      })

      return await getRdsClient().send(command)
    },
    refetchInterval: EVENT_POLL_MS,
  })

export const rdsSnapshotEventsQueryOptions = (sourceIdentifier: string) =>
  rdsEventsQueryOptions(sourceIdentifier, DB_SNAPSHOT_SOURCE_TYPE)

export const rdsDBSnapshotsQueryOptions = queryOptions({
  queryKey: ["rds", "dbSnapshots"],
  queryFn: async ({ signal }) =>
    await readAllPages(
      signal,
      async (client: RDSClient, page: PageMarker) =>
        await client.send(new DescribeDBSnapshotsCommand(page), {
          abortSignal: signal,
        }),
      "DBSnapshots",
    ),
  refetchInterval: (query) =>
    anySnapshotCreating(query.state.data?.DBSnapshots ?? [])
      ? TRANSITIONAL_POLL_MS
      : false,
})

export const rdsDBSnapshotQueryOptions = (dbSnapshotIdentifier: string) =>
  queryOptions({
    queryKey: ["rds", "dbSnapshots", dbSnapshotIdentifier],
    queryFn: async () => {
      const command = new DescribeDBSnapshotsCommand({
        DBSnapshotIdentifier: dbSnapshotIdentifier,
      })

      return await getRdsClient().send(command)
    },
    refetchInterval: (query) =>
      anySnapshotCreating(query.state.data?.DBSnapshots ?? [])
        ? TRANSITIONAL_POLL_MS
        : false,
  })

// The instance's own snapshots, manual and automated alike. Keyed under the
// list so a create or a delete invalidates both with one prefix.
export const rdsInstanceDBSnapshotsQueryOptions = (
  dbInstanceIdentifier: string,
) =>
  queryOptions({
    queryKey: ["rds", "dbSnapshots", "instance", dbInstanceIdentifier],
    queryFn: async ({ signal }) =>
      await readAllPages(
        signal,
        async (client: RDSClient, page: PageMarker) =>
          await client.send(
            new DescribeDBSnapshotsCommand({
              DBInstanceIdentifier: dbInstanceIdentifier,
              ...page,
            }),
            { abortSignal: signal },
          ),
        "DBSnapshots",
      ),
    refetchInterval: (query) =>
      anySnapshotCreating(query.state.data?.DBSnapshots ?? [])
        ? TRANSITIONAL_POLL_MS
        : false,
  })

// One entry per instance with automated backups on, and none at all once
// retention is zero — which is the answer the Backups tab renders.
export const rdsAutomatedBackupsQueryOptions = (dbInstanceIdentifier: string) =>
  queryOptions({
    queryKey: ["rds", "automatedBackups", dbInstanceIdentifier],
    queryFn: async () => {
      const command = new DescribeDBInstanceAutomatedBackupsCommand({
        DBInstanceIdentifier: dbInstanceIdentifier,
      })

      return await getRdsClient().send(command)
    },
  })

// Tags are resolved by parsing the ARN, so an empty one is a request the
// backend refuses. The guard binds under useQuery only — ensureQueryData and
// useSuspenseQuery both ignore it, so a loader has to skip the call itself.
export const rdsTagsQueryOptions = (resourceName: string) =>
  queryOptions({
    queryKey: ["rds", "tags", resourceName],
    queryFn: async () => {
      const command = new ListTagsForResourceCommand({
        ResourceName: resourceName,
      })

      return await getRdsClient().send(command)
    },
    enabled: resourceName.length > 0,
  })

// The source for the engine and version pickers. The console never restates
// which engines or versions exist; this is the only answer.
export const rdsEngineVersionsQueryOptions = queryOptions({
  queryKey: ["rds", "engineVersions"],
  queryFn: async () => {
    const command = new DescribeDBEngineVersionsCommand({})

    return await getRdsClient().send(command)
  },
  staleTime: CATALOG_STALE_TIME_MS,
})

// Filtered by what this cluster's nodes can actually run, so it can legitimately
// come back short or empty. An empty list is an explanation to render, not a
// loading state.
export const rdsOrderableOptionsQueryOptions = (engine: string) =>
  queryOptions({
    queryKey: ["rds", "orderableOptions", engine],
    queryFn: async () => {
      const command = new DescribeOrderableDBInstanceOptionsCommand({
        Engine: engine,
      })

      return await getRdsClient().send(command)
    },
    staleTime: CATALOG_STALE_TIME_MS,
    enabled: engine.length > 0,
  })
