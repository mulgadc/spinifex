import { type AnyRoute, isNotFound } from "@tanstack/react-router"
import { describe, expect, it, vi } from "vitest"

const mockIsMigrationEnabled = vi.fn()

vi.mock("@/lib/cluster-config", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/cluster-config")>()

  return {
    ...actual,
    isMigrationEnabled: (): unknown => mockIsMigrationEnabled(),
  }
})

import { routeTree } from "@/routeTree.gen"

import { addMigrationRoutes, requireMigrationEnabled } from "./area"
import { MigrationNotEnabled } from "./not-enabled"

function childrenOf(route: AnyRoute): AnyRoute[] {
  const children: unknown = route.children

  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- SAFETY: a route's children are routes
  return Array.isArray(children) ? (children as AnyRoute[]) : []
}

function authRoute(): AnyRoute {
  const auth = childrenOf(routeTree).find(
    (route) => "id" in route.options && route.options.id === "/_auth",
  )

  if (!auth) {
    throw new Error("the generated tree has no /_auth route")
  }

  return auth
}

const before = childrenOf(authRoute())

addMigrationRoutes(routeTree)

const area = childrenOf(authRoute()).at(-1)

describe("addMigrationRoutes", () => {
  it("adds the migration route after every generated signed-in route", () => {
    const after = childrenOf(authRoute())

    expect(after.slice(0, before.length)).toStrictEqual(before)
    expect(after).toHaveLength(before.length + 1)
    expect(area?.options).toMatchObject({ path: "migrate" })
    expect(
      childrenOf(area ?? authRoute()).map((route): unknown =>
        "path" in route.options ? route.options.path : "",
      ),
    ).toStrictEqual(["/", "connect", "discover", "run", "result"])
  })

  it("loads the area and every page lazily, so startup does not fetch them", () => {
    const routes = [area, ...childrenOf(area ?? authRoute())]

    for (const route of routes) {
      expect(route?.options.component).toHaveProperty("preload")
    }

    expect(area?.options.beforeLoad).toBe(requireMigrationEnabled)
  })

  it("answers not found with the not-enabled page while migration is off", () => {
    mockIsMigrationEnabled.mockReturnValue(false)

    let caught: unknown

    try {
      requireMigrationEnabled()
    } catch (error) {
      caught = error
    }

    expect(isNotFound(caught)).toBeTruthy()
    expect(area?.options.notFoundComponent).toBe(MigrationNotEnabled)
  })

  it("lets the area load while migration is on", () => {
    mockIsMigrationEnabled.mockReturnValue(true)

    expect(requireMigrationEnabled).not.toThrow()
  })
})
