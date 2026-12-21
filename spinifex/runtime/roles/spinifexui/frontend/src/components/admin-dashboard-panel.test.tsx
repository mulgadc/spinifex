import { screen } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { describe, expect, it, vi } from "vitest"

import { createTestQueryClient, renderWithClient } from "@/test/render"

const mockUseAdmin = vi.fn()

vi.mock("@/hooks/use-admin", () => ({
  useAdmin: (): unknown => mockUseAdmin(),
}))

const navigate = vi.hoisted(() => vi.fn())

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal, { navigate })
})

vi.mock("@tanstack/react-query", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@tanstack/react-query")>()

  return {
    ...actual,
    useQuery: vi.fn(),
  }
})

import { useQuery } from "@tanstack/react-query"

import { AdminDashboardPanel } from "./admin-dashboard-panel"

const mockUseQuery = vi.mocked(useQuery)

const version = {
  version: "1.2.3",
  commit: "abc1234",
  os: "linux",
  arch: "amd64",
  license: "open-source",
}

const nodeData = {
  node: "node-1",
  status: "Ready",
  host: "10.0.0.1",
  region: "us-east-1",
  az: "us-east-1a",
  uptime: 90_061,
  services: ["ec2", "ebs"],
  vm_count: 3,
  total_vcpu: 16,
  total_mem_gb: 32,
  alloc_vcpu: 8,
  alloc_mem_gb: 16,
  instance_types: [],
  nats_role: "leader",
  predastore_role: "primary",
}

function deniedError(): Error {
  const error = new Error("not authorized")
  error.name = "AccessDenied"

  return error
}

function setupMocks({
  isAdmin = true,
  hostedOperator = false,
  license = "open-source",
  nodes = [nodeData],
  vms = [{ instance_id: "i-1", status: "running" }],
  clusterMode = "single-node",
  versionError = null,
  nodesError = null,
}: {
  isAdmin?: boolean
  hostedOperator?: boolean
  license?: string
  nodes?: (typeof nodeData)[]
  vms?: { instance_id: string; status: string }[]
  clusterMode?: string
  versionError?: Error | null
  nodesError?: Error | null
} = {}) {
  const admitted = isAdmin || hostedOperator
  const hasVersion = admitted && versionError === null

  mockUseAdmin.mockReturnValue({
    isAdmin,
    hostedOperator,
    version: hasVersion ? version : null,
    versionError,
    license: hasVersion ? license : null,
  })

  // SAFETY: the panel calls useQuery with a query key alone and reads only data and error.
  mockUseQuery.mockImplementation(((opts: { queryKey: string[] }) => {
    if (opts.queryKey[1] === "nodes") {
      // SAFETY: the panel reads only data and error from a query result.
      return (
        nodesError
          ? { data: undefined, error: nodesError }
          : { data: { nodes, cluster_mode: clusterMode }, error: null }
      ) as ReturnType<typeof useQuery>
    }

    // SAFETY: the panel reads only data from a query result.
    return { data: { vms } } as ReturnType<typeof useQuery>
  }) as typeof useQuery)
}

describe("AdminDashboardPanel", () => {
  it("returns null when not admin", () => {
    setupMocks({ isAdmin: false })

    const { container } = renderWithClient(
      <AdminDashboardPanel />,
      createTestQueryClient(),
    )

    expect(container.firstChild).toBeNull()
  })

  it("renders version info", () => {
    setupMocks()
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("1.2.3")).toBeInTheDocument()
    expect(screen.getByText("abc1234")).toBeInTheDocument()
    expect(screen.getByText("linux/amd64")).toBeInTheDocument()
  })

  it("renders region from first node", () => {
    setupMocks()
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("us-east-1")).toBeInTheDocument()
  })

  it("renders license info for open-source", () => {
    setupMocks({ license: "open-source" })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("Open Source (AGPLv3)")).toBeInTheDocument()
    expect(screen.getByText("Community")).toBeInTheDocument()
  })

  it("renders license info for commercial", () => {
    setupMocks({ license: "commercial" })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("Commercial")).toBeInTheDocument()
    expect(screen.getByText("Standard")).toBeInTheDocument()
  })

  it("shows upgrade link for open-source license", () => {
    setupMocks({ license: "open-source" })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    const links = screen.getAllByRole("link")

    const upgradeLink = links.find((l) =>
      l.textContent?.includes("Upgrade to Commercial"),
    )

    expect(upgradeLink).toBeInTheDocument()
  })

  it("does not show upgrade link for commercial license", () => {
    setupMocks({ license: "commercial" })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.queryByText(/Upgrade to Commercial/)).not.toBeInTheDocument()
  })

  it("renders cluster status with node and VM counts", () => {
    setupMocks()
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("single-node")).toBeInTheDocument()
  })

  it("renders vCPU and memory allocation", () => {
    setupMocks()
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    // vCPU
    expect(screen.getByText("8 / 16")).toBeInTheDocument()
    // memory
    expect(screen.getByText("16.0 / 32.0 GB")).toBeInTheDocument()
  })

  it("opens the nodes table by default and collapses it on click", async () => {
    setupMocks()
    const user = userEvent.setup()
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())

    expect(screen.getByRole("link", { name: "node-1" })).toHaveAttribute(
      "href",
      "/nodes",
    )
    expect(screen.getByText("10.0.0.1")).toBeInTheDocument()
    expect(screen.getByText("ready")).toHaveAttribute("data-tone", "success")

    await user.click(screen.getByText("Nodes (1)"))

    expect(screen.queryByText("10.0.0.1")).not.toBeInTheDocument()
  })

  it("opens the node on the Nodes page when its row is clicked", async () => {
    setupMocks()
    const user = userEvent.setup()
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())

    await user.click(screen.getByText("10.0.0.1"))

    expect(navigate).toHaveBeenCalledWith({
      to: "/nodes",
      search: { selected: "node-1", tab: "overview", create: false },
    })
  })

  it("formats uptime in days and hours", () => {
    setupMocks()
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    // 90061 seconds = 1d 1h
    expect(screen.getByText("1d 1h")).toBeInTheDocument()
  })

  it("renders add-ons as locked for open-source", () => {
    setupMocks({ license: "open-source" })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("Air-gap Support")).toBeInTheDocument()
    expect(screen.getByText("NVIDIA Bluefield DPU")).toBeInTheDocument()
    expect(screen.getByText("NVIDIA MIG Support")).toBeInTheDocument()
  })

  it("renders add-ons as active for commercial", () => {
    setupMocks({ license: "commercial" })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    const activeBadges = screen.getAllByText("active")
    expect(activeBadges).toHaveLength(3)
    expect(activeBadges[0]).toHaveAttribute("data-tone", "success")
  })

  it("does not show nodes section when there are no nodes", () => {
    setupMocks({ nodes: [] })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.queryByText(/Nodes \(/)).not.toBeInTheDocument()
  })

  it("formats uptime in hours and minutes when less than a day", () => {
    // 2h 1m
    const shortUptimeNode = { ...nodeData, uptime: 7260 }
    setupMocks({ nodes: [shortUptimeNode] })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("2h 1m")).toBeInTheDocument()
  })

  it("opens for a hosted session in the admin account", () => {
    setupMocks({ isAdmin: false, hostedOperator: true })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("8 / 16")).toBeInTheDocument()
    expect(screen.getByText("1.2.3")).toBeInTheDocument()
  })

  it("keeps the cluster card when the version read is denied", () => {
    setupMocks({
      isAdmin: false,
      hostedOperator: true,
      versionError: deniedError(),
    })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("8 / 16")).toBeInTheDocument()
    expect(screen.getByText("us-east-1")).toBeInTheDocument()
    expect(
      screen.getByText("Build information is not available to this role"),
    ).toBeInTheDocument()
    expect(
      screen.getByText("License information is not available to this role"),
    ).toBeInTheDocument()
    expect(screen.queryByText("Open Source (AGPLv3)")).not.toBeInTheDocument()
  })

  it("does not call another version failure a denial", () => {
    setupMocks({ versionError: new Error("gateway unreachable") })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(
      screen.getByText("Build information could not be loaded"),
    ).toBeInTheDocument()
    expect(screen.getByText("8 / 16")).toBeInTheDocument()
  })

  it("shows a denied node read on the cluster card only", () => {
    setupMocks({ nodesError: deniedError() })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(
      screen.getByText("Cluster status is not available to this role"),
    ).toBeInTheDocument()
    expect(screen.queryByText(/Nodes ready/)).not.toBeInTheDocument()
    expect(screen.getByText("1.2.3")).toBeInTheDocument()
  })

  it("formats uptime in minutes only when less than an hour", () => {
    // 5m
    const shortUptimeNode = { ...nodeData, uptime: 300 }
    setupMocks({ nodes: [shortUptimeNode] })
    renderWithClient(<AdminDashboardPanel />, createTestQueryClient())
    expect(screen.getByText("5m")).toBeInTheDocument()
  })
})
