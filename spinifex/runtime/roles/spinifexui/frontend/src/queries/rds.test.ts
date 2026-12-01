import { describe, expect, it, vi } from "vitest"

const mockSend = vi.hoisted(() => vi.fn())

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(mockSend)
})

import {
  DescribeDBInstancesCommand,
  DescribeDBParameterGroupsCommand,
  DescribeDBParametersCommand,
  DescribeDBSnapshotsCommand,
  DescribeDBSubnetGroupsCommand,
} from "@aws-sdk/client-rds"

import { callQueryFn, callRefetchInterval } from "@/test/query"
import { createTestQueryClient } from "@/test/render"

import {
  rdsAutomatedBackupsQueryOptions,
  rdsDBInstanceQueryOptions,
  rdsDBInstancesQueryOptions,
  rdsDBSnapshotQueryOptions,
  rdsDBSnapshotsQueryOptions,
  rdsEventsQueryOptions,
  rdsInstanceDBSnapshotsQueryOptions,
  rdsOrderableOptionsQueryOptions,
  rdsParameterGroupQueryOptions,
  rdsParameterGroupsQueryOptions,
  rdsParametersQueryOptions,
  rdsSnapshotEventsQueryOptions,
  rdsSubnetGroupQueryOptions,
  rdsSubnetGroupsQueryOptions,
  rdsTagsQueryOptions,
} from "./rds"

describe("rds query key relations", () => {
  // The two event rings are separate on the backend, so the keys must be too:
  // a snapshot and the instance it came from can share an identifier.
  it("keeps instance and snapshot events apart for a shared identifier", () => {
    expect(
      rdsSnapshotEventsQueryOptions("orders-db").queryKey,
    ).not.toStrictEqual(rdsEventsQueryOptions("orders-db").queryKey)
  })

  it("nests an instance's snapshots under the snapshot list key", () => {
    expect(
      rdsInstanceDBSnapshotsQueryOptions("orders-db").queryKey.slice(
        0,
        rdsDBSnapshotsQueryOptions.queryKey.length,
      ),
    ).toStrictEqual(rdsDBSnapshotsQueryOptions.queryKey)
  })
})

describe("rds queries send the right command", () => {
  it("dbInstances list sends an unfiltered describe", async () => {
    mockSend.mockResolvedValueOnce({ DBInstances: [] })
    await callQueryFn(rdsDBInstancesQueryOptions)
    expect(mockSend).toHaveBeenCalledOnce()
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({})
  })

  it("dbInstance detail filters by identifier", async () => {
    mockSend.mockResolvedValueOnce({ DBInstances: [] })
    await callQueryFn(rdsDBInstanceQueryOptions("orders-db"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      DBInstanceIdentifier: "orders-db",
    })
  })

  it("events asks for the whole 14-day ring, not the default hour", async () => {
    mockSend.mockResolvedValueOnce({ Events: [] })
    await callQueryFn(rdsEventsQueryOptions("orders-db"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      SourceIdentifier: "orders-db",
      SourceType: "db-instance",
      Duration: 14 * 24 * 60,
    })
  })

  it("tags sends the resource name", async () => {
    mockSend.mockResolvedValueOnce({ TagList: [] })
    await callQueryFn(rdsTagsQueryOptions("arn:db"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      ResourceName: "arn:db",
    })
  })

  it("orderable options filter by engine", async () => {
    mockSend.mockResolvedValueOnce({ OrderableDBInstanceOptions: [] })
    await callQueryFn(rdsOrderableOptionsQueryOptions("mariadb"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Engine: "mariadb",
    })
  })

  it("subnet groups and parameter groups send unfiltered describes", async () => {
    mockSend.mockResolvedValueOnce({ DBSubnetGroups: [] })
    await callQueryFn(rdsSubnetGroupsQueryOptions)
    mockSend.mockResolvedValueOnce({ DBParameterGroups: [] })
    await callQueryFn(rdsParameterGroupsQueryOptions)
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({})
    expect(mockSend.mock.calls[1]?.[0].input).toStrictEqual({})
  })

  it("the single group describes filter by name", async () => {
    mockSend.mockResolvedValueOnce({ DBSubnetGroups: [] })
    await callQueryFn(rdsSubnetGroupQueryOptions("orders-subnets"))
    mockSend.mockResolvedValueOnce({ DBParameterGroups: [] })
    await callQueryFn(rdsParameterGroupQueryOptions("orders-pg"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      DBSubnetGroupName: "orders-subnets",
    })
    expect(mockSend.mock.calls[1]?.[0].input).toStrictEqual({
      DBParameterGroupName: "orders-pg",
    })
  })

  it("snapshot events ask the db-snapshot ring", async () => {
    mockSend.mockResolvedValueOnce({ Events: [] })
    await callQueryFn(rdsSnapshotEventsQueryOptions("orders-snap"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      SourceIdentifier: "orders-snap",
      SourceType: "db-snapshot",
      Duration: 14 * 24 * 60,
    })
  })

  it("the snapshot describes filter by snapshot and by instance", async () => {
    mockSend.mockResolvedValueOnce({ DBSnapshots: [] })
    await callQueryFn(rdsDBSnapshotsQueryOptions)
    mockSend.mockResolvedValueOnce({ DBSnapshots: [] })
    await callQueryFn(rdsDBSnapshotQueryOptions("orders-snap"))
    mockSend.mockResolvedValueOnce({ DBSnapshots: [] })
    await callQueryFn(rdsInstanceDBSnapshotsQueryOptions("orders-db"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({})
    expect(mockSend.mock.calls[1]?.[0].input).toStrictEqual({
      DBSnapshotIdentifier: "orders-snap",
    })
    expect(mockSend.mock.calls[2]?.[0].input).toStrictEqual({
      DBInstanceIdentifier: "orders-db",
    })
  })

  it("automated backups filter by instance", async () => {
    mockSend.mockResolvedValueOnce({ DBInstanceAutomatedBackups: [] })
    await callQueryFn(rdsAutomatedBackupsQueryOptions("orders-db"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      DBInstanceIdentifier: "orders-db",
    })
  })

  // The Source filter the backend accepts is deliberately unused: the whole
  // set is one round trip and the split is a client-side filter.
  it("parameters are fetched unfiltered by source", async () => {
    mockSend.mockResolvedValueOnce({ Parameters: [] })
    await callQueryFn(rdsParametersQueryOptions("orders-pg"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      DBParameterGroupName: "orders-pg",
    })
  })
})

describe("rds poll cadence", () => {
  it("polls the list while any instance is creating", () => {
    expect(
      callRefetchInterval(rdsDBInstancesQueryOptions, {
        DBInstances: [{ DBInstanceStatus: "creating" }],
      }),
    ).toBe(5000)
  })

  it("stops polling the list once every instance is available", () => {
    expect(
      callRefetchInterval(rdsDBInstancesQueryOptions, {
        DBInstances: [{ DBInstanceStatus: "available" }],
      }),
    ).toBeFalsy()
  })

  it("does not treat a stopped instance as in flight", () => {
    expect(
      callRefetchInterval(rdsDBInstancesQueryOptions, {
        DBInstances: [{ DBInstanceStatus: "stopped" }],
      }),
    ).toBeFalsy()
  })

  it("polls the detail query while the instance is modifying", () => {
    expect(
      callRefetchInterval(rdsDBInstanceQueryOptions("orders-db"), {
        DBInstances: [{ DBInstanceStatus: "modifying" }],
      }),
    ).toBe(5000)
  })

  it("stops polling the detail query once the instance is available", () => {
    expect(
      callRefetchInterval(rdsDBInstanceQueryOptions("orders-db"), {
        DBInstances: [{ DBInstanceStatus: "available" }],
      }),
    ).toBeFalsy()
  })

  it("polls the snapshot list while one is still being taken", () => {
    expect(
      callRefetchInterval(rdsDBSnapshotsQueryOptions, {
        DBSnapshots: [{ Status: "creating" }],
      }),
    ).toBe(5000)
  })

  it("stops polling the snapshot list once every snapshot is available", () => {
    expect(
      callRefetchInterval(rdsDBSnapshotsQueryOptions, {
        DBSnapshots: [{ Status: "available" }],
      }),
    ).toBeFalsy()
  })

  it("polls an instance's snapshots while one is still being taken", () => {
    expect(
      callRefetchInterval(rdsInstanceDBSnapshotsQueryOptions("orders-db"), {
        DBSnapshots: [{ Status: "creating" }],
      }),
    ).toBe(5000)
  })
})

function expectSecondPageAsked(command: new (...args: never[]) => object) {
  expect(mockSend).toHaveBeenCalledTimes(2)
  expect(mockSend.mock.calls[0]?.[0]).toBeInstanceOf(command)
  expect(mockSend.mock.calls[1]?.[0]).toBeInstanceOf(command)
  expect(mockSend.mock.calls[1]?.[0].input.Marker).toBe("m1")
}

// The backend answers 100 records when MaxRecords is unset, so a list that
// stops at the first reply hides everything past it.
describe("rds list queries read every page", () => {
  it("dbInstances", async () => {
    mockSend.mockResolvedValueOnce({
      DBInstances: [{ DBInstanceIdentifier: "a" }],
      Marker: "m1",
    })
    mockSend.mockResolvedValueOnce({
      DBInstances: [{ DBInstanceIdentifier: "b" }],
    })

    const result = await callQueryFn(rdsDBInstancesQueryOptions)

    expectSecondPageAsked(DescribeDBInstancesCommand)

    expect(
      result.DBInstances?.map((i) => i.DBInstanceIdentifier),
    ).toStrictEqual(["a", "b"])
  })

  it("subnetGroups", async () => {
    mockSend.mockResolvedValueOnce({
      DBSubnetGroups: [{ DBSubnetGroupName: "a" }],
      Marker: "m1",
    })
    mockSend.mockResolvedValueOnce({
      DBSubnetGroups: [{ DBSubnetGroupName: "b" }],
    })

    const result = await callQueryFn(rdsSubnetGroupsQueryOptions)

    expectSecondPageAsked(DescribeDBSubnetGroupsCommand)

    expect(
      result.DBSubnetGroups?.map((g) => g.DBSubnetGroupName),
    ).toStrictEqual(["a", "b"])
  })

  it("parameterGroups", async () => {
    mockSend.mockResolvedValueOnce({
      DBParameterGroups: [{ DBParameterGroupName: "a" }],
      Marker: "m1",
    })
    mockSend.mockResolvedValueOnce({
      DBParameterGroups: [{ DBParameterGroupName: "b" }],
    })

    const result = await callQueryFn(rdsParameterGroupsQueryOptions)

    expectSecondPageAsked(DescribeDBParameterGroupsCommand)

    expect(
      result.DBParameterGroups?.map((g) => g.DBParameterGroupName),
    ).toStrictEqual(["a", "b"])
  })

  it("parameters", async () => {
    mockSend.mockResolvedValueOnce({
      Parameters: [{ ParameterName: "a" }],
      Marker: "m1",
    })
    mockSend.mockResolvedValueOnce({ Parameters: [{ ParameterName: "b" }] })

    const result = await callQueryFn(rdsParametersQueryOptions("orders-pg"))

    expectSecondPageAsked(DescribeDBParametersCommand)

    expect(mockSend.mock.calls[1]?.[0].input.DBParameterGroupName).toBe(
      "orders-pg",
    )

    expect(result.Parameters?.map((p) => p.ParameterName)).toStrictEqual([
      "a",
      "b",
    ])
  })

  it("dbSnapshots", async () => {
    mockSend.mockResolvedValueOnce({
      DBSnapshots: [{ DBSnapshotIdentifier: "a" }],
      Marker: "m1",
    })
    mockSend.mockResolvedValueOnce({
      DBSnapshots: [{ DBSnapshotIdentifier: "b" }],
    })

    const result = await callQueryFn(rdsDBSnapshotsQueryOptions)

    expectSecondPageAsked(DescribeDBSnapshotsCommand)

    expect(
      result.DBSnapshots?.map((s) => s.DBSnapshotIdentifier),
    ).toStrictEqual(["a", "b"])
  })

  it("an instance's dbSnapshots", async () => {
    mockSend.mockResolvedValueOnce({
      DBSnapshots: [{ DBSnapshotIdentifier: "a" }],
      Marker: "m1",
    })
    mockSend.mockResolvedValueOnce({
      DBSnapshots: [{ DBSnapshotIdentifier: "b" }],
    })

    const result = await callQueryFn(
      rdsInstanceDBSnapshotsQueryOptions("orders-db"),
    )

    expectSecondPageAsked(DescribeDBSnapshotsCommand)

    expect(mockSend.mock.calls[1]?.[0].input.DBInstanceIdentifier).toBe(
      "orders-db",
    )

    expect(
      result.DBSnapshots?.map((s) => s.DBSnapshotIdentifier),
    ).toStrictEqual(["a", "b"])
  })

  it("stops before the next page once the query is cancelled", async () => {
    const controller = new AbortController()
    mockSend.mockImplementationOnce(async () => {
      controller.abort()

      return await Promise.resolve({
        DBSnapshots: [{ DBSnapshotIdentifier: "a" }],
        Marker: "m1",
      })
    })

    const { queryFn } = rdsDBSnapshotsQueryOptions

    if (queryFn === undefined) {
      throw new TypeError("rdsDBSnapshotsQueryOptions has no queryFn")
    }

    await expect(
      queryFn({
        client: createTestQueryClient(),
        meta: undefined,
        queryKey: rdsDBSnapshotsQueryOptions.queryKey,
        signal: controller.signal,
      }),
    ).rejects.toThrow("aborted")
    expect(mockSend).toHaveBeenCalledOnce()
    expect(mockSend.mock.calls[0]?.[1]).toStrictEqual({
      abortSignal: controller.signal,
    })
  })
})
