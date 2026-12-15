import { QueryClientProvider } from "@tanstack/react-query"
import {
  createMemoryHistory,
  createRouter,
  RouterProvider,
} from "@tanstack/react-router"
import { render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

const areaPagesImported = vi.hoisted(() => vi.fn())
const realClientImported = vi.hoisted(() => vi.fn())

// Each records an import; a disabled console must reach neither module.
vi.mock("./area-pages", () => {
  areaPagesImported()

  return {}
})

vi.mock("@/lib/migration/real-client", () => {
  realClientImported()

  return {}
})

vi.mock("@/lib/sts", () => ({
  getStsClient: () => ({
    send: vi.fn().mockResolvedValue({
      Account: "000000000002",
      Arn: "arn:aws:iam::000000000002:user/test",
    }),
  }),
}))

vi.mock("@/lib/auth", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/auth")>()

  return {
    ...actual,
    getCredentials: () => ({
      accessKeyId: "test",
      secretAccessKey: "test",
      sessionToken: "test",
      expiration: "2099-01-01T00:00:00Z",
    }),
  }
})

vi.mock("@/lib/cluster-config", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/cluster-config")>()

  return {
    ...actual,
    isOchreEnabled: () => false,
    isMigrationEnabled: () => false,
  }
})

import { ThemeProvider } from "@/components/theme-provider"
import { SidebarProvider } from "@/components/ui/sidebar"
import { routeTree } from "@/routeTree.gen"
import { createTestQueryClient } from "@/test/render"

import { addMigrationRoutes } from "./area"

addMigrationRoutes(routeTree)

describe("migration area with migration off", () => {
  it("answers a deep link with the not-enabled page and loads no migration code", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch")
    const queryClient = createTestQueryClient()
    const router = createRouter({
      routeTree,
      context: { queryClient },
      history: createMemoryHistory({ initialEntries: ["/migrate/connect"] }),
    })

    render(
      <ThemeProvider>
        <QueryClientProvider client={queryClient}>
          <SidebarProvider>
            <RouterProvider router={router} />
          </SidebarProvider>
        </QueryClientProvider>
      </ThemeProvider>,
    )

    const page = await screen.findByTestId("migration-not-enabled")

    expect(page).toHaveTextContent(
      "Migration from AWS is not turned on for this cluster.",
    )
    expect(page).toHaveTextContent("Beta")
    expect(
      screen.queryByText("Migrate from AWS", { selector: "a *" }),
    ).toBeNull()
    expect(areaPagesImported).not.toHaveBeenCalled()
    expect(realClientImported).not.toHaveBeenCalled()
    expect(
      fetchSpy.mock.calls.filter((call) =>
        JSON.stringify(call).includes("migration"),
      ),
    ).toStrictEqual([])
  })
})
