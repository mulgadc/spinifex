import { useQueryClient } from "@tanstack/react-query"

import { getCredentials } from "@/lib/auth"
import {
  createMigrationClient,
  type MigrationClient,
} from "@/lib/migration/client"
import { LOCAL_FLOW_KEY, resetLocalFlow } from "@/lib/migration/flow"
import {
  createMockMigrationClient,
  MOCK_STORAGE_KEY,
  type MockMigrationClient,
} from "@/lib/migration/mock-client"
import { migrationKeys } from "@/lib/migration/queries"
import { claimStorage, sessionTag } from "@/lib/migration/session-scope"

interface SessionClient {
  tag: string
  mock: MockMigrationClient
  client: MigrationClient
}

let current: SessionClient | undefined

// Every action is mocked until a backend slice passes its real group here.
// The mock and the flow state belong to one signed-in session.
function forSession(): SessionClient {
  const tag = sessionTag(getCredentials()?.accessKeyId)

  if (current?.tag !== tag) {
    if (claimStorage(sessionStorage, tag, [MOCK_STORAGE_KEY, LOCAL_FLOW_KEY])) {
      resetLocalFlow()
    }

    const mock = createMockMigrationClient({ storage: sessionStorage })

    current = { tag, mock, client: createMigrationClient(mock, {}) }
  }

  return current
}

export function useMigrationSessionClient(): MigrationClient {
  return forSession().client
}

export function useResetMock(): () => Promise<void> {
  const queryClient = useQueryClient()

  return async () => {
    forSession().mock.reset()
    resetLocalFlow()
    await queryClient.invalidateQueries({ queryKey: migrationKeys.all })
  }
}
