import { CircleCheck, Globe, ListChecks } from "lucide-react"

import { StatusBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import {
  CUTOVER_ITEMS,
  type CutoverItem,
  type MigrationFlow,
  updateLocalFlow,
} from "@/lib/migration/flow"
import type { MigrationRun } from "@/lib/migration/types"

import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"

const ITEMS: Record<CutoverItem, { label: string; detail: string }> = {
  "final-sync": {
    label: "Final data sync",
    detail:
      "Stop writes on AWS, then copy the blocks and objects that changed since the first copy.",
  },
  "switch-dns": {
    label: "Switch DNS",
    detail:
      "Point the application's DNS record at the Spinifex load balancer. Keep a low TTL until the move is stable.",
  },
  "retire-aws": {
    label: "Retire AWS",
    detail:
      "When you no longer need a way back, delete the AWS workload and the connection stack. Spinifex deletes nothing in AWS.",
  },
}

function Workload({ run }: { run: MigrationRun }) {
  const count = (kind: string) =>
    run.Applied.filter((r) => r.Kind === kind).length

  return (
    <Card data-testid="workload-card">
      <CardHeader>
        <CardTitle variant="icon">
          <CircleCheck className="size-3.5 text-success" />
          spinny-shop is running on Spinifex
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

function mark(id: CutoverItem, value: boolean) {
  updateLocalFlow((f) => ({ ...f, cutover: { ...f.cutover, [id]: value } }))
}

function Checklist({ flow }: { flow: MigrationFlow }) {
  const done = (id: CutoverItem) => flow.local.cutover[id] === true

  const previousDone = (id: CutoverItem) =>
    CUTOVER_ITEMS.slice(0, CUTOVER_ITEMS.indexOf(id)).every((i) => done(i))

  return (
    <Card data-testid="cutover-card">
      <CardHeader>
        <CardTitle variant="icon">
          <ListChecks className="size-3.5" />
          Cutover
        </CardTitle>
        <CardDescription>
          The AWS workload stays live until you switch DNS. This checklist is a
          preview; the final sync is not designed yet.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <ol className="flex flex-col divide-y">
          {CUTOVER_ITEMS.map((id, index) => (
            <li
              className="flex flex-wrap items-start justify-between gap-3 py-3"
              data-item={id}
              key={id}
            >
              <span className="flex flex-col">
                <span className="text-sm font-medium">
                  {index + 1}. {ITEMS[id].label}
                </span>
                <span className="text-xs text-muted-foreground">
                  {ITEMS[id].detail}
                </span>
              </span>
              {done(id) ? (
                <span className="flex items-center gap-1">
                  <StatusBadge tone="success">done</StatusBadge>
                  <Button
                    onClick={() => {
                      mark(id, false)
                    }}
                    size="sm"
                    variant="ghost"
                  >
                    Undo
                  </Button>
                </span>
              ) : (
                <Button
                  disabled={!previousDone(id)}
                  onClick={() => {
                    mark(id, true)
                  }}
                  size="sm"
                  variant="outline"
                >
                  Mark done
                </Button>
              )}
            </li>
          ))}
        </ol>
      </CardContent>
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
      <Checklist flow={flow} />
    </div>
  )
}

export function ResultPage() {
  return (
    <MigratePage step="result">{(flow) => <Body flow={flow} />}</MigratePage>
  )
}
