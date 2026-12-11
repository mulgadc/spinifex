import { describe, expect, it, vi } from "vitest"

import { endConnections } from "./queries"
import type { Connection, ConnectionStatus } from "./types"

function connection(id: string, status: ConnectionStatus): Connection {
  return {
    ConnectionId: id,
    Name: id,
    Status: status,
    CreatedAt: 0,
    CertificateSubject: "",
    CreateStackUrl: "",
    TemplateFileName: "",
  }
}

describe("endConnections", () => {
  it("deletes an open connection on a later page", async () => {
    const pages = new Map([
      [
        "",
        {
          Connections: [connection("conn-3", "deleted")],
          NextToken: "0.1",
        },
      ],
      [
        "0.1",
        {
          Connections: [
            connection("conn-2", "active"),
            connection("conn-1", "pending"),
          ],
        },
      ],
    ])

    const describeConnections = vi.fn(
      async ({ NextToken }: { NextToken?: string }) =>
        await Promise.resolve(
          pages.get(NextToken ?? "") ?? { Connections: [] },
        ),
    )

    const deleteConnection = vi.fn(
      async ({ ConnectionId }: { ConnectionId: string }) =>
        await Promise.resolve({
          Connection: connection(ConnectionId, "deleted"),
        }),
    )

    await endConnections({
      DescribeConnections: describeConnections,
      DeleteConnection: deleteConnection,
    })

    expect(describeConnections).toHaveBeenCalledTimes(2)
    expect(
      deleteConnection.mock.calls.map(([input]) => input.ConnectionId),
    ).toStrictEqual(["conn-2", "conn-1"])
  })
})
