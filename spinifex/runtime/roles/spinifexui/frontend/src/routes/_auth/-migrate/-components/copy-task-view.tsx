import { FolderOpen, HardDrive } from "lucide-react"
import type { ReactNode } from "react"

import { StateBadge, StatusBadge } from "@/components/state-badge"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Progress } from "@/components/ui/progress"
import type { BucketCopy, CopyTask, VolumeCopy } from "@/lib/migration/types"

const MIB = 1024 * 1024

function Stat({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-col">
      <span className="text-muted-foreground">{label}</span>
      <span className="font-medium tabular-nums">{children}</span>
    </div>
  )
}

function percent(done: number, total: number): number {
  return total === 0 ? 100 : Math.round((done / total) * 100)
}

function VolumeRow({ volume }: { volume: VolumeCopy }) {
  return (
    <Card data-volume={volume.SourceVolumeId} size="sm">
      <CardHeader>
        <CardTitle>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="flex items-center gap-2">
              <HardDrive
                aria-hidden
                className="size-3.5 text-muted-foreground"
              />
              {volume.Name}
              <span className="font-normal text-muted-foreground">
                {volume.SizeGiB} GiB at {volume.Device} on {volume.InstanceName}
              </span>
            </span>
            <span className="flex items-center gap-2">
              <StatusBadge tone="neutral">
                {volume.Root ? "root" : "data"}
              </StatusBadge>
              <StateBadge state={volume.Status} />
            </span>
          </div>
        </CardTitle>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          <Progress value={percent(volume.BlocksChecked, volume.BlocksTotal)} />
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-5">
            <Stat label="Blocks checked">
              {volume.BlocksChecked.toLocaleString()} of{" "}
              {volume.BlocksTotal.toLocaleString()}
            </Stat>
            <Stat label="Zero blocks">
              {volume.BlocksZero.toLocaleString()}
            </Stat>
            <Stat label="Mismatched">{volume.BlocksMismatched}</Stat>
            <Stat label="Rate">
              {volume.Status === "running"
                ? `${volume.MiBps.toFixed(1)} MiB/s`
                : "—"}
            </Stat>
            <Stat label="Result">
              {volume.Root
                ? (volume.ImageId ?? "AMI after the copy")
                : (volume.TargetVolumeId ?? "—")}
            </Stat>
          </div>
          {volume.Root && volume.ImageName && (
            <span className="text-muted-foreground">
              Registered as {volume.ImageName}; the instance launches from it.
            </span>
          )}
        </div>
      </CardContent>
    </Card>
  )
}

function BucketRow({ bucket }: { bucket: BucketCopy }) {
  return (
    <Card data-bucket={bucket.SourceBucket} size="sm">
      <CardHeader>
        <CardTitle>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="flex items-center gap-2">
              <FolderOpen
                aria-hidden
                className="size-3.5 text-muted-foreground"
              />
              {bucket.SourceBucket}
              <span className="font-normal text-muted-foreground">
                to {bucket.TargetBucket} on this cluster
              </span>
            </span>
            <StateBadge state={bucket.Status} />
          </div>
        </CardTitle>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          <Progress
            value={percent(bucket.ObjectsCopied, bucket.ObjectsTotal)}
          />
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <Stat label="Objects">
              {bucket.ObjectsCopied} of {bucket.ObjectsTotal}
            </Stat>
            <Stat label="Copied">
              {(bucket.BytesCopied / MIB).toFixed(1)} MiB
            </Stat>
            <Stat label="Conflicts">{bucket.Conflicts}</Stat>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}

export function CopyTaskView({ task }: { task: CopyTask }) {
  return (
    <div className="flex flex-col gap-3" data-testid="copy-task">
      <div className="flex flex-col gap-1">
        <span className="flex items-center justify-between gap-2 text-sm">
          <span>
            {task.StatusMessage} ({task.Progress}%)
          </span>
          <StateBadge state={task.Status} />
        </span>
        <Progress value={task.Progress} />
      </div>
      <div className="grid gap-3 xl:grid-cols-2">
        {task.Volumes.map((volume) => (
          <VolumeRow key={volume.SourceVolumeId} volume={volume} />
        ))}
        {task.Buckets.map((bucket) => (
          <BucketRow bucket={bucket} key={bucket.SourceBucket} />
        ))}
      </div>
    </div>
  )
}
