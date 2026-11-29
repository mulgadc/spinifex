import { ArrowRight, Download, HardDriveDownload } from "lucide-react"
import { useState } from "react"

import { ErrorBanner } from "@/components/error-banner"
import { TextField } from "@/components/form-fields"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import type { MigrationFlow } from "@/lib/migration/flow"
import {
  useAssessmentResults,
  useCancelCopyTask,
  useCreateCopyTask,
  useDownload,
} from "@/lib/migration/queries"
import { displayName } from "@/lib/migration/resource-map"
import type { Assessment, Connection, CopyTask } from "@/lib/migration/types"

import { CopyTaskView } from "./-components/copy-task-view"
import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"

const DEFAULT_SERVICE_ROLE =
  "arn:aws:iam::000000000001:role/SpinifexMigrationCopy"

function StartCopy({
  connection,
  assessment,
}: {
  connection: Connection
  assessment: Assessment
}) {
  const results = useAssessmentResults(assessment)
  const create = useCreateCopyTask()
  const [role, setRole] = useState(DEFAULT_SERVICE_ROLE)
  const resources = results.data?.resources ?? []
  const volumes = resources.filter((r) => r.Kind === "ebs_volume")
  const buckets = resources.filter((r) => r.Kind === "s3_bucket")

  return (
    <Card className="max-w-3xl">
      <CardHeader>
        <CardTitle variant="icon">
          <HardDriveDownload className="size-3.5" />
          Copy the data
        </CardTitle>
        <CardDescription>
          Spinifex takes a snapshot of each volume in AWS and copies it block by
          block, then copies the objects of each bucket. The AWS workload keeps
          running. A root volume becomes an AMI; a data volume stays a volume
          that the apply imports.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-4">
          {create.error && (
            <ErrorBanner error={create.error} msg="Could not start the copy" />
          )}
          <div className="grid gap-2 sm:grid-cols-2">
            <div className="flex flex-col gap-1">
              <span className="font-medium">{volumes.length} volumes</span>
              <span className="text-muted-foreground">
                {volumes.map((v) => displayName(v)).join(", ")}
              </span>
            </div>
            <div className="flex flex-col gap-1">
              <span className="font-medium">{buckets.length} buckets</span>
              <span className="text-muted-foreground">
                {buckets.map((b) => displayName(b)).join(", ")}
              </span>
            </div>
          </div>
          <TextField
            description="The Spinifex IAM role that the copy task uses to create volumes, images and the bucket in your account."
            id="service-role"
            label="Service role ARN"
            onChange={(event) => {
              setRole(event.target.value)
            }}
            value={role}
          />
          <div>
            <Button
              disabled={
                create.isPending || volumes.length + buckets.length === 0
              }
              onClick={() => {
                create.mutate({
                  ConnectionId: connection.ConnectionId,
                  AssessmentId: assessment.AssessmentId,
                  ServiceRoleArn: role.trim(),
                  Volumes: volumes.map((v) => v.AwsId),
                  Buckets: buckets.map((b) => b.AwsId),
                  Pass: "initial",
                })
              }}
            >
              Start copy
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function Running({ task }: { task: CopyTask }) {
  const cancel = useCancelCopyTask()
  const download = useDownload()
  const navigate = useMigrateNavigate()

  return (
    <div className="flex flex-col gap-4">
      {(cancel.error ?? download.error) && (
        <ErrorBanner error={cancel.error ?? download.error ?? undefined} />
      )}
      <CopyTaskView task={task} />
      <div className="flex flex-wrap gap-2">
        {task.Status === "running" && (
          <Button
            disabled={cancel.isPending}
            onClick={() => {
              cancel.mutate(task.CopyTaskId)
            }}
            variant="outline"
          >
            Cancel copy
          </Button>
        )}
        {task.ResultsS3Uri && (
          <>
            <Button
              onClick={() => {
                if (task.ResultsS3Uri) {
                  download.mutate(task.ResultsS3Uri)
                }
              }}
              variant="outline"
            >
              <Download data-icon="inline-start" />
              Download copy-results.auto.tfvars.json (sample)
            </Button>
            <Button
              onClick={() => {
                navigate("/migrate/apply")
              }}
            >
              Apply the project
              <ArrowRight data-icon="inline-end" />
            </Button>
          </>
        )}
      </div>
    </div>
  )
}

function Body({ flow }: { flow: MigrationFlow }) {
  const { connection, assessment, bundle, copy } = flow

  if (
    !connection ||
    assessment?.Status !== "succeeded" ||
    bundle?.Status !== "succeeded"
  ) {
    return (
      <NeedsStep
        action="Generate"
        description="The copy runs after the bundle is generated, so the copied IDs match its resources."
        title="Generate the bundle first"
        to="/migrate/generate"
      />
    )
  }

  if (copy && copy.Status !== "cancelled") {
    return <Running task={copy} />
  }

  return (
    <div className="flex flex-col gap-4">
      {copy && <CopyTaskView task={copy} />}
      <StartCopy assessment={assessment} connection={connection} />
    </div>
  )
}

export function CopyPage() {
  return (
    <MigratePage
      step="copy"
      subtitle="Copy the volumes and the bucket objects from AWS to this cluster."
      title="Copy data"
    >
      {(flow) => <Body flow={flow} />}
    </MigratePage>
  )
}
