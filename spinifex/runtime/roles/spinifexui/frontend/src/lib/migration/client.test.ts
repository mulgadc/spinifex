import { describe, expect, it } from "vitest"

import {
  type AssessmentActions,
  type ConnectionActions,
  type CopyTaskActions,
  createMigrationClient,
} from "./client"
import {
  CHECK_MS,
  createMockMigrationClient,
  DISCOVERY_MS,
  type MockMigrationClient,
  sampleConnectionCode,
} from "./mock-client"

const ROLE = "arn:aws:iam::000000000000:role/spinifex-migration-copy"

// Two independent stores: the mock the console falls back to, and a stateful
// stand-in for the backend group under test.
function stores() {
  let clock = 1_000_000
  const now = () => clock

  return {
    mock: createMockMigrationClient({ now }),
    backend: createMockMigrationClient({ now }),
    advance: (ms: number) => {
      clock += ms
    },
  }
}

async function activeConnection(source: MockMigrationClient): Promise<string> {
  const { Connection } = await source.CreateConnection({
    Name: "spinny-shop",
    ClientToken: "conn",
  })

  await source.VerifyConnection({
    ConnectionId: Connection.ConnectionId,
    ConnectionCode: sampleConnectionCode(Connection.ConnectionId),
  })

  return Connection.ConnectionId
}

function connectionGroup(source: MockMigrationClient): ConnectionActions {
  return {
    CreateConnection: source.CreateConnection,
    GetConnectionTemplate: source.GetConnectionTemplate,
    VerifyConnection: source.VerifyConnection,
    DescribeConnections: source.DescribeConnections,
    DeleteConnection: source.DeleteConnection,
  }
}

function assessmentGroup(source: MockMigrationClient): AssessmentActions {
  return {
    StartAssessment: source.StartAssessment,
    DescribeAssessments: source.DescribeAssessments,
    GetAssessmentResults: source.GetAssessmentResults,
    GenerateBundle: source.GenerateBundle,
  }
}

function copyTaskGroup(source: MockMigrationClient): CopyTaskActions {
  return {
    CreateCopyTask: source.CreateCopyTask,
    DescribeCopyTasks: source.DescribeCopyTasks,
    CancelCopyTask: source.CancelCopyTask,
  }
}

describe("createMigrationClient", () => {
  it("reads back a connection from the real group that created it", async () => {
    const { mock, backend } = stores()

    const client = createMigrationClient(mock, {
      connection: connectionGroup(backend),
    })

    const { Connection } = await client.CreateConnection({
      Name: "a",
      ClientToken: "t",
    })

    const read = await client.DescribeConnections({
      ConnectionIds: [Connection.ConnectionId],
    })

    expect(read.Connections.map((c) => c.ConnectionId)).toStrictEqual([
      Connection.ConnectionId,
    ])
    await expect(mock.DescribeConnections({})).resolves.toStrictEqual({
      Connections: [],
    })
  })

  it("reads back an assessment from the real group that started it", async () => {
    const { mock, backend } = stores()
    const connectionId = await activeConnection(backend)

    const client = createMigrationClient(mock, {
      assessment: assessmentGroup(backend),
    })

    const { AssessmentId } = await client.StartAssessment({
      ConnectionId: connectionId,
      Regions: ["us-east-1"],
      ClientToken: "a",
    })

    const read = await client.DescribeAssessments({
      AssessmentIds: [AssessmentId],
    })

    expect(read.Assessments.map((a) => a.AssessmentId)).toStrictEqual([
      AssessmentId,
    ])
    await expect(mock.DescribeAssessments({})).resolves.toStrictEqual({
      Assessments: [],
    })

    // The connection group still reaches the mock.
    await expect(client.DescribeConnections({})).resolves.toStrictEqual({
      Connections: [],
    })
  })

  it("reads back a copy task from the real group that created it", async () => {
    const { mock, backend, advance } = stores()
    const connectionId = await activeConnection(backend)

    const { AssessmentId } = await backend.StartAssessment({
      ConnectionId: connectionId,
      Regions: ["us-east-1"],
      ClientToken: "a",
    })

    advance(DISCOVERY_MS + CHECK_MS)

    const client = createMigrationClient(mock, {
      copyTask: copyTaskGroup(backend),
    })

    const { CopyTaskId } = await client.CreateCopyTask({
      ConnectionId: connectionId,
      AssessmentId,
      ServiceRoleArn: ROLE,
      Pass: "initial",
      Volumes: [],
      Buckets: [],
      ClientToken: "c",
    })

    const read = await client.DescribeCopyTasks({ CopyTaskIds: [CopyTaskId] })

    expect(read.CopyTasks.map((t) => t.CopyTaskId)).toStrictEqual([CopyTaskId])
    await expect(mock.DescribeCopyTasks({})).resolves.toStrictEqual({
      CopyTasks: [],
    })
    await expect(client.DescribeAssessments({})).resolves.toStrictEqual({
      Assessments: [],
    })
  })
})
