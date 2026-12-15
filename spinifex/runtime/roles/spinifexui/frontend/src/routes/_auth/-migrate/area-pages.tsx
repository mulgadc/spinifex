import { Outlet } from "@tanstack/react-router"
import { useEffect } from "react"

import { currentStep } from "@/lib/migration/flow"
import { MigrationClientContext } from "@/lib/migration/queries"

import { useMigrationSessionClient } from "./-components/client"
import { useMigrateNavigate } from "./-components/links"
import { useMigrationFlow } from "./-components/use-flow"

export { ConnectPage } from "./connect-page"
export { DiscoverPage } from "./discover-page"
export { ResultPage } from "./result-page"
export { RunPage } from "./run-page"

// /migrate opens the first step that is not done.
export function ResumePage() {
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

export function MigrateArea() {
  const migrationClient = useMigrationSessionClient()

  return (
    <MigrationClientContext value={migrationClient}>
      <Outlet />
    </MigrationClientContext>
  )
}
