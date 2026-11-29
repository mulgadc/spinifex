import { useQueryClient } from "@tanstack/react-query"

import { createMigrationClient } from "@/lib/migration/client"
import { resetLocalFlow } from "@/lib/migration/flow"
import { createMockMigrationClient } from "@/lib/migration/mock-client"
import { migrationKeys } from "@/lib/migration/queries"

// Every action is mocked until a backend slice passes its real group here.
const mock = createMockMigrationClient({ storage: sessionStorage })

export const migrationClient = createMigrationClient(mock, {})

export function useResetMock(): () => Promise<void> {
  const queryClient = useQueryClient()

  return async () => {
    mock.reset()
    resetLocalFlow()
    await queryClient.invalidateQueries({ queryKey: migrationKeys.all })
  }
}
