import {
  type AnyRoute,
  createRoute,
  Outlet,
  Route,
} from "@tanstack/react-router"
import { type ReactNode, useEffect } from "react"

import { currentStep, MIGRATION_BUNDLE_MARKER } from "@/lib/migration/flow"
import { MigrationClientContext } from "@/lib/migration/queries"

import { useMigrationSessionClient } from "./-components/client"
import { useMigrateNavigate } from "./-components/links"
import { useMigrationFlow } from "./-components/use-flow"
import { ConnectPage } from "./connect-page"
import { DiscoverPage } from "./discover-page"
import { ResultPage } from "./result-page"
import { RunPage } from "./run-page"

// /migrate opens the first step that is not done.
function ResumePage() {
  const { flow, isPending } = useMigrationFlow()
  const navigate = useMigrateNavigate()
  const target = isPending ? undefined : currentStep(flow).path

  useEffect(() => {
    if (target) {
      navigate(target)
    }
  }, [navigate, target])

  return null
}

function MigrateArea() {
  const migrationClient = useMigrationSessionClient()

  return (
    <MigrationClientContext value={migrationClient}>
      <div className="contents" data-area={MIGRATION_BUNDLE_MARKER}>
        <Outlet />
      </div>
    </MigrationClientContext>
  )
}

const PAGES: { path: string; title: string; component: () => ReactNode }[] = [
  { path: "/", title: "Migrate from AWS", component: ResumePage },
  { path: "connect", title: "Connect", component: ConnectPage },
  { path: "discover", title: "Discover", component: DiscoverPage },
  { path: "run", title: "Migrate", component: RunPage },
  { path: "result", title: "Cut over", component: ResultPage },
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
