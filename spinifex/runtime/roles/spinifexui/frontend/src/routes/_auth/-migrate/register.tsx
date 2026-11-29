import {
  type AnyRoute,
  createRoute,
  Outlet,
  Route,
} from "@tanstack/react-router"
import type { ReactNode } from "react"

import { MigrationClientContext } from "@/lib/migration/queries"

import { useMigrationSessionClient } from "./-components/client"
import { ApplyPage } from "./apply-page"
import { AssessmentPage } from "./assessment-page"
import { ConnectPage } from "./connect-page"
import { CopyPage } from "./copy-page"
import { CutoverPage } from "./cutover-page"
import { GeneratePage } from "./generate-page"
import { OverviewPage } from "./overview-page"
import { VerifyPage } from "./verify-page"

function MigrateArea() {
  const migrationClient = useMigrationSessionClient()

  return (
    <MigrationClientContext value={migrationClient}>
      <Outlet />
    </MigrationClientContext>
  )
}

const PAGES: { path: string; title: string; component: () => ReactNode }[] = [
  { path: "/", title: "Migrate from AWS", component: OverviewPage },
  { path: "connect", title: "Connect", component: ConnectPage },
  { path: "assessment", title: "Assess", component: AssessmentPage },
  { path: "generate", title: "Generate", component: GeneratePage },
  { path: "copy", title: "Copy data", component: CopyPage },
  { path: "apply", title: "Apply", component: ApplyPage },
  { path: "verify", title: "Verify", component: VerifyPage },
  { path: "cutover", title: "Cut over", component: CutoverPage },
]

export function migrationRoute(auth: AnyRoute): AnyRoute {
  const area = createRoute({
    getParentRoute: () => auth,
    path: "migrate",
    component: MigrateArea,
  })

  return area.addChildren(
    PAGES.map((page) =>
      createRoute({
        getParentRoute: () => area,
        path: page.path,
        head: () => ({
          meta: [{ title: `${page.title} | Migrate from AWS` }],
        }),
        component: page.component,
      }),
    ),
  )
}

// addChildren replaces a route's children, so the generated signed-in routes
// are passed back with the migration route after them. Route IDs exist only
// after the router starts, so the match is on the generated route's option.
function routesOf(route: AnyRoute): AnyRoute[] {
  const children: unknown = route.children

  return Array.isArray(children)
    ? children.filter((child): child is AnyRoute => child instanceof Route)
    : []
}

export function registerMigrationRoutes(tree: AnyRoute): void {
  const auth = routesOf(tree).find(
    (route) => "id" in route.options && route.options.id === "/_auth",
  )

  if (!auth) {
    throw new Error("the route tree has no /_auth route")
  }

  auth.addChildren([...routesOf(auth), migrationRoute(auth)])
}
