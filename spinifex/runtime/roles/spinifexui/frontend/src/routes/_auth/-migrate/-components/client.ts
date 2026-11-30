import { useQueryClient } from "@tanstack/react-query"
import { useEffect } from "react"
import { z } from "zod"

import { getCredentials } from "@/lib/auth"
import {
  type ConnectionActions,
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
import {
  realAssessmentActions,
  realConnectionActions,
  realMigrationActions,
  realWorkloadReads,
} from "@/lib/migration/real-client"
import { claimStorage, sessionTag } from "@/lib/migration/session-scope"
import type { Connection } from "@/lib/migration/types"

interface SessionClient {
  tag: string
  mock: MockMigrationClient
  client: MigrationClient
}

let current: SessionClient | undefined

// The connection actions are real. Each connection the backend returns is
// copied into the mock, so the later steps run on sample data from it.
export function connectionGroup(
  mock: MockMigrationClient,
  real: ConnectionActions,
): ConnectionActions {
  function adopt(connections: Connection[]) {
    for (const connection of connections) {
      mock.adoptConnection(connection)
    }
  }

  return {
    ...real,
    async VerifyConnection(input) {
      const out = await real.VerifyConnection(input)

      adopt([out.Connection])

      return out
    },
    async DescribeConnections(input) {
      const out = await real.DescribeConnections(input)

      adopt(out.Connections)

      return out
    },
  }
}

// Connect, Discover and Migrate are real; the copy-task actions of the
// cutover are still mocked. The mock and the flow state belong to one signed-in session.
function forSession(): SessionClient {
  const tag = sessionTag(getCredentials()?.accessKeyId)

  if (current?.tag !== tag) {
    if (claimStorage(sessionStorage, tag, [MOCK_STORAGE_KEY, LOCAL_FLOW_KEY])) {
      resetLocalFlow()
    }

    const mock = createMockMigrationClient({ storage: sessionStorage })

    current = {
      tag,
      mock,
      client: createMigrationClient(mock, {
        connection: connectionGroup(mock, realConnectionActions),
        assessment: realAssessmentActions,
        migration: realMigrationActions,
        workload: realWorkloadReads,
      }),
    }
  }

  return current
}

export function useMigrationSessionClient(): MigrationClient {
  return forSession().client
}

export function useResetMock(): () => Promise<void> {
  const queryClient = useQueryClient()

  return async () => {
    const { client, mock } = forSession()
    const { Connections } = await client.DescribeConnections({})

    // Start over ends the Spinifex side of every open connection. The stack
    // in AWS stays until the customer deletes it.
    await Promise.all(
      Connections.filter((c) => c.Status !== "deleted").map(
        async (c) =>
          await client.DeleteConnection({ ConnectionId: c.ConnectionId }),
      ),
    )
    mock.reset()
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
