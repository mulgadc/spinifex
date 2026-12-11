import { Link, type LinkProps, useNavigate } from "@tanstack/react-router"
import { type ReactNode, useCallback } from "react"

import type { MigratePath } from "@/lib/migration/flow"

// The migration routes are added at run time, so the generated route types do
// not hold their paths. These two wrappers are the only place that casts one.
function routeTo(path: MigratePath): LinkProps["to"] {
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- SAFETY: registerMigrationRoutes adds every MigratePath before the router starts
  return path as LinkProps["to"]
}

export function MigrateLink({
  to,
  className,
  children,
}: {
  to: MigratePath
  className?: string
  children: ReactNode
}) {
  return (
    <Link className={className} to={routeTo(to)}>
      {children}
    </Link>
  )
}

export function useMigrateNavigate(): (to: MigratePath) => void {
  const navigate = useNavigate()

  return useCallback(
    (to) => {
      void navigate({ to: routeTo(to) })
    },
    [navigate],
  )
}
