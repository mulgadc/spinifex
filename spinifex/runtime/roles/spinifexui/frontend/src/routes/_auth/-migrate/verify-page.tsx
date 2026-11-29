import { ArrowRight, ListChecks } from "lucide-react"

import { PanelSpinner } from "@/components/detail-panel"
import { ErrorBanner } from "@/components/error-banner"
import { type StateTone, StatusBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { type MigrationFlow, updateLocalFlow } from "@/lib/migration/flow"
import { useWorkloadChecks } from "@/lib/migration/queries"
import type { CheckStatus } from "@/lib/migration/types"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"

const TONES: Record<CheckStatus, StateTone> = {
  passed: "success",
  failed: "danger",
  pending: "progress",
}

function Checks({ flow }: { flow: MigrationFlow }) {
  const checks = useWorkloadChecks(flow.assessment?.AssessmentId)
  const navigate = useMigrateNavigate()
  const all = checks.data ?? []
  const passed = all.length > 0 && all.every((c) => c.Status === "passed")

  if (checks.isPending) {
    return <PanelSpinner />
  }

  return (
    <Card className="max-w-3xl">
      <CardHeader>
        <CardTitle variant="icon">
          <ListChecks className="size-3.5" />
          Workload checks
        </CardTitle>
        <CardDescription>
          These results are simulated. The real checks will read the instances,
          the load balancer targets, the volumes and the bucket on this cluster.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {checks.error && (
            <ErrorBanner error={checks.error} msg="Could not run the checks" />
          )}
          <ul className="flex flex-col divide-y">
            {all.map((check) => (
              <li
                className="flex items-center justify-between gap-3 py-2"
                data-check={check.Id}
                key={check.Id}
              >
                <span className="flex flex-col">
                  <span className="text-sm">{check.Label}</span>
                  <span className="text-xs text-muted-foreground">
                    {check.Detail}
                  </span>
                </span>
                <span className="flex shrink-0 items-center gap-1">
                  <StatusBadge tone="muted">simulated</StatusBadge>
                  <StatusBadge tone={TONES[check.Status]}>
                    {check.Status}
                  </StatusBadge>
                </span>
              </li>
            ))}
          </ul>
          <div>
            <Button
              disabled={!passed}
              onClick={() => {
                updateLocalFlow((f) => ({ ...f, verified: true }))
                navigate("/migrate/cutover")
              }}
            >
              Continue to cut over
              <ArrowRight data-icon="inline-end" />
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function Body({ flow }: { flow: MigrationFlow }) {
  if (!flow.local.applied || flow.copy?.Status !== "succeeded") {
    return (
      <NeedsStep
        action="Apply"
        description="The checks read the workload that the apply creates."
        title="Apply the project first"
        to="/migrate/apply"
      />
    )
  }

  return <Checks flow={flow} />
}

export function VerifyPage() {
  return (
    <MigratePage
      step="verify"
      subtitle="Check the workload on this cluster before you switch traffic."
      title="Verify"
    >
      {(flow) => <Body flow={flow} />}
    </MigratePage>
  )
}
