import { CircleCheck, Globe, ListChecks } from "lucide-react"

import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import type { MigrationFlow } from "@/lib/migration/flow"
import type { MigrationRun } from "@/lib/migration/types"

import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"

function Workload({ run }: { run: MigrationRun }) {
  const count = (kind: string) =>
    run.Applied.filter((r) => r.Kind === kind).length

  return (
    <Card data-testid="workload-card">
      <CardHeader>
        <CardTitle variant="icon">
          <CircleCheck className="size-3.5 text-success" />
          Your workload is running on Spinifex
        </CardTitle>
        <CardDescription>
          {count("instance")} instances running, {count("load_balancer")} load
          balancer active, {count("ebs_volume")} data volume attached,{" "}
          {count("s3_bucket")} bucket copied.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <Globe aria-hidden className="size-4 text-muted-foreground" />
          <span className="text-muted-foreground">Endpoint</span>
          <a
            className="font-mono underline-offset-4 hover:underline"
            data-testid="endpoint"
            href={`http://${run.Endpoint ?? ""}/`}
            rel="noreferrer"
            target="_blank"
          >
            {run.Endpoint}
          </a>
        </div>
      </CardContent>
    </Card>
  )
}

function CutoverUnavailable() {
  return (
    <Card data-testid="cutover-card">
      <CardHeader>
        <CardTitle variant="icon">
          <ListChecks className="size-3.5" />
          Cutover is not available yet
        </CardTitle>
        <CardDescription>
          The final data sync and the DNS switch are not part of this release.
          The AWS workload stays live and unchanged. Spinifex deletes nothing in
          AWS.
        </CardDescription>
      </CardHeader>
    </Card>
  )
}

function Body({ flow }: { flow: MigrationFlow }) {
  if (flow.migration?.Status !== "succeeded") {
    return (
      <NeedsStep
        action="Migrate"
        description="Cut over once the workload runs on Spinifex."
        title="Migrate the workload first"
        to="/migrate/run"
      />
    )
  }

  return (
    <div className="flex max-w-4xl flex-col gap-4">
      <Workload run={flow.migration} />
      <CutoverUnavailable />
    </div>
  )
}

export function ResultPage() {
  return (
    <MigratePage step="result">{(flow) => <Body flow={flow} />}</MigratePage>
  )
}
