import { useQueryClient } from "@tanstack/react-query"

import type { MigrationClient } from "@/lib/migration/client"
import { migrationKeys } from "@/lib/migration/queries"
import {
  realAssessmentActions,
  realConnectionActions,
  realMigrationActions,
  realWorkloadReads,
} from "@/lib/migration/real-client"

const client: MigrationClient = {
  ...realConnectionActions,
  ...realAssessmentActions,
  ...realMigrationActions,
  ...realWorkloadReads,
}

export function useMigrationSessionClient(): MigrationClient {
  return client
}

export function useStartOver(): () => Promise<void> {
  const queryClient = useQueryClient()

  return async () => {
    const { Connections } = await client.DescribeConnections({})

    // Start over ends the Spinifex side of every open connection. The stack
    // in AWS stays until the customer deletes it.
    await Promise.all(
      Connections.filter((c) => c.Status !== "deleted").map(
        async (c) =>
          await client.DeleteConnection({ ConnectionId: c.ConnectionId }),
      ),
    )
    await queryClient.invalidateQueries({ queryKey: migrationKeys.all })
  }
}
