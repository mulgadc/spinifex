import {
  type AnyRoute,
  createRoute,
  lazyRouteComponent,
  notFound,
  Route,
} from "@tanstack/react-router"

import { isMigrationEnabled } from "@/lib/cluster-config"

import { MigrationNotEnabled } from "./not-enabled"

// The area loads as its own chunk, only when a migration route loads.
const lazyPage = (name: keyof typeof import("./area-pages")) =>
  lazyRouteComponent(async () => await import("./area-pages"), name)

export const MIGRATION_PAGES = [
  { path: "/", title: "Migrate from AWS", page: "ResumePage" },
  { path: "connect", title: "Connect", page: "ConnectPage" },
  { path: "discover", title: "Discover", page: "DiscoverPage" },
  { path: "run", title: "Migrate", page: "RunPage" },
  { path: "result", title: "Cut over", page: "ResultPage" },
] as const

// A notFound from beforeLoad stops the child routes before their chunks load
// and renders the migration route's notFoundComponent.
export function requireMigrationEnabled(): void {
  if (!isMigrationEnabled()) {
    notFound({ throw: true })
  }
}

export function migrationRoute(auth: AnyRoute): AnyRoute {
  const area = createRoute({
    getParentRoute: () => auth,
    path: "migrate",
    beforeLoad: requireMigrationEnabled,
    notFoundComponent: MigrationNotEnabled,
    component: lazyPage("MigrateArea"),
  })

  return area.addChildren(
    MIGRATION_PAGES.map((page) =>
      createRoute({
        getParentRoute: () => area,
        path: page.path,
        head: () => ({
          meta: [{ title: `${page.title} | Migrate from AWS` }],
        }),
        component: lazyPage(page.page),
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

export function addMigrationRoutes(tree: AnyRoute): void {
  const auth = routesOf(tree).find(
    (route) => "id" in route.options && route.options.id === "/_auth",
  )

  if (!auth) {
    throw new Error("the route tree has no /_auth route")
  }

  auth.addChildren([...routesOf(auth), migrationRoute(auth)])
}
