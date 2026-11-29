import { ArrowRight, Hammer } from "lucide-react"

import { StatusBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { type MigrationFlow, updateLocalFlow } from "@/lib/migration/flow"
import type { CopyTask } from "@/lib/migration/types"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"
import { PreviewText } from "./-components/preview-text"

const COMMANDS = `# In the bundle directory, with your Spinifex credentials:
# Put the copy-results.auto.tfvars.json of your copy task here.
tofu init
tofu plan
tofu apply`

function plural(count: number, word: string): string {
  return `${count} ${word}${count === 1 ? "" : "s"}`
}

function importSummary(task: CopyTask): string {
  const images = task.Volumes.filter((v) => v.Root).length
  const volumes = task.Volumes.length - images

  return `The plan imports ${plural(volumes, "copied volume")} and ${plural(task.Buckets.length, "bucket")}, launches ${plural(images, "instance")} from the copied AMIs, and creates the network, security groups and load balancer. It changes and destroys nothing.`
}

function Body({ flow }: { flow: MigrationFlow }) {
  const navigate = useMigrateNavigate()
  const { copy, local } = flow

  if (copy?.Status !== "succeeded") {
    return (
      <NeedsStep
        action="Copy data"
        description="The apply needs the IDs that the copy writes to copy-results.auto.tfvars.json."
        title="Finish the copy first"
        to="/migrate/copy"
      />
    )
  }

  return (
    <Card className="max-w-3xl">
      <CardHeader>
        <CardTitle>
          <div className="flex items-center justify-between gap-2">
            <span className="flex items-center gap-2">
              <Hammer aria-hidden className="size-3.5" />
              Apply the project on this cluster
            </span>
            {local.applied && <StatusBadge tone="success">applied</StatusBadge>}
          </div>
        </CardTitle>
        <CardDescription>
          You run the apply with your own tools. Spinifex does not apply the
          project for you.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-4">
          <PreviewText text={COMMANDS} title="Commands" />
          <p className="text-sm">{importSummary(copy)}</p>
          <div className="flex flex-wrap gap-2">
            {local.applied ? (
              <>
                <Button
                  onClick={() => {
                    updateLocalFlow((f) => ({
                      ...f,
                      applied: false,
                      verified: false,
                    }))
                  }}
                  variant="outline"
                >
                  Mark as not applied
                </Button>
                <Button
                  onClick={() => {
                    navigate("/migrate/verify")
                  }}
                >
                  Verify the workload
                  <ArrowRight data-icon="inline-end" />
                </Button>
              </>
            ) : (
              <Button
                onClick={() => {
                  updateLocalFlow((f) => ({ ...f, applied: true }))
                }}
              >
                I applied the project
              </Button>
            )}
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

export function ApplyPage() {
  return (
    <MigratePage
      step="apply"
      subtitle="Create the workload on this cluster with one apply."
      title="Apply"
    >
      {(flow) => <Body flow={flow} />}
    </MigratePage>
  )
}
