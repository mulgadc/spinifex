import { TriangleAlert } from "lucide-react"
import type { ReactNode } from "react"

import { ErrorBanner } from "@/components/error-banner"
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
import {
  useAssessmentResults,
  useCreateCopyTask,
} from "@/lib/migration/queries"

import { CopyTaskView } from "./-components/copy-task-view"
import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"
import { PreviewText } from "./-components/preview-text"

const ITEMS: Record<
  CutoverItem,
  { label: string; detail: string; simulated?: boolean; example?: string }
> = {
  "stop-writes": {
    label: "Stop writes on AWS",
    detail:
      "Put the application in maintenance mode, or stop the instances that write to the volumes and the bucket.",
  },
  "final-sync": {
    label: "Run the final data sync",
    detail:
      "Copy the blocks and objects that changed since the first copy. The design of this pass is not final.",
  },
  "check-again": {
    label: "Check the workload again",
    detail: "Run the verify checks on the synced data.",
    simulated: true,
  },
  "switch-dns": {
    label: "Switch DNS to the Spinifex load balancer",
    detail:
      "Point the DNS record of the application at the load balancer on this cluster. Keep a low TTL until the move is stable.",
    simulated: true,
    example: `aws route53 change-resource-record-sets --hosted-zone-id <zone-id> \\
  --change-batch file://switch-to-spinifex.json`,
  },
  "retire-aws": {
    label: "Later: delete the AWS resources",
    detail:
      "When you no longer need a way back, delete the workload in AWS, the migration snapshots that Spinifex tagged, and the connection stack. Spinifex deletes nothing in AWS.",
    simulated: true,
  },
}

function Item({
  id,
  done,
  canMark,
  children,
}: {
  id: CutoverItem
  done: boolean
  canMark: boolean
  children?: ReactNode
}) {
  const item = ITEMS[id]

  const mark = (value: boolean) => {
    updateLocalFlow((f) => ({ ...f, cutover: { ...f.cutover, [id]: value } }))
  }

  return (
    <li className="flex flex-col gap-2 py-3" data-item={id}>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <span className="flex flex-col">
          <span className="text-sm font-medium">
            {CUTOVER_ITEMS.indexOf(id) + 1}. {item.label}
          </span>
          <span className="text-xs text-muted-foreground">{item.detail}</span>
        </span>
        <span className="flex shrink-0 items-center gap-1">
          {item.simulated && <StatusBadge tone="muted">simulated</StatusBadge>}
          {done ? (
            <>
              <StatusBadge tone="success">done</StatusBadge>
              <Button
                onClick={() => {
                  mark(false)
                }}
                size="sm"
                variant="ghost"
              >
                Undo
              </Button>
            </>
          ) : (
            <Button
              disabled={!canMark}
              onClick={() => {
                mark(true)
              }}
              size="sm"
              variant="outline"
            >
              Mark done
            </Button>
          )}
        </span>
      </div>
      {item.example && <PreviewText text={item.example} title="Example" />}
      {children}
    </li>
  )
}

function FinalSync({ flow }: { flow: MigrationFlow }) {
  const results = useAssessmentResults(flow.assessment)
  const create = useCreateCopyTask()
  const { connection, assessment, copy, finalCopy } = flow
  const resources = results.data?.resources ?? []

  if (finalCopy) {
    return <CopyTaskView task={finalCopy} />
  }

  return (
    <div className="flex flex-col gap-2">
      {create.error && (
        <ErrorBanner
          error={create.error}
          msg="Could not start the final sync"
        />
      )}
      <div>
        <Button
          disabled={!connection || !assessment || !copy || create.isPending}
          onClick={() => {
            if (connection && assessment && copy) {
              create.mutate({
                ConnectionId: connection.ConnectionId,
                AssessmentId: assessment.AssessmentId,
                ServiceRoleArn: copy.ServiceRoleArn,
                Volumes: resources
                  .filter((r) => r.Kind === "ebs_volume")
                  .map((r) => r.AwsId),
                Buckets: resources
                  .filter((r) => r.Kind === "s3_bucket")
                  .map((r) => r.AwsId),
                Pass: "final",
              })
            }
          }}
          size="sm"
        >
          Start final sync
        </Button>
      </div>
    </div>
  )
}

function Body({ flow }: { flow: MigrationFlow }) {
  const { local } = flow

  if (!local.verified) {
    return (
      <NeedsStep
        action="Verify"
        description="Switch traffic only after the workload on this cluster passes its checks."
        title="Verify the workload first"
        to="/migrate/verify"
      />
    )
  }

  const done = (id: CutoverItem) => local.cutover[id] === true

  const previousDone = (id: CutoverItem) =>
    CUTOVER_ITEMS.slice(0, CUTOVER_ITEMS.indexOf(id)).every((i) => done(i))

  return (
    <div className="flex flex-col gap-4">
      <div
        className="flex max-w-3xl items-start gap-2 rounded-md border border-danger-border bg-danger-subtle px-4 py-3 text-sm text-danger-foreground"
        role="note"
      >
        <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        <span>
          This checklist is a preview of the flow, not a tested procedure. The
          final sync, and the order of the apply and the sync, are not designed
          yet. A mock result is no basis to delete anything in AWS.
        </span>
      </div>
      <Card className="max-w-3xl">
        <CardHeader>
          <CardTitle>Cut-over checklist</CardTitle>
          <CardDescription>
            Do the steps in order. The AWS workload stays available until you
            switch DNS.
          </CardDescription>
        </CardHeader>
        <CardContent>
          <ol className="flex flex-col divide-y">
            {CUTOVER_ITEMS.map((id) => (
              <Item
                canMark={
                  previousDone(id) &&
                  (id !== "final-sync" ||
                    flow.finalCopy?.Status === "succeeded")
                }
                done={done(id)}
                id={id}
                key={id}
              >
                {id === "final-sync" && previousDone(id) && (
                  <FinalSync flow={flow} />
                )}
              </Item>
            ))}
          </ol>
        </CardContent>
      </Card>
    </div>
  )
}

export function CutoverPage() {
  return (
    <MigratePage
      step="cutover"
      subtitle="Move traffic to this cluster, then retire the AWS workload."
      title="Cut over"
    >
      {(flow) => <Body flow={flow} />}
    </MigratePage>
  )
}
