import { render, screen } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { SidebarProvider } from "@/components/ui/sidebar"

import { SidebarLayout } from "./sidebar-layout"

const { mockNavigate, mockEndHostedSession, mockGetHostedSession } = vi.hoisted(
  () => ({
    mockNavigate: vi.fn(),
    mockEndHostedSession: vi.fn(),
    mockGetHostedSession: vi.fn(),
  }),
)

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return {
    ...(await mockRouter(importOriginal, { navigate: mockNavigate })),
    useLocation: () => "/",
  }
})

vi.mock("@/lib/hosted-session", () => ({
  endHostedSession: (): unknown => mockEndHostedSession(),
  getHostedSession: (): unknown => mockGetHostedSession(),
}))

vi.mock("@tanstack/react-query", () => ({
  useQueryClient: () => ({ clear: vi.fn() }),
}))

const mockUseAdmin = vi.fn()

vi.mock("@/hooks/use-admin", () => ({
  useAdmin: (): unknown => mockUseAdmin(),
}))

const mockIsOchreEnabled = vi.fn()
const mockIsMigrationEnabled = vi.fn()

vi.mock("@/lib/cluster-config", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/cluster-config")>()

  return {
    ...actual,
    isOchreEnabled: (): unknown => mockIsOchreEnabled(),
    isMigrationEnabled: (): unknown => mockIsMigrationEnabled(),
  }
})

function renderSidebar() {
  return render(
    <SidebarProvider>
      <SidebarLayout />
    </SidebarProvider>,
  )
}

describe("SidebarLayout", () => {
  beforeEach(() => {
    mockIsMigrationEnabled.mockReturnValue(false)
  })

  it("has no migration entry when the node has migration off", () => {
    mockUseAdmin.mockReturnValue({ isAdmin: true })
    mockIsOchreEnabled.mockReturnValue(false)

    renderSidebar()

    expect(screen.queryByText("Migrate from AWS")).not.toBeInTheDocument()
    expect(screen.queryByTestId("beta-badge")).not.toBeInTheDocument()
  })

  it("shows the migration entry with a Beta badge when the node has migration on", () => {
    mockUseAdmin.mockReturnValue({ isAdmin: false })
    mockIsOchreEnabled.mockReturnValue(false)
    mockIsMigrationEnabled.mockReturnValue(true)

    renderSidebar()

    const item = screen.getByText("Migrate from AWS").closest("li")

    expect(item).not.toBeNull()
    expect(item).toHaveTextContent("Beta")
    expect(screen.getAllByTestId("beta-badge")).toHaveLength(1)
  })

  it("hides the Ochre nav group when the flag is off", () => {
    mockUseAdmin.mockReturnValue({ isAdmin: true })
    mockIsOchreEnabled.mockReturnValue(false)

    renderSidebar()

    expect(screen.queryByText("Ochre")).not.toBeInTheDocument()
    expect(screen.queryByText("Knowledge Bases")).not.toBeInTheDocument()
  })

  it("shows the Ochre nav group when the flag is on", () => {
    mockUseAdmin.mockReturnValue({ isAdmin: true })
    mockIsOchreEnabled.mockReturnValue(true)

    renderSidebar()

    expect(screen.getByText("Ochre")).toBeInTheDocument()
    expect(screen.getByText("Knowledge Bases")).toBeInTheDocument()
    expect(screen.getByText("Guardrails")).toBeInTheDocument()
    expect(screen.getByText("Playground")).toBeInTheDocument()
  })

  it("renders each item as a link rather than a button inside a link", () => {
    mockUseAdmin.mockReturnValue({ isAdmin: false })
    mockIsOchreEnabled.mockReturnValue(false)

    renderSidebar()

    const link = screen.getByRole("link", { name: "Instances" })

    expect(link).toHaveAttribute("href", "/ec2/describe-instances")
    expect(link.querySelector("button")).toBeNull()
  })

  it("hides admin-only items from non-admins", () => {
    mockUseAdmin.mockReturnValue({ isAdmin: false })
    mockIsOchreEnabled.mockReturnValue(false)

    renderSidebar()

    expect(screen.getByText("Buckets")).toBeInTheDocument()
    expect(screen.queryByText("Nodes")).not.toBeInTheDocument()
    expect(screen.queryByText("Service Metrics")).not.toBeInTheDocument()
    expect(screen.queryByText("Docs")).not.toBeInTheDocument()
  })

  it("folds the group holding the current page when asked", async () => {
    mockUseAdmin.mockReturnValue({ isAdmin: false })
    mockIsOchreEnabled.mockReturnValue(false)
    const user = userEvent.setup()

    renderSidebar()

    const dashboard = screen.getByRole("link", { name: "Dashboard" })

    expect(dashboard).toBeVisible()

    await user.click(screen.getByRole("button", { name: "General" }))

    expect(screen.queryByRole("link", { name: "Dashboard" })).toBeNull()
  })

  describe("sign out", () => {
    beforeEach(() => {
      mockUseAdmin.mockReturnValue({ isAdmin: false })
      mockIsOchreEnabled.mockReturnValue(false)
      mockNavigate.mockReset()
      mockEndHostedSession.mockReset()
    })

    it("ends a hosted session on the server before the login page", async () => {
      mockGetHostedSession.mockReturnValue({ account: "000000000000" })
      mockEndHostedSession.mockResolvedValue(true)
      const user = userEvent.setup()

      renderSidebar()
      await user.click(screen.getByRole("button", { name: "Sign out" }))

      expect(mockEndHostedSession).toHaveBeenCalledOnce()
      expect(mockEndHostedSession.mock.invocationCallOrder[0]).toBeLessThan(
        mockNavigate.mock.invocationCallOrder[0] ?? 0,
      )
      expect(mockNavigate).toHaveBeenCalledWith(
        expect.objectContaining({
          to: "/login",
          search: { reason: "signed-out" },
        }),
      )
    })

    it("keeps the session and allows a retry when the server refuses", async () => {
      mockGetHostedSession.mockReturnValue({ account: "000000000000" })
      mockEndHostedSession
        .mockResolvedValueOnce(false)
        .mockResolvedValueOnce(true)
      const user = userEvent.setup()

      renderSidebar()
      await user.click(screen.getByRole("button", { name: "Sign out" }))

      expect(mockNavigate).not.toHaveBeenCalled()
      expect(screen.getByRole("alert")).toHaveTextContent(
        "Sign-out failed. Try again.",
      )

      await user.click(screen.getByRole("button", { name: "Sign out" }))

      expect(mockEndHostedSession).toHaveBeenCalledTimes(2)
      expect(mockNavigate).toHaveBeenCalledWith(
        expect.objectContaining({ search: { reason: "signed-out" } }),
      )
    })

    it("needs no server call for an access-key session", async () => {
      mockGetHostedSession.mockReturnValue(null)
      const user = userEvent.setup()

      renderSidebar()
      await user.click(screen.getByRole("button", { name: "Sign out" }))

      expect(mockEndHostedSession).not.toHaveBeenCalled()
      expect(mockNavigate).toHaveBeenCalledWith(
        expect.objectContaining({ search: { reason: "signed-out" } }),
      )
    })
  })
})
