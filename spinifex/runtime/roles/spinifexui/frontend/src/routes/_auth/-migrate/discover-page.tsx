import { ArrowRight, CircleCheck, Network, Search } from "lucide-react"
import { useState } from "react"

import { ErrorBanner } from "@/components/error-banner"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { isVerdictReady } from "@/lib/migration/mock-client"
import {
  useAssessmentResults,
  useStartAssessment,
} from "@/lib/migration/queries"
import { buildResourceMap, mapOrder } from "@/lib/migration/resource-map"
import type { Assessment, Connection } from "@/lib/migration/types"

import { useMigrateNavigate } from "./-components/links"
import { MigratePage } from "./-components/migrate-page"
import { NeedsStep } from "./-components/needs-step"
import { ResourceDetail } from "./-components/resource-detail"
import { ResourceMap } from "./-components/resource-map"
import { useReveal } from "./-components/use-reveal"

const COUNTERS = [
  ["vpc", "VPCs"],
  ["subnet", "Subnets"],
  ["instance", "Instances"],
  ["ebs_volume", "Volumes"],
  ["load_balancer", "Load balancers"],
  ["s3_bucket", "Buckets"],
  ["iam_role", "IAM roles"],
] as const

const DRAW_MS = 3000

function StartCard({
  connection,
  failed,
}: {
  connection: Connection
  failed?: string
}) {
  const start = useStartAssessment()
  const [selector, setSelector] = useState("")

  return (
    <Card className="max-w-2xl">
      <CardHeader>
        <CardTitle variant="icon">
          <Search className="size-3.5" />
          Enumerate environment
        </CardTitle>
        <CardDescription>
          Read every resource in {connection.Region} and map how it fits
          together.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <div className="flex flex-col gap-3">
          {start.error && (
            <ErrorBanner error={start.error} msg="Could not start the scan" />
          )}
          {failed !== undefined && (
            <ErrorBanner error={new Error(failed)} msg="The last scan failed" />
          )}
          <label className="flex max-w-sm flex-col gap-1 text-xs">
            <span className="text-muted-foreground">
              Workload tag (optional, Key=Value). Empty reads every VPC that is
              not a default VPC.
            </span>
            <Input
              data-testid="selector"
              onChange={(e) => {
                setSelector(e.target.value)
              }}
              placeholder="Project=spinny-outfitters"
              value={selector}
              variant="code"
            />
          </label>
          <div>
            <Button
              data-testid="enumerate"
              disabled={start.isPending}
              onClick={() => {
                start.mutate({
                  ConnectionId: connection.ConnectionId,
                  Regions: connection.Region ? [connection.Region] : [],
                  Selector:
                    selector.trim() === "" ? undefined : selector.trim(),
                })
              }}
            >
              Enumerate environment
            </Button>
          </div>
          <button
            aria-disabled
            className="w-fit cursor-default text-xs text-muted-foreground"
            title="Shown only. The preview does not upload a bundle."
            type="button"
          >
            Already have Terraform? Upload an IaC bundle
          </button>
        </div>
      </CardContent>
    </Card>
  )
}

function Scanning({ assessment }: { assessment: Assessment }) {
  return (
    <Card data-testid="scan-card">
      <CardHeader>
        <CardTitle>Scanning your AWS environment</CardTitle>
        <CardDescription>{assessment.Regions.join(", ")}</CardDescription>
      </CardHeader>
      <CardContent>
        <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-7">
          {COUNTERS.map(([kind, label]) => (
            <div
              className="flex flex-col gap-1 rounded-md border p-3"
              data-counter={kind}
              key={kind}
            >
              <span className="text-xs text-muted-foreground">{label}</span>
              <span className="text-2xl font-medium tabular-nums">
                {assessment.DiscoveredCounts[kind] ?? 0}
              </span>
            </div>
          ))}
        </div>
      </CardContent>
    </Card>
  )
}

function Verdict({ assessment }: { assessment: Assessment }) {
  const counts = assessment.ResourceCounts

  const total = counts
    ? counts.supported +
      counts["supported-with-differences"] +
      counts["not-supported"]
    : 0

  const creatable = total - (counts?.["not-supported"] ?? 0)
  const ready = isVerdictReady(assessment.Verdict)

  return (
    <div
      className={
        ready
          ? "flex items-center gap-2 rounded-md bg-success-subtle px-4 py-2 text-sm font-medium text-success-foreground"
          : "flex items-center gap-2 rounded-md bg-danger-subtle px-4 py-2 text-sm font-medium text-danger-foreground"
      }
      data-testid="verdict"
    >
      <CircleCheck aria-hidden className="size-4" />
      {creatable} of {total} resources can be created.
      {ready ? " Ready to migrate." : " Resolve the blockers first."}
    </div>
  )
}

function MapStep({ assessment }: { assessment: Assessment }) {
  const results = useAssessmentResults(assessment)
  const navigate = useMigrateNavigate()
  const [picked, setPicked] = useState<string | null>()
  const complete = assessment.Stage === "complete"

  const resources = results.data?.resources ?? []
  const links = results.data?.links ?? []
  const model = buildResourceMap(resources, links)
  const order = mapOrder(model)
  const drawn = useReveal(order.length, order.length > 0, DRAW_MS, complete)

  const checked = Math.min(
    drawn,
    Math.round(
      (order.length * assessment.ResourcesChecked) /
        Math.max(1, resources.length),
    ),
  )

  const position = new Map(order.map((id, index) => [id, index]))
  const at = (id: string) => position.get(id) ?? 0
  const allChecked = complete && checked >= order.length

  // Once every badge is in place, the detail panel opens on the first
  // resource that differs, unless the customer has picked one.
  const firstDiffering = order.find(
    (id) =>
      resources.find((r) => r.AwsId === id)?.Status ===
      "supported-with-differences",
  )

  const opened = allChecked ? firstDiffering : undefined
  const selected = picked === undefined ? opened : picked

  const resource = resources.find((r) => r.AwsId === selected)

  if (results.error) {
    return (
      <ErrorBanner error={results.error} msg="Could not read the results" />
    )
  }

  return (
    <div className="flex flex-col gap-3">
      {allChecked && <Verdict assessment={assessment} />}
      <div className="flex flex-col gap-3 xl:flex-row xl:items-start">
        <Card className="min-w-0 flex-1">
          <CardHeader>
            <CardTitle variant="icon">
              <Network className="size-3.5" />
              {allChecked ? "Compatibility" : "Resource map"}
            </CardTitle>
            <CardDescription>
              {resources.length} resources in {assessment.Regions.join(", ")}
              {allChecked && assessment.ResourceCounts
                ? `: ${assessment.ResourceCounts.supported} supported, ${assessment.ResourceCounts["supported-with-differences"]} supported with differences`
                : `. ${assessment.StatusMessage}.`}
            </CardDescription>
          </CardHeader>
          <CardContent>
            <ResourceMap
              isChecked={(id) => at(id) < checked}
              isShown={(id) => at(id) < drawn}
              links={links}
              model={model}
              onSelect={(id) => {
                setPicked((current) => (current === id ? null : id))
              }}
              selected={selected ?? undefined}
            />
          </CardContent>
        </Card>
        {resource && (
          <div className="w-full shrink-0 xl:sticky xl:top-4 xl:w-96">
            <ResourceDetail
              checked={at(resource.AwsId) < checked}
              links={links}
              onClose={() => {
                setPicked(null)
              }}
              resource={resource}
              resources={resources}
            />
          </div>
        )}
      </div>
      {allChecked && (
        <div>
          <Button
            data-testid="to-migrate"
            disabled={!isVerdictReady(assessment.Verdict)}
            onClick={() => {
              navigate("/migrate/run")
            }}
          >
            Continue
            <ArrowRight data-icon="inline-end" />
          </Button>
        </div>
      )}
    </div>
  )
}

export function DiscoverPage() {
  return (
    <MigratePage step="discover">
      {({ connection, assessment }) => {
        if (connection?.Status !== "active") {
          return (
            <NeedsStep
              action="Connect"
              description="Spinifex reads the account through the connection."
              title="Connect an AWS account first"
              to="/migrate/connect"
            />
          )
        }

        if (!assessment || assessment.Status === "failed") {
          return (
            <StartCard
              connection={connection}
              failed={assessment?.StatusMessage}
            />
          )
        }

        return assessment.Stage === "discovery" ? (
          <Scanning assessment={assessment} />
        ) : (
          <MapStep assessment={assessment} />
        )
      }}
    </MigratePage>
  )
}
