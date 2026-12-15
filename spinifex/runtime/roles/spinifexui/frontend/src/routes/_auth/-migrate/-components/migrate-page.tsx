import type { ReactNode } from "react"

import { BetaBadge } from "@/components/beta-badge"
import { PanelSpinner } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { Button } from "@/components/ui/button"
import type { MigrationFlow, StepId } from "@/lib/migration/flow"

import { useStartOver } from "./client"
import { useMigrateNavigate } from "./links"
import { LiveBadge } from "./live-badge"
import { StepList } from "./step-list"
import { useMigrationFlow } from "./use-flow"

// The frame of every migration step: title, steps and the live marker, then
// the step once the current migration has loaded.
export function MigratePage({
  step,
  children,
}: {
  step: StepId
  children: (flow: MigrationFlow) => ReactNode
}) {
  const { flow, isPending, error } = useMigrationFlow()
  const startOver = useStartOver()
  const navigate = useMigrateNavigate()

  return (
    <>
      <div className="mb-6 flex flex-wrap items-center justify-between gap-x-6 gap-y-3">
        <div className="flex items-center gap-3">
          <h1 className="text-2xl font-semibold tracking-tight">
            Migrate from AWS
          </h1>
          <BetaBadge />
          {step !== "result" && <LiveBadge />}
          <Button
            data-testid="start-over"
            title="Ends the Spinifex side of the connection. Delete the stack in AWS to remove its access."
            onClick={async () => {
              await startOver()
              navigate("/migrate/connect")
            }}
            size="xs"
            variant="ghost"
          >
            Start over
          </Button>
        </div>
        <StepList current={step} flow={flow} />
      </div>
      {error && (
        <ErrorBanner error={error} msg="Could not read the migration" />
      )}
      {isPending ? <PanelSpinner /> : children(flow)}
    </>
  )
}
