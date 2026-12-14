import {
  DescribeClustersCommand,
  DescribeServicesCommand,
  DescribeTasksCommand,
  type ECSClient,
} from "@aws-sdk/client-ecs"
import { beforeEach, describe, expect, it, vi } from "vitest"

const mockSend = vi.hoisted(() => vi.fn())

// The list paginators refuse a client that is not an ECSClient, so the ECS
// getter returns a real one whose send is the mock.
vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")
  const { ECSClient } = await import("@aws-sdk/client-ecs")
  const client = new ECSClient({ region: "us-east-1" })

  client.send = mockSend

  return { ...mockAwsClients(mockSend), getEcsClient: () => client }
})

import { callQueryFn } from "@/test/query"

import {
  ecsClustersQueryOptions,
  ecsServicesQueryOptions,
  ecsTasksQueryOptions,
} from "./ecs"

type EcsCommand = Parameters<ECSClient["send"]>[0]

// Each describe call answers one item per requested ARN, so the result shows
// which ARNs were described and in which order.
const cases = [
  {
    name: "clusters",
    limit: 100,
    listed: (items: string[]) => ({ clusterArns: items }),
    batchOf: (command: EcsCommand) =>
      command instanceof DescribeClustersCommand
        ? command.input.clusters
        : undefined,
    reply: (batch: string[]) => ({
      clusters: batch.map((clusterArn) => ({ clusterArn })),
    }),
    run: async () => {
      const clusters = await callQueryFn(ecsClustersQueryOptions)

      return clusters.map((c) => c.clusterArn)
    },
  },
  {
    name: "services",
    limit: 10,
    listed: (items: string[]) => ({ serviceArns: items }),
    batchOf: (command: EcsCommand) =>
      command instanceof DescribeServicesCommand
        ? command.input.services
        : undefined,
    reply: (batch: string[]) => ({
      services: batch.map((serviceArn) => ({ serviceArn })),
    }),
    run: async () => {
      const services = await callQueryFn(ecsServicesQueryOptions("c1"))

      return services.map((s) => s.serviceArn)
    },
  },
  {
    name: "tasks",
    limit: 100,
    listed: (items: string[]) => ({ taskArns: items }),
    batchOf: (command: EcsCommand) =>
      command instanceof DescribeTasksCommand ? command.input.tasks : undefined,
    reply: (batch: string[]) => ({
      tasks: batch.map((taskArn) => ({ taskArn })),
    }),
    run: async () => {
      const tasks = await callQueryFn(ecsTasksQueryOptions("c1"))

      return tasks.map((t) => t.taskArn)
    },
  },
]

function arns(n: number): string[] {
  return Array.from({ length: n }, (_, i) => `arn:${i}`)
}

describe.each(cases)("$name query", (tc) => {
  let described: string[][] = []
  let inFlight = 0
  let maxInFlight = 0

  beforeEach(() => {
    mockSend.mockReset()
    described = []
    inFlight = 0
    maxInFlight = 0
  })

  function answer(listed: string[]) {
    mockSend.mockImplementation(async (command: EcsCommand) => {
      const batch = tc.batchOf(command)

      if (batch === undefined) {
        return tc.listed(listed)
      }

      described.push(batch)
      inFlight += 1
      maxInFlight = Math.max(maxInFlight, inFlight)
      await Promise.resolve()
      inFlight -= 1

      return tc.reply(batch)
    })
  }

  it("describes a list at the limit in one call", async () => {
    answer(arns(tc.limit))

    await expect(tc.run()).resolves.toStrictEqual(arns(tc.limit))
    expect(described).toStrictEqual([arns(tc.limit)])
  })

  it("splits a list above the limit into calls in sequence", async () => {
    const listed = arns(2 * tc.limit + 1)

    answer(listed)

    await expect(tc.run()).resolves.toStrictEqual(listed)
    expect(described).toStrictEqual([
      listed.slice(0, tc.limit),
      listed.slice(tc.limit, 2 * tc.limit),
      listed.slice(2 * tc.limit),
    ])
    expect(maxInFlight).toBe(1)
  })

  it("sends no describe call for an empty list", async () => {
    answer([])

    await expect(tc.run()).resolves.toStrictEqual([])
    expect(described).toStrictEqual([])
  })
})
