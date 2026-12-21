import {
  ArrowRight,
  CircleCheck,
  Download,
  FolderOpen,
  HardDrive,
  Layers,
  LoaderCircle,
  Rocket,
} from "lucide-react"
import { useState, type ReactNode } from "react"

import { ErrorBanner } from "@/components/error-banner"
import { FieldLabel } from "@/components/form-fields"
import { StatusBadge } from "@/components/state-badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Field, FieldDescription, FieldError } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { Progress } from "@/components/ui/progress"
import type { MigrationFlow } from "@/lib/migration/flow"
import {
  useAssessmentResults,
  useDownload,
  useMigrationResults,
  useRetryMigration,
  useStartMigration,
} from "@/lib/migration/queries"
import type {
  Assessment,
  BucketCopy,
  MigrationPhase,
  MigrationResults,
  MigrationRun,
  PlannedResource,
  VolumeCopy,
} from "@/lib/migration/types"
import { cn } from "@/lib/utils"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"
import { DataRoleUpdate, needsDataRole } from "./connect-page"

const MIB = 1024 * 1024

const PHASES: { id: Exclude<MigrationPhase, "complete">; label: string }[] = [
  { id: "copy", label: "Copy data" },
  { id: "plan", label: "Plan" },
  { id: "apply", label: "Create resources" },
]

// An empty total reads as done only when the copy has succeeded.
function percent(done: number, total: number, status: string): number {
  if (total === 0) {
    return status === "succeeded" ? 100 : 0
  }

  return Math.round((done / total) * 100)
}

function Done({ children }: { children: ReactNode }) {
  return (
    <span className="flex items-center gap-2 text-success-foreground">
      <CircleCheck aria-hidden className="size-4" />
      {children}
    </span>
  )
}

function Phases({ run }: { run: MigrationRun }) {
  const at = PHASES.findIndex((p) => p.id === run.Phase)
  const current = at === -1 ? PHASES.length : at

  return (
    <ol className="flex flex-wrap items-center gap-x-5 gap-y-2 text-sm">
      {PHASES.map((phase, index) => (
        <li
          className={cn(
            "flex items-center gap-2",
            index > current && "text-muted-foreground",
          )}
          data-phase={phase.id}
          key={phase.id}
        >
          {index < current && (
            <CircleCheck aria-hidden className="size-4 text-success" />
          )}
          {index === current && (
            <LoaderCircle aria-hidden className="size-4 animate-spin" />
          )}
          {index > current && (
            <span className="size-4 rounded-full border" aria-hidden />
          )}
          {phase.label}
        </li>
      ))}
    </ol>
  )
}

function VolumeRow({
  volume,
  attached,
}: {
  volume: VolumeCopy
  attached: boolean
}) {
  const copied = volume.Status === "succeeded"

  const gib = Math.round(
    (volume.SizeGiB * volume.BlocksChecked) / Math.max(1, volume.BlocksTotal),
  )

  let result: ReactNode = (
    <span className="text-muted-foreground">
      {volume.Status === "running"
        ? `Copying at ${volume.MiBps.toFixed(0)} MiB/s`
        : "Waiting to start"}
    </span>
  )

  if (copied && volume.Root) {
    result = <Done>Image {volume.ImageName ?? volume.ImageId} registered</Done>
  } else if (copied && attached) {
    result = (
      <Done>
        Attached to {volume.InstanceName} ({volume.Device})
      </Done>
    )
  } else if (copied) {
    result = (
      <span className="text-muted-foreground">
        Copied. Attaches to {volume.InstanceName} ({volume.Device}) when it
        exists.
      </span>
    )
  }

  return (
    <li className="flex flex-col gap-2" data-volume={volume.SourceVolumeId}>
      <div className="flex flex-wrap justify-between gap-2">
        <span className="font-medium">
          {volume.Name}
          <span className="font-normal text-muted-foreground">
            {" "}
            · {volume.SizeGiB} GiB · {volume.Root ? "root" : "data"}
          </span>
        </span>
        <span className="text-muted-foreground tabular-nums">
          {gib} / {volume.SizeGiB} GiB
        </span>
      </div>
      <Progress
        aria-label={`${volume.Name} copy`}
        value={percent(volume.BlocksChecked, volume.BlocksTotal, volume.Status)}
      />
      {result}
    </li>
  )
}

function BucketRow({ bucket }: { bucket: BucketCopy }) {
  return (
    <li className="flex flex-col gap-2" data-bucket={bucket.SourceBucket}>
      <div className="flex flex-wrap justify-between gap-2">
        <span className="font-medium">
          {bucket.SourceBucket}
          <span className="font-normal text-muted-foreground">
            {" "}
            · {(bucket.BytesCopied / MIB).toFixed(1)} MiB
          </span>
        </span>
        <span className="text-muted-foreground tabular-nums">
          {bucket.ObjectsCopied} / {bucket.ObjectsTotal} objects
        </span>
      </div>
      <Progress
        aria-label={`${bucket.SourceBucket} copy`}
        value={percent(
          bucket.ObjectsCopied,
          bucket.ObjectsTotal,
          bucket.Status,
        )}
      />
      {bucket.Status === "succeeded" ? (
        <Done>Copied to {bucket.TargetBucket}</Done>
      ) : (
        <span className="text-muted-foreground">
          {bucket.Status === "running" ? "Copying" : "Waiting to start"}
        </span>
      )}
    </li>
  )
}

function DataCards({
  run,
  results,
}: {
  run: MigrationRun
  results: MigrationResults | undefined
}) {
  const applied = new Set(results?.Applied.map((r) => r.Address))
  const volumes = results?.Volumes ?? []
  const buckets = results?.Buckets ?? []

  return (
    <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
      <Card data-testid="ebs-card">
        <CardHeader>
          <CardTitle variant="icon">
            <HardDrive className="size-3.5" />
            EBS volumes
          </CardTitle>
          <CardDescription>
            {run.Copy.VolumeCount ?? volumes.length} volumes. Root volumes
            become images.
          </CardDescription>
        </CardHeader>
        <CardContent>
          <ul className="flex flex-col gap-4 text-sm">
            {volumes.map((volume) => (
              <VolumeRow
                attached={applied.has(volume.TargetAddress)}
                key={volume.SourceVolumeId}
                volume={volume}
              />
            ))}
          </ul>
        </CardContent>
      </Card>
      <Card data-testid="s3-card">
        <CardHeader>
          <CardTitle variant="icon">
            <FolderOpen className="size-3.5" />
            S3 buckets
          </CardTitle>
          <CardDescription>
            {run.Copy.BucketCount ?? buckets.length} bucket, one pass
          </CardDescription>
        </CardHeader>
        <CardContent>
          <ul className="flex flex-col gap-4 text-sm">
            {buckets.map((bucket) => (
              <BucketRow bucket={bucket} key={bucket.SourceBucket} />
            ))}
          </ul>
        </CardContent>
      </Card>
    </div>
  )
}

function stateTone(resource: PlannedResource) {
  return resource.State === "running" ||
    resource.State === "active" ||
    resource.State === "available" ||
    resource.State === "attached"
    ? "success"
    : "neutral"
}

function Resources({
  run,
  results,
}: {
  run: MigrationRun
  results: MigrationResults | undefined
}) {
  if (!run.Plan) {
    return null
  }

  const applied = results?.Applied ?? []

  const { Add, Import, Change, Destroy } = run.Plan

  return (
    <Card data-testid="apply-card">
      <CardHeader>
        <CardTitle variant="icon">
          <Layers className="size-3.5" />
          Resources on Spinifex
        </CardTitle>
        <CardDescription data-testid="plan-summary">
          Plan: {Add} to add, {Import} to import, {Change} to change, {Destroy}{" "}
          to destroy.
        </CardDescription>
      </CardHeader>
      <CardContent>
        {run.AppliedCount === 0 ? (
          <span className="text-sm text-muted-foreground">
            Waiting for the first resource.
          </span>
        ) : (
          <ul className="grid grid-cols-1 gap-x-6 gap-y-1 text-sm md:grid-cols-2">
            {applied.map((resource) => (
              <li
                className="flex items-center justify-between gap-3 border-b py-1"
                data-applied={resource.Address}
                key={resource.Address}
              >
                <span className="flex min-w-0 flex-col">
                  <span className="truncate">{resource.Name}</span>
                  <span className="truncate font-mono text-xs text-muted-foreground">
                    {resource.Address}
                  </span>
                </span>
                <StatusBadge tone={stateTone(resource)}>
                  {resource.State}
                </StatusBadge>
              </li>
            ))}
          </ul>
        )}
      </CardContent>
    </Card>
  )
}

function Downloads({ run }: { run: MigrationRun }) {
  const download = useDownload()
  const { BundleS3Uri, DifferencesS3Uri } = run.Bundle

  if (run.Bundle.Status !== "succeeded") {
    return null
  }

  return (
    <div className="flex flex-col gap-2">
      {download.error && (
        <ErrorBanner error={download.error} msg="Could not download the file" />
      )}
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
        <span>Generated Terraform:</span>
        <button
          className="inline-flex items-center gap-1 underline-offset-4 hover:underline"
          onClick={() => {
            if (BundleS3Uri) {
              download.mutate(BundleS3Uri)
            }
          }}
          type="button"
        >
          <Download aria-hidden className="size-3" />
          Download the project
        </button>
        <button
          className="inline-flex items-center gap-1 underline-offset-4 hover:underline"
          onClick={() => {
            if (DifferencesS3Uri) {
              download.mutate(DifferencesS3Uri)
            }
          }}
          type="button"
        >
          <Download aria-hidden className="size-3" />
          DIFFERENCES.md
        </button>
      </div>
    </div>
  )
}

// The migration creates its resources through this IAM role.
function RoleArnField({
  value,
  missing,
  onChange,
}: {
  value: string
  missing: boolean
  onChange: (value: string) => void
}) {
  return (
    <Field data-invalid={missing || undefined}>
      <FieldLabel id="service-role-arn" label="Service role ARN" />
      <Input
        aria-invalid={missing || undefined}
        id="service-role-arn"
        onChange={(e) => {
          onChange(e.target.value)
        }}
        placeholder="arn:aws:iam::123456789012:role/migration"
        required
        value={value}
      />
      <FieldDescription>
        The IAM role that the migration uses to create resources.
      </FieldDescription>
      {missing && <FieldError>Enter the service role ARN.</FieldError>}
    </Field>
  )
}

// A run that failed after its copy keeps its data and retries from the plan.
function Failed({ run }: { run: MigrationRun }) {
  const start = useStartMigration()
  const retry = useRetryMigration()
  const copied = run.Phase === "plan" || run.Phase === "apply"
  const action = copied ? retry : start
  const [roleArn, setRoleArn] = useState("")
  const [missing, setMissing] = useState(false)

  return (
    <div className="flex flex-col gap-2" data-testid="migration-failed">
      <ErrorBanner
        error={new Error(run.StatusMessage)}
        msg="The migration stopped"
      />
      {action.error && (
        <ErrorBanner error={action.error} msg="Could not start the migration" />
      )}
      {!copied && (
        <RoleArnField missing={missing} onChange={setRoleArn} value={roleArn} />
      )}
      <div>
        <Button
          disabled={action.isPending}
          onClick={() => {
            if (copied) {
              retry.mutate(run.MigrationId)
            } else if (roleArn.trim() === "") {
              setMissing(true)
            } else {
              setMissing(false)
              start.mutate({
                assessmentId: run.AssessmentId,
                serviceRoleArn: roleArn,
              })
            }
          }}
          variant="outline"
        >
          Try again
        </Button>
      </div>
    </div>
  )
}

// Moves between the pages of the results when they have more than one.
function ResultsPager({
  page,
  pages,
  onPage,
}: {
  page: number
  pages: number
  onPage: (page: number) => void
}) {
  if (pages <= 1) {
    return null
  }

  return (
    <div
      className="flex items-center gap-3 text-sm"
      data-testid="results-pager"
    >
      <Button
        disabled={page === 0}
        onClick={() => {
          onPage(page - 1)
        }}
        size="sm"
        variant="outline"
      >
        Previous
      </Button>
      <span className="text-muted-foreground tabular-nums">
        Page {page + 1} of {pages}
      </span>
      <Button
        disabled={page + 1 >= pages}
        onClick={() => {
          onPage(page + 1)
        }}
        size="sm"
        variant="outline"
      >
        Next
      </Button>
    </div>
  )
}

function Running({ run }: { run: MigrationRun }) {
  const navigate = useMigrateNavigate()
  const complete = run.Status === "succeeded"
  const [page, setPage] = useState(0)
  const results = useMigrationResults(run, page)

  // A refused page read falls back to page 0 of the new snapshot.
  if (results.data && results.data.page !== page) {
    setPage(results.data.page)
  }

  return (
    <div className="flex flex-col gap-4" data-testid="migration-run">
      <Card size="sm">
        <CardContent>
          <div className="flex flex-col gap-3">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <Phases run={run} />
              <span className="text-sm tabular-nums" data-testid="run-status">
                {run.StatusMessage} ({run.Progress}%)
              </span>
            </div>
            <Progress value={run.Progress} />
          </div>
        </CardContent>
      </Card>
      {run.Status === "failed" && <Failed run={run} />}
      {results.error && (
        <ErrorBanner error={results.error} msg="Could not read the results" />
      )}
      <ResultsPager onPage={setPage} page={page} pages={run.ResultsPages} />
      <DataCards results={results.data?.results} run={run} />
      <Resources results={results.data?.results} run={run} />
      <p className="text-xs text-muted-foreground">
        Matched by Terraform resource address, so each volume lands on the right
        instance.
      </p>
      <Downloads run={run} />
      {complete && (
        <div>
          <Button
            data-testid="to-result"
            onClick={() => {
              navigate("/migrate/result")
            }}
          >
            See the workload on Spinifex
            <ArrowRight data-icon="inline-end" />
          </Button>
        </div>
      )}
    </div>
  )
}

function StartCard({ assessment }: { assessment: Assessment }) {
  const results = useAssessmentResults(assessment)
  const start = useStartMigration()
  const [roleArn, setRoleArn] = useState("")
  const [missing, setMissing] = useState(false)
  const resources = results.data?.resources ?? []

  const count = (kind: string) =>
    resources.filter((r) => r.Kind === kind).length

  return (
    <Card className="max-w-2xl">
      <CardHeader>
        <CardTitle variant="icon">
          <Rocket className="size-3.5" />
          Migrate to Spinifex
        </CardTitle>
        <CardDescription>
          Spinifex copies {count("ebs_volume")} volumes and {count("s3_bucket")}{" "}
          bucket, then creates the workload on this cluster. The AWS workload
          keeps running.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {start.error && (
            <ErrorBanner
              error={start.error}
              msg="Could not start the migration"
            />
          )}
          <RoleArnField
            missing={missing}
            onChange={setRoleArn}
            value={roleArn}
          />
          <div>
            <Button
              data-testid="start-migration"
              disabled={start.isPending}
              onClick={() => {
                if (roleArn.trim() === "") {
                  setMissing(true)

                  return
                }

                setMissing(false)
                start.mutate({
                  assessmentId: assessment.AssessmentId,
                  serviceRoleArn: roleArn,
                })
              }}
            >
              Migrate
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

function Body({ flow }: { flow: MigrationFlow }) {
  const { assessment, migration } = flow

  if (assessment?.Status !== "succeeded") {
    return (
      <NeedsStep
        action="Discover"
        description="Spinifex migrates what the discovery found and checked."
        title="Discover the environment first"
        to="/migrate/discover"
      />
    )
  }

  if (migration) {
    return <Running run={migration} />
  }

  if (flow.connection && needsDataRole(flow.connection)) {
    return (
      <div className="max-w-2xl">
        <DataRoleUpdate connection={flow.connection} />
      </div>
    )
  }

  return <StartCard assessment={assessment} />
}

export function RunPage() {
  return (
    <MigratePage step="migrate">{(flow) => <Body flow={flow} />}</MigratePage>
  )
}
