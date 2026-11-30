import { useQueryClient } from "@tanstack/react-query"
import { useEffect } from "react"
import { z } from "zod"

import { getCredentials } from "@/lib/auth"
import {
  createMigrationClient,
  type MigrationClient,
} from "@/lib/migration/client"
import { LOCAL_FLOW_KEY, resetLocalFlow } from "@/lib/migration/flow"
import {
  createMockMigrationClient,
  MOCK_STACK_CHANNEL,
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

const stackSignal = z.object({ connectionId: z.string() })

// The stand-in AWS page says on a channel that the stack exists; the mock
// then plays the upload and verification that Spinifex does in the real flow.
export function useMockStackSignal(): void {
  const queryClient = useQueryClient()

  useEffect(() => {
    const channel = new BroadcastChannel(MOCK_STACK_CHANNEL)

    channel.addEventListener("message", (event: MessageEvent<unknown>) => {
      const signal = stackSignal.safeParse(event.data)

      if (signal.success) {
        forSession().mock.stackCreated(signal.data.connectionId)
        void queryClient.invalidateQueries({ queryKey: migrationKeys.all })
      }
    })

    return () => {
      channel.close()
    }
  }, [queryClient])
}
