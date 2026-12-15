import { CSPProvider } from "@base-ui/react/csp-provider"
import { QueryClientProvider } from "@tanstack/react-query"
import { createRouter, RouterProvider } from "@tanstack/react-router"
import { StrictMode } from "react"
import ReactDOM from "react-dom/client"

import { ThemeProvider } from "@/components/theme-provider"
import { SidebarProvider } from "@/components/ui/sidebar"
import { loadBranding } from "@/lib/branding"
import { loadClusterConfig } from "@/lib/cluster-config"
import {
  createQueryClient,
  followSessionChangesInOtherTabs,
} from "@/lib/query-client"

import { routeTree } from "./routeTree.gen"

import "./styles.css"

const queryClient = createQueryClient()

followSessionChangesInOtherTabs(queryClient)

// A literal comparison, so a default build drops the branch and every module
// that only this import reaches.
if (import.meta.env.VITE_FEATURE_AWS_MIGRATION === "true") {
  const { registerMigrationRoutes } =
    await import("./routes/_auth/-migrate/register")

  registerMigrationRoutes(routeTree)
}

const router = createRouter({
  routeTree,
  context: {
    queryClient,
  },
  defaultPreload: "intent",
  scrollRestoration: true,
  defaultStructuralSharing: true,
  defaultPreloadStaleTime: 0,
})

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router
  }
}

// The region has to be known before anything signs a request, so the config is
// loaded first and a failure is shown instead of the app. The branding loads
// beside it under its own budget and never fails the console.
async function bootstrap(root: ReactDOM.Root) {
  const branding = loadBranding()

  try {
    await loadClusterConfig()
  } catch (error: unknown) {
    root.render(
      <div className="mx-auto my-16 max-w-160 font-system">
        <h1>Console unavailable</h1>
        <p>
          This cluster did not report its region, so the console cannot sign
          requests. Check that the serving node has a region set in its
          configuration.
        </p>
        <pre>{error instanceof Error ? error.message : String(error)}</pre>
      </div>,
    )

    return
  }

  await branding

  root.render(
    <StrictMode>
      {/* The console's CSP blocks inline <style>; styles.css carries the rules. */}
      <CSPProvider disableStyleElements>
        <ThemeProvider defaultTheme="dark" storageKey="spinifex-ui-theme">
          <QueryClientProvider client={queryClient}>
            <SidebarProvider>
              <RouterProvider router={router} />
            </SidebarProvider>
          </QueryClientProvider>
        </ThemeProvider>
      </CSPProvider>
    </StrictMode>,
  )
}

const rootElement = document.querySelector("#app")

if (rootElement && !rootElement.innerHTML) {
  await bootstrap(ReactDOM.createRoot(rootElement))
}
