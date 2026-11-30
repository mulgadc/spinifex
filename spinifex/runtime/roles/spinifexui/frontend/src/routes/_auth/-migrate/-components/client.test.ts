import { describe, expect, it } from "vitest"

import {
  createMockMigrationClient,
  sampleConnectionCode,
} from "@/lib/migration/mock-client"

import { connectionGroup } from "./client"

describe("connectionGroup", () => {
  it("copies a verified backend connection into the mock for the later steps", async () => {
    const mock = createMockMigrationClient()
    const backend = createMockMigrationClient()
    const group = connectionGroup(mock, backend)

    const { Connection } = await group.CreateConnection({
      Name: "aws-account",
      ClientToken: "t",
    })

    await expect(
      mock.StartAssessment({
        ConnectionId: Connection.ConnectionId,
        Regions: ["ap-southeast-2"],
        ClientToken: "a",
      }),
    ).rejects.toThrow(/does not exist/u)

    await group.VerifyConnection({
      ConnectionId: Connection.ConnectionId,
      ConnectionCode: sampleConnectionCode(Connection.ConnectionId),
    })

    await expect(
      mock.StartAssessment({
        ConnectionId: Connection.ConnectionId,
        Regions: ["ap-southeast-2"],
        ClientToken: "a",
      }),
    ).resolves.toHaveProperty("AssessmentId")
  })

  it("copies the connections that a describe returns", async () => {
    const mock = createMockMigrationClient()
    const backend = createMockMigrationClient()

    const { Connection } = await backend.CreateConnection({
      Name: "aws-account",
      ClientToken: "t",
    })

    await connectionGroup(mock, backend).DescribeConnections({})

    const { Connections } = await mock.DescribeConnections({})

    expect(Connections.map((c) => c.ConnectionId)).toStrictEqual([
      Connection.ConnectionId,
    ])
  })
})
