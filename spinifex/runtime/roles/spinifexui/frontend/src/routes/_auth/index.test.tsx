import { screen } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { createTestQueryClient, renderWithClient } from "@/test/render"

const { sdk, session } = vi.hoisted(() => {
  interface SdkCommand {
    readonly input: object
  }

  return {
    sdk: {
      send: vi.fn<(command: SdkCommand) => Promise<unknown>>(async () => ({})),
    },
    session: { hosted: true, account: "000000000002" },
  }
})

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(sdk.send)
})

vi.mock("@/lib/auth", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/auth")>()),
  getCredentials: () =>
    session.hosted
      ? null
      : {
          accessKeyId: "AKIAIOSFODNN7EXAMPLE",
          secretAccessKey: "example",
          expiration: "2026-12-14T23:00:00Z",
        },
}))

vi.mock("@/lib/hosted-session", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/hosted-session")>()),
  getHostedSession: () =>
    session.hosted
      ? {
          account: session.account,
          arn: `arn:aws:sts::${session.account}:assumed-role/reader/session`,
          expiration: "2026-12-14T23:00:00Z",
        }
      : null,
}))

vi.mock("@/components/admin-dashboard-panel", () => ({
  AdminDashboardPanel: () => <p>cluster panel</p>,
}))

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal, {})
})

import { loadDashboard } from "./-components/dashboard-reads"
import { Route } from "./index"

function denied(): Error {
  const error = new Error("You are not authorized to perform this operation.")
  error.name = "UnauthorizedOperation"

  return error
}

const instance = {
  Reservations: [
    {
      Instances: [
        {
          InstanceId: "i-0hosted0001",
          InstanceType: "t3.micro",
          State: { Name: "running" },
        },
      ],
    },
  ],
}

// One fixture reply per SDK command name.
type Answers = Record<string, () => Promise<unknown>>

// Answers for the shared dashboard reads; a test overrides one to fail it.
const sharedAnswers = {
  DescribeInstancesCommand: async () => instance,
  DescribeVolumesCommand: async () => ({
    Volumes: [{ VolumeId: "vol-0hosted0001", Size: 8, State: "in-use" }],
  }),
  DescribeVpcsCommand: async () => ({
    Vpcs: [{ VpcId: "vpc-0hosted0001", CidrBlock: "10.0.0.0/16" }],
  }),
  DescribeKeyPairsCommand: async () => ({ KeyPairs: [] }),
  DescribeSecurityGroupsCommand: async () => ({ SecurityGroups: [] }),
  DescribeNatGatewaysCommand: async () => ({ NatGateways: [] }),
  DescribeAddressesCommand: async () => ({ Addresses: [] }),
  DescribeInternetGatewaysCommand: async () => ({ InternetGateways: [] }),
  ListBucketsCommand: async () => ({ Buckets: [{ Name: "admin-bucket" }] }),
} satisfies Answers

function answer(overrides: Answers = {}) {
  const answers = new Map(Object.entries({ ...sharedAnswers, ...overrides }))

  sdk.send.mockReset()
  sdk.send.mockImplementation(async (command) => {
    const reply = answers.get(command.constructor.name)

    if (!reply) {
      throw new Error(`unexpected ${command.constructor.name}`)
    }

    return await reply()
  })
}

async function renderDashboard(queryClient = createTestQueryClient()) {
  const Dashboard = Route.options.component

  if (!Dashboard) {
    throw new Error("route has no component")
  }

  await Dashboard.preload?.()
  renderWithClient(<Dashboard />, queryClient)
}

// The narrow hosted dashboard with the given answer to its DescribeInstances read.
async function renderHosted(instances: () => Promise<unknown>) {
  answer({
    DescribeRegionsCommand: async () => ({
      Regions: [{ RegionName: "ap-southeast-2" }],
    }),
    DescribeInstancesCommand: instances,
  })
  await renderDashboard()
}

const callsOf = (name: string) =>
  sdk.send.mock.calls.filter(([c]) => c.constructor.name === name).length

describe("hosted dashboard outside the admin account", () => {
  beforeEach(() => {
    session.hosted = true
    session.account = "000000000002"
  })

  it("shows the instances a role may read beside its regions", async () => {
    await renderHosted(async () => instance)

    await expect(
      screen.findByText("i-0hosted0001"),
    ).resolves.toBeInTheDocument()
    expect(screen.getByText("ap-southeast-2")).toBeInTheDocument()
    expect(screen.queryByText("cluster panel")).not.toBeInTheDocument()
  })

  it("keeps the regions usable when the role may not read instances", async () => {
    await renderHosted(async () => {
      throw denied()
    })

    await expect(
      screen.findByText("Instances are not available to this role"),
    ).resolves.toBeInTheDocument()
    expect(screen.getByText("ap-southeast-2")).toBeInTheDocument()
    expect(callsOf("DescribeInstancesCommand")).toBe(1)
  })

  it("does not call another instances failure a permission denial", async () => {
    await renderHosted(async () => {
      throw new Error("gateway unreachable")
    })

    // An outage keeps the default retries, about seven seconds of backoff.
    await expect(
      screen.findByText("Instances could not be loaded", undefined, {
        timeout: 10_000,
      }),
    ).resolves.toBeInTheDocument()
    expect(
      screen.queryByText("Instances are not available to this role"),
    ).not.toBeInTheDocument()
    expect(screen.getByText("ap-southeast-2")).toBeInTheDocument()
  }, 15_000)
})

describe("shared dashboard for a hosted session in the admin account", () => {
  beforeEach(() => {
    session.hosted = true
    session.account = "000000000001"
  })

  it("shows the compute and cluster cards without a bucket read", async () => {
    answer()
    const queryClient = createTestQueryClient()

    await loadDashboard(queryClient)
    await renderDashboard(queryClient)

    await expect(
      screen.findByText("i-0hosted0001"),
    ).resolves.toBeInTheDocument()
    expect(screen.getByText("vol-0hosted0001")).toBeInTheDocument()
    expect(screen.getByText("vpc-0hosted0001")).toBeInTheDocument()
    expect(screen.getByText("cluster panel")).toBeInTheDocument()
    expect(screen.queryByText("S3 Buckets")).not.toBeInTheDocument()
    expect(callsOf("ListBucketsCommand")).toBe(0)
  })

  it("shows a denied read on its card while the others load", async () => {
    answer({
      DescribeVolumesCommand: async () => {
        throw denied()
      },
    })
    const queryClient = createTestQueryClient()

    await loadDashboard(queryClient)
    await renderDashboard(queryClient)

    await expect(
      screen.findByText("Volumes are not available to this role"),
    ).resolves.toBeInTheDocument()
    expect(screen.getByText("i-0hosted0001")).toBeInTheDocument()
    expect(screen.getByText("vpc-0hosted0001")).toBeInTheDocument()
    expect(screen.queryByText("No volumes")).not.toBeInTheDocument()
    expect(callsOf("DescribeVolumesCommand")).toBe(1)
  })
})

describe("shared dashboard for an access-key session", () => {
  beforeEach(() => {
    session.hosted = false
  })

  it("keeps the bucket card", async () => {
    answer()
    const queryClient = createTestQueryClient()

    await loadDashboard(queryClient)
    await renderDashboard(queryClient)

    await expect(screen.findByText("admin-bucket")).resolves.toBeInTheDocument()
    expect(screen.getByText("i-0hosted0001")).toBeInTheDocument()
    expect(callsOf("ListBucketsCommand")).toBe(1)
  })

  it("loads the page when one read is denied", async () => {
    answer({
      ListBucketsCommand: async () => {
        const error = new Error("Access Denied")
        error.name = "AccessDenied"
        throw error
      },
    })
    const queryClient = createTestQueryClient()

    await loadDashboard(queryClient)
    await renderDashboard(queryClient)

    await expect(
      screen.findByText("S3 Buckets are not available to this role"),
    ).resolves.toBeInTheDocument()
    expect(screen.getByText("i-0hosted0001")).toBeInTheDocument()
    expect(screen.queryByText("No buckets")).not.toBeInTheDocument()
  })
})
