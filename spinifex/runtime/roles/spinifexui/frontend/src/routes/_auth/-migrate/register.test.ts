import type { AnyRoute } from "@tanstack/react-router"
import { describe, expect, it } from "vitest"

import { routeTree } from "@/routeTree.gen"

import { registerMigrationRoutes } from "./register"

function childrenOf(route: AnyRoute): AnyRoute[] {
  const children: unknown = route.children

  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- SAFETY: a route's children are routes
  return Array.isArray(children) ? (children as AnyRoute[]) : []
}

describe("registerMigrationRoutes", () => {
  it("adds the migration route after every generated signed-in route", () => {
    const auth = childrenOf(routeTree).find(
      (route) => "id" in route.options && route.options.id === "/_auth",
    )

    if (!auth) {
      throw new Error("the generated tree has no /_auth route")
    }

    const before = childrenOf(auth)

    registerMigrationRoutes(routeTree)

    const after = childrenOf(auth)

    expect(after.slice(0, before.length)).toStrictEqual(before)
    expect(after).toHaveLength(before.length + 1)
    expect(after.at(-1)?.options).toMatchObject({ path: "migrate" })
    expect(
      childrenOf(after.at(-1) ?? auth).map((route): unknown =>
        "path" in route.options ? route.options.path : "",
      ),
    ).toStrictEqual([
      "/",
      "connect",
      "assessment",
      "generate",
      "copy",
      "apply",
      "verify",
      "cutover",
    ])
  })
})
