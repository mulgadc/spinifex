import { useQueryClient } from "@tanstack/react-query"

import type { MigrationClient } from "@/lib/migration/client"
import { endConnections, migrationKeys } from "@/lib/migration/queries"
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
    await endConnections(client)
    await queryClient.invalidateQueries({ queryKey: migrationKeys.all })
  }
}
